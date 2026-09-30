using System;
using System.Windows.Forms;

namespace SunoFlow;

/// <summary>
/// Entry point. SunoFlow is a tray app — it has no main window, just a
/// NotifyIcon with a menu. Double-clicking a Windows Forms app needs the
/// <c>STAThread</c> pump; the tray icon lives for the whole process lifetime.
/// </summary>
internal static class Program
{
    [STAThread]
    private static void Main(string[] args)
    {
        // Single-instance: a second launch opens Settings on the running copy.
        if (SingleInstance.AnotherInstanceIsRunning("SunoFlow-{A8F3C2E1-1B2D-4E5F-9A6C-7D8E9F0A1B2C}"))
        {
            // We're the second launch. Tell the running instance to show Settings.
            SingleInstance.NotifyRunningInstance();
            SingleInstance.Stop();
            return;
        }

        ApplicationConfiguration.Initialize();
        AppLog.Log("=== SunoFlow launched (Windows) ===");

        // Pick the light/dark palette before any window is built, then start
        // error reporting so a crash anywhere after this point is captured.
        Theme.Apply(Preferences.Instance.Appearance);
        SentrySupport.Start();
        // Attach the identity of a PC that is already connected, before any
        // window can report; SignOutThisPc/ClearKey drops it again.
        SentrySupport.SetUser(AccountManager.Shared.DeviceKey);

        using var app = new TrayApp();
        // The running instance listens for the "open settings" ping.
        SingleInstance.OpenSettingsRequested += (s, e) => app.OpenSettings();
        SingleInstance.StartServer();

        Application.Run();
        SingleInstance.Stop();
    }
}
