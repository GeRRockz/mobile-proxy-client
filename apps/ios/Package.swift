// swift-tools-version: 6.0

import PackageDescription

let package = Package(
    name: "Kagi",
    platforms: [.iOS(.v17)],
    products: [
        .library(name: "Kagi", targets: ["Kagi"]),
        .library(name: "PacketTunnel", targets: ["PacketTunnel"]),
    ],
    targets: [
        .target(
            name: "GeoDataShared"
        ),
        .target(
            name: "Kagi",
            dependencies: ["TunnelCore", "GeoDataShared"],
            linkerSettings: [
                .linkedLibrary("resolv"),
            ]
        ),
        .target(
            name: "PacketTunnel",
            dependencies: ["TunnelCore", "GeoDataShared"],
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
