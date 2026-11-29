// swift-tools-version: 6.0

import PackageDescription

let package = Package(
    name: "NETest",
    platforms: [.iOS(.v17)],
    products: [
        .library(name: "NETest", targets: ["NETest"]),
        .library(name: "PacketTunnel", targets: ["PacketTunnel"]),
    ],
    targets: [
        .target(
            name: "NETest",
            dependencies: ["TunnelCore"],
            linkerSettings: [
                .linkedLibrary("resolv"),
            ]
        ),
        .target(
            name: "PacketTunnel",
            dependencies: ["TunnelCore"],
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
