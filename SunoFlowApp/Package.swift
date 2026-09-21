// swift-tools-version:5.9
import PackageDescription

let package = Package(
    name: "SunoFlow",
    platforms: [.macOS(.v13)],
    dependencies: [
        .package(url: "https://github.com/getsentry/sentry-cocoa", from: "9.28.0")
    ],
    targets: [
        .executableTarget(
            name: "SunoFlow",
            dependencies: [
                .product(name: "Sentry", package: "sentry-cocoa")
            ],
            path: "Sources/SunoFlow"
        )
    ]
)
