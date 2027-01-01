// swift-tools-version: 6.0

import Foundation
import PackageDescription

// Do not embed workstation account names or absolute source paths in public IPA builds.
let pathPrivacySettings: [SwiftSetting] = [
    .unsafeFlags([
        "-Xfrontend", "-file-prefix-map",
        "-Xfrontend", "\(Context.packageDirectory)=/src/Kagi",
        "-Xfrontend", "-file-prefix-map",
        "-Xfrontend", "\(NSHomeDirectory())=/build-home",
    ])
]

let package = Package(
    name: "Kagi",
    platforms: [.iOS(.v17)],
    products: [
        .library(name: "Kagi", targets: ["Kagi"]),
        .library(name: "PacketTunnel", targets: ["PacketTunnel"]),
    ],
    targets: [
        .target(
            name: "GeoDataShared",
            swiftSettings: pathPrivacySettings
        ),
        .target(
            name: "Kagi",
            dependencies: ["TunnelCore", "GeoDataShared"],
            swiftSettings: pathPrivacySettings,
            linkerSettings: [
                .linkedLibrary("resolv"),
            ]
        ),
        .target(
            name: "PacketTunnel",
            dependencies: ["TunnelCore", "GeoDataShared"],
            swiftSettings: pathPrivacySettings,
            linkerSettings: [
                .linkedLibrary("resolv"),
            ]
        ),
        .binaryTarget(
            name: "TunnelCore",
            path: "Frameworks/TunnelCore.xcframework"
        ),
    ]
)
