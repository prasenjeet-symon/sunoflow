using System;
using System.Globalization;
using System.Security.Cryptography;
using System.Text;
using Sentry;

namespace SunoFlow;

/// <summary>
/// Opt-in crash and exception reporting for the native app. Product analytics
/// (PostHog) stays on the gateway: no transcript, screenshot, device key, or
/// other user content is attached to an event.
///
/// The Windows counterpart of <c>SentrySupport.swift</c>. Every key is read from
/// the process environment first and falls back to a compile-time constant that
/// <c>SunoFlow.csproj</c> bakes in at build time — the Windows analogue of the
/// macOS Info.plist keys. A dev build has neither, so the SDK never starts and
/// nothing leaves the machine.
/// </summary>
internal static class SentrySupport
{
    // Resolved values. Also forwarded to the sidecar process: the sidecar reads
    // SENTRY_DSN, so it gets its own DSN (SENTRY_SIDECAR_DSN) — the app and the
    // sidecar report to different Sentry projects and the two are not
    // interchangeable.
    public static string EnabledValue => Resolve("SENTRY_ENABLED", SentryConfig.Enabled);
    public static string Dsn => Resolve("SENTRY_DSN", SentryConfig.Dsn);
    public static string SidecarDsn => Resolve("SENTRY_SIDECAR_DSN", SentryConfig.SidecarDsn);
    public static string EnvironmentName => Resolve("SENTRY_ENVIRONMENT", SentryConfig.Environment);
    public static string ReleaseName => Resolve("SENTRY_RELEASE", SentryConfig.Release);
    public static string TracesEnabledValue => Resolve("SENTRY_TRACES_ENABLED", SentryConfig.TracesEnabled);
    public static string TracesSampleRateValue => Resolve("SENTRY_TRACES_SAMPLE_RATE", SentryConfig.TracesSampleRate);

    /// <summary>Starts reporting when it is both enabled and configured; a no-op
    /// otherwise, so an unconfigured build starts normally and sends nothing.</summary>
    public static void Start()
    {
        var dsn = Dsn;
        if (!Enabled(EnabledValue) || dsn.Length == 0) return;

        SentrySdk.Init(options =>
        {
            options.Dsn = dsn;
            options.SendDefaultPii = false;
            // A tray app is one long-lived process whose identity is set
            // from whichever thread just paired, so a global scope makes that
            // identity apply to every event regardless of thread.
            options.IsGlobalModeEnabled = true;
            if (EnvironmentName.Length > 0) options.Environment = EnvironmentName;
            if (ReleaseName.Length > 0) options.Release = ReleaseName;
            if (Enabled(TracesEnabledValue) && SampleRate(TracesSampleRateValue) is { } rate)
                options.TracesSampleRate = rate;
        });
    }

    /// <summary>Attaches the stable, non-secret identity shared with gateway
    /// analytics — a SHA-256 of the device key — or clears it when signed out.</summary>
    public static void SetUser(string? deviceKey)
    {
        if (string.IsNullOrEmpty(deviceKey))
        {
            SentrySdk.ConfigureScope(scope => scope.User = null!);
            return;
        }

        var digest = SHA256.HashData(Encoding.UTF8.GetBytes(deviceKey));
        var id = Convert.ToHexString(digest).ToLowerInvariant();
        SentrySdk.ConfigureScope(scope => scope.User = new SentryUser { Id = id });
    }

    /// <summary>The environment value when it is set, otherwise the build-time
    /// constant. Both are trimmed; an empty result means "unset".</summary>
    private static string Resolve(string key, string fallback)
    {
        var value = Trim(System.Environment.GetEnvironmentVariable(key));
        return value.Length > 0 ? value : Trim(fallback);
    }

    private static string Trim(string? raw) => raw?.Trim() ?? "";

    private static bool Enabled(string raw)
    {
        switch (Trim(raw).ToLowerInvariant())
        {
            case "1":
            case "true":
            case "yes":
            case "on":
                return true;
            default:
                return false;
        }
    }

    /// <summary>The sample rate when it parses to a fraction in 0..1, else null
    /// (a bad value must not turn tracing on at full rate).</summary>
    private static double? SampleRate(string raw)
    {
        if (!double.TryParse(Trim(raw), NumberStyles.Float, CultureInfo.InvariantCulture, out var rate))
            return null;
        return rate >= 0.0 && rate <= 1.0 ? rate : null;
    }
}
