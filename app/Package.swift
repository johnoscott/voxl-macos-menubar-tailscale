// swift-tools-version:5.10
import PackageDescription

let package = Package(
    name: "VoxlControl",
    platforms: [.macOS(.v14)],
    targets: [.executableTarget(name: "VoxlControl", path: "Sources/VoxlControl")]
)
