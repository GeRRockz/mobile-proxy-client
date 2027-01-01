# Kagi — Mobile Proxy Client

[Русская версия](README.ru.md)

Kagi is a native mobile client for proxy and VPN-compatible networking protocols. It brings a shared Go networking core to iOS and Android through platform-specific user interfaces and system tunnel APIs. The project is under active development; the Android port is still being stabilized.

## Architecture

- **Shared core:** Go code in `core/`, integrating Xray-core and protocol adapters, with automated tests.
- **iOS:** SwiftUI application and Network Extension packet tunnel in `apps/ios/`.
- **Android:** Kotlin application, storage, VPN service, JNI bridge and UI modules in `apps/android/`.
- **Build tooling:** reproducible core builds, Linux-based iOS build workflow via [xtool](https://github.com/xtool-org/xtool), and Android Gradle builds.
- **Testing:** Go unit and integration test coverage, plus Swift subscription-parser tests.

## Build and test

See [SETUP.md](SETUP.md) for the existing toolchain and build instructions. The iOS build requires a suitable Darwin SDK and device-signing workflow. Android requires the JDK and Android SDK.

```sh
make test-go
make test-swift
make build-core-ios
make build-ios
```

Android debug build:

```sh
cd apps/android
./gradlew assembleDebug
```

Manual integration tests that require real services must receive their configuration from local environment variables; do not commit service credentials or subscription links.

## Contributions

Issues and pull requests are welcome. Please keep changes focused, include tests where practical, and use synthetic credentials and example endpoints in fixtures. See [PUBLICATION.md](PUBLICATION.md) for the source and publication security boundary.

## License

Kagi's original source code is licensed under [GNU GPL v3.0-only](LICENSE). Third-party components retain their original licenses. See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for upstream links, versions and license texts.
