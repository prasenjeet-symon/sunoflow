using System;
using System.Drawing;
using System.Drawing.Drawing2D;
using System.Drawing.Imaging;
using System.IO;
using System.Linq;
using System.Runtime.InteropServices;
using System.Runtime.InteropServices.WindowsRuntime;
using System.Threading.Tasks;
using Windows.Graphics.Imaging;
using Windows.Media.Ocr;

namespace SunoFlow;

/// <summary>
/// Screen-context for the Windows tray app — the counterpart of the macOS
/// <c>ScreenContext.swift</c>. When dictation stops, captures the primary
/// display and runs on-device OCR via <c>Windows.Media.Ocr</c> (WinRT, in-box —
/// no native dep). When OCR reads any words they go to the cleanup gateway as
/// the <c>screen</c> field; when it does not — most commonly because no OCR
/// language pack is installed — the downscaled screenshot travels as the
/// <c>screen_image</c> fallback instead, so the cleanup LLM can read the screen
/// directly. Either way it knows what app/field the user is typing into →
/// better terminology/phrasing.
///
/// <b>Accuracy is NOT the goal</b> — only the on-screen vocabulary is extracted.
/// Only the words (or, as a fallback, the screenshot) leave the machine.
///
/// <b>Best-effort:</b> every failure path yields an empty
/// <see cref="ScreenCapture"/>. A broken OCR must never break dictation. This is
/// the hard contract, identical to the macOS version's soft-fail posture.
///
/// <b>No permission layer</b> — unlike macOS (where <c>CGDisplayCreateImage</c>
/// returns a black image without the Screen Recording TCC grant), a Windows
/// foreground process can copy the screen pixels via GDI with no prompt. So the
/// <c>hasPermission</c>/<c>openSystemSettings</c> layer from the Swift version
/// is intentionally not ported. The one Windows-specific soft-fail cause is
/// "no OCR language pack installed" (<c>OcrEngine</c> is null), which now keeps
/// the dictation's screen context alive via the image fallback rather than
/// dropping it.
/// </summary>
internal static class ScreenContext
{
    /// Max edge (px) we downscale the capture to before OCR. Matches the macOS
    /// <c>maxCaptureEdge</c>.
    ///
    /// This was 1600, picked to keep the OCR pass cheap when it ran between the
    /// user's last word and their pasted text. It no longer runs there — the
    /// capture starts with the recording (see TrayApp.StartScreenCapture) — so
    /// the reason to keep the image small is gone, and 1600px was costing real
    /// accuracy: on a 3420x2214 macOS capture, shrinking that far left UI text
    /// too small to read and only 49% of its 4+ letter words were real words,
    /// against 76-79% at 2400.
    ///
    /// That measurement is Apple's Vision engine, not Windows.Media.Ocr, so
    /// treat the size of the win here as unverified — but the cause (text
    /// rendered too small to recognise) is not engine-specific, and the extra
    /// pixels are free now that nobody is waiting on them.
    private const int MaxCaptureEdge = 2400;

    /// <summary>JPEG quality (0-100) for the fallback screenshot. Mirrors the
    /// macOS <c>ScreenShot.jpegData</c> quality: small enough to stay well under
    /// the gateway's cleanup body cap even at 2400px, high enough to read UI
    /// text (the model only needs to recognise it, not reproduce it).</summary>
    private const long JpegQuality = 55;

    /// <summary>Cap on the encoded fallback JPEG. Mirrors the macOS
    /// <c>ScreenShot.jpegData</c> cap: the bytes reach the sidecar/gateway
    /// base64-encoded (~1.33x) inside a JSON body capped at 4 MB, so 3 MB of
    /// JPEG would overflow it and the gateway would answer 400 "malformed json"
    /// instead of the clean 413 a caller can act on.</summary>
    private const int MaxFallbackJpegBytes = 2 << 20;

    /// <summary>What a capture produced: the words on screen when OCR read any,
    /// else the downscaled screenshot as JPEG bytes so the cleanup model can
    /// read the screen directly. At most one of the two is ever non-empty; an
    /// all-empty result means no context (capture or OCR failed). The macOS
    /// counterpart is <c>ScreenContext.ScreenCapture</c>.</summary>
    public readonly record struct ScreenCapture(string Words, byte[]? ImageJpeg)
    {
        public static readonly ScreenCapture Empty = new("", null);
    }

