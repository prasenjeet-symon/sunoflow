import CryptoKit
import Foundation
import Sentry

/// Opt-in crash and exception reporting for the native app. Product analytics
/// remains separate; no transcript, screenshot, or other user content is sent.
enum SentrySupport {
    static func start() {
        let environment = ProcessInfo.processInfo.environment
        let dsn = value(environment["SENTRY_DSN"])
            .isEmpty ? infoValue("SENTRY_DSN") : value(environment["SENTRY_DSN"])
        let enabledValue = environment["SENTRY_ENABLED"] ?? infoValue("SENTRY_ENABLED")
        guard enabled(enabledValue), !dsn.isEmpty else { return }

        SentrySDK.start { options in
            options.dsn = dsn
            options.environment = value(environment["SENTRY_ENVIRONMENT"]).isEmpty
                ? infoValue("SENTRY_ENVIRONMENT") : value(environment["SENTRY_ENVIRONMENT"])
            options.releaseName = value(environment["SENTRY_RELEASE"]).isEmpty
                ? infoValue("SENTRY_RELEASE") : value(environment["SENTRY_RELEASE"])
            options.sendDefaultPii = false
            if enabled(environment["SENTRY_TRACES_ENABLED"] ?? infoValue("SENTRY_TRACES_ENABLED")),
               let rate = Double(value(environment["SENTRY_TRACES_SAMPLE_RATE"]).isEmpty
                   ? infoValue("SENTRY_TRACES_SAMPLE_RATE") : value(environment["SENTRY_TRACES_SAMPLE_RATE"])),
               (0...1).contains(rate) {
                options.tracesSampleRate = NSNumber(value: rate)
            }
        }
    }

    static func setUser(deviceKey: String?) {
        guard let deviceKey, !deviceKey.isEmpty else {
            SentrySDK.setUser(nil)
            return
        }
        let digest = SHA256.hash(data: Data(deviceKey.utf8))
        let id = digest.map { String(format: "%02x", $0) }.joined()
        SentrySDK.setUser(User(userId: id))
    }

    private static func infoValue(_ key: String) -> String {
        value(Bundle.main.object(forInfoDictionaryKey: key) as? String)
    }

    private static func value(_ raw: String?) -> String {
        raw?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
    }

    private static func enabled(_ raw: String?) -> Bool {
        ["1", "true", "yes", "on"].contains(value(raw).lowercased())
    }
}
