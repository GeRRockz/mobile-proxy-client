#!/usr/bin/env bash
# Кросс-сборка tunnelcore (Xray-core) в XCFramework для iOS на Linux.
# Использование: ./scripts/build-ios.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CORE="$ROOT/core"
OUT="$ROOT/build/ios"
SDK="$HOME/.swiftpm/swift-sdks/darwin.artifactbundle/Developer/Platforms/iPhoneOS.platform/Developer/SDKs/iPhoneOS.sdk"
CLANG="$HOME/swift/usr/bin/clang"
MIN_IOS="17.0"

mkdir -p "$OUT" "$ROOT/build/bin"

# Обёртка для clang: Go вызывает CC одной строкой без флагов target/sysroot.
cat > "$ROOT/build/bin/clang-ios" <<EOF
#!/usr/bin/env bash
exec "$CLANG" -target arm64-apple-ios$MIN_IOS -isysroot "$SDK" "\$@"
EOF
chmod +x "$ROOT/build/bin/clang-ios"

export PATH="$HOME/go/bin:$PATH"
export GOPATH="$HOME/gopath"
export GOOS=ios GOARCH=arm64 CGO_ENABLED=1
export CC="$ROOT/build/bin/clang-ios"

cd "$CORE"
go mod tidy
go build -buildmode=c-archive -trimpath -ldflags "-s -w" -o "$OUT/libtunnelcore.a" .

# XCFramework: ios-arm64 срез
XCF="$OUT/TunnelCore.xcframework/ios-arm64"
rm -rf "$OUT/TunnelCore.xcframework"
mkdir -p "$XCF/Headers"
mv "$OUT/libtunnelcore.a" "$XCF/libtunnelcore.a"
cp "$OUT/libtunnelcore.h" "$XCF/Headers/libtunnelcore.h"

cat > "$XCF/Headers/module.modulemap" <<'EOF'
module TunnelCore {
    header "libtunnelcore.h"
    export *
}
EOF

cat > "$OUT/TunnelCore.xcframework/Info.plist" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>AvailableLibraries</key>
	<array>
		<dict>
			<key>BinaryPath</key>
			<string>libtunnelcore.a</string>
			<key>HeadersPath</key>
			<string>Headers</string>
			<key>LibraryIdentifier</key>
			<string>ios-arm64</string>
			<key>LibraryPath</key>
			<string>libtunnelcore.a</string>
			<key>SupportedArchitectures</key>
			<array>
				<string>arm64</string>
			</array>
			<key>SupportedPlatform</key>
			<string>ios</string>
		</dict>
	</array>
	<key>CFBundlePackageType</key>
	<string>XFWK</string>
	<key>XCFrameworkFormatVersion</key>
	<string>1.0</string>
</dict>
</plist>
EOF

echo "OK: $OUT/TunnelCore.xcframework"
ls -la "$XCF"