    /// <summary>
    /// Captures the primary display, runs on-device OCR, and returns the
    /// recognized words joined by spaces — or, when OCR read nothing, the
    /// downscaled screenshot as JPEG bytes to send as the fallback context.
    /// Best-effort: an empty <see cref="ScreenCapture"/> on any failure (capture
    /// failed, OCR threw, and no encodable image). Runs on a background thread —
    /// caller must NOT invoke on the UI thread.
    /// </summary>
    public static async Task<ScreenCapture> CaptureAndRecognizeAsync()
    {
        try
        {
            // 1. Capture the primary display via GDI — no permission preflight
            //    needed on Windows (direct analogue of CGDisplayCreateImage).
            // PrimaryScreen is nullable (a session with no attached display), and
            // this whole path is best-effort, so bow out rather than throw.
            var bounds = Screen.PrimaryScreen?.Bounds ?? Rectangle.Empty;
            if (bounds.Width <= 0 || bounds.Height <= 0) return ScreenCapture.Empty;
            using var bmp = new Bitmap(bounds.Width, bounds.Height, PixelFormat.Format32bppArgb);
            using (var g = Graphics.FromImage(bmp))
                g.CopyFromScreen(bounds.Location, Point.Empty, bounds.Size);

            // 2. Downscale to MaxCaptureEdge on the longest edge, preserving
            //    aspect ratio. Skipped if already smaller (mirrors the macOS
            //    downscale step).
            Bitmap ocrBmp = bmp;
            bool ownsOcrBmp = false;
            try
            {
                int longest = Math.Max(bmp.Width, bmp.Height);
                if (longest > MaxCaptureEdge)
                {
                    double scale = (double)MaxCaptureEdge / longest;
                    int newW = (int)Math.Round(bmp.Width * scale);
                    int newH = (int)Math.Round(bmp.Height * scale);
                    var scaled = new Bitmap(newW, newH, PixelFormat.Format32bppArgb);
                    using (var g = Graphics.FromImage(scaled))
                    {
                        g.InterpolationMode = InterpolationMode.HighQualityBicubic;
                        g.DrawImage(bmp, 0, 0, newW, newH);
                    }
                    ocrBmp = scaled;
                    ownsOcrBmp = true;
                }

                // 3. Bitmap → SoftwareBitmap via a direct BGRA buffer copy.
                //    System.Drawing's Format32bppArgb stores B-G-R-A in memory,
                //    which matches WinRT's BitmapPixelFormat.Bgra8. Stride may
                //    exceed width*4 (GDI row padding); copy row-by-row if so.
                var data = ocrBmp.LockBits(
                    new Rectangle(0, 0, ocrBmp.Width, ocrBmp.Height),
                    ImageLockMode.ReadOnly, PixelFormat.Format32bppArgb);
                byte[] pixels;
                try
                {
                    int rowBytes = data.Width * 4;
                    if (data.Stride == rowBytes)
                    {
                        pixels = new byte[rowBytes * data.Height];
                        Marshal.Copy(data.Scan0, pixels, 0, pixels.Length);
                    }
                    else
                    {
                        pixels = new byte[rowBytes * data.Height];
                        for (int y = 0; y < data.Height; y++)
                        {
                            Marshal.Copy(
                                data.Scan0 + y * data.Stride,
                                pixels, y * rowBytes, rowBytes);
                        }
                    }
                }
                finally
                {
                    ocrBmp.UnlockBits(data);
                }

                // BGRA8 + premultiplied alpha matches GDI's 32bppArgb layout.
                using var softwareBitmap = SoftwareBitmap.CreateCopyFromBuffer(
                    pixels.AsBuffer(), BitmapPixelFormat.Bgra8,
                    ocrBmp.Width, ocrBmp.Height, BitmapAlphaMode.Premultiplied);

                // 4. OCR — prefer the user's profile language, fall back to the
                //    first installed recognizer language. A null engine (no OCR
                //    language pack) has no words to give, so the downscaled
                //    screenshot becomes the fallback context instead.
                OcrEngine? engine = OcrEngine.TryCreateFromUserProfileLanguages();
                if (engine is null && OcrEngine.AvailableRecognizerLanguages.Count > 0)
                    engine = OcrEngine.TryCreateFromLanguage(OcrEngine.AvailableRecognizerLanguages[0]);
                if (engine is null)
                {
                    AppLog.Log("Screen OCR skipped — no OCR language pack installed; sending screenshot fallback");
                    return new ScreenCapture("", EncodeJpeg(ocrBmp, JpegQuality));
                }

                var result = await engine.RecognizeAsync(softwareBitmap);

                // 5. Flatten lines → words → joined string (matches the macOS
                //    observations.compactMap{}.joined(" ")).
                var words = result?.Lines is null
                    ? Enumerable.Empty<string>()
                    : result.Lines
                        .SelectMany(l => l.Words)
                        .Where(w => !string.IsNullOrWhiteSpace(w.Text))
                        .Select(w => w.Text.Trim());
                var joined = string.Join(" ", words);
                if (!string.IsNullOrWhiteSpace(joined))
                    return new ScreenCapture(joined, null);

                // Nothing legible on screen: fall back to the image, so the
                // cleanup model can read the screen itself. Encoded here, before
                // the finally below disposes the bitmap.
                return new ScreenCapture("", EncodeJpeg(ocrBmp, JpegQuality));
            }
            finally
            {
                if (ownsOcrBmp) ocrBmp.Dispose();
            }
        }
        catch (Exception ex)
        {
            AppLog.Log($"Screen OCR failed: {ex.Message}");
            return ScreenCapture.Empty;
        }
    }

    /// <summary>Encodes <paramref name="bmp"/> as JPEG bytes, or null if the
    /// GDI+ JPEG codec is unavailable or the result exceeds
    /// <see cref="MaxFallbackJpegBytes"/>. Best-effort, like the rest of this
    /// file: a failed or oversized encode is simply no context.</summary>
    private static byte[]? EncodeJpeg(Bitmap bmp, long quality)
    {
        try
        {
            using var stream = new MemoryStream();
            var encoder = ImageCodecInfo.GetImageEncoders()
                .FirstOrDefault(c => c.FormatID == ImageFormat.Jpeg.Guid);
            if (encoder is null)
            {
                bmp.Save(stream, ImageFormat.Jpeg);
            }
            else
            {
                using var parameters = new EncoderParameters(1);
                parameters.Param[0] = new EncoderParameter(Encoder.Quality, quality);
                bmp.Save(stream, encoder, parameters);
            }
            // Belt-and-braces against the gateway's body cap: a 2400px JPEG at
            // 55 lands far under it, but a pathological screen must fail here
            // (no context) rather than at the gateway (a rejected dictation).
            if (stream.Length > MaxFallbackJpegBytes) return null;
            return stream.ToArray();
        }
        catch (Exception ex)
        {
            AppLog.Log($"Screen JPEG encode failed: {ex.Message}");
            return null;
        }
    }
}