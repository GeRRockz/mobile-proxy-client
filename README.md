<div align="center">
  <img src="apps/ios/Resources/AppIcon.png" alt="Kagi app icon" width="112" />
  <h1>Kagi · Mobile Proxy Client</h1>
  <p><strong>One mobile client. Multiple proxy protocols. Native iOS experience.</strong></p>
  <p>
    <a href="README.md">English</a> · <a href="README.ru.md">Русский</a>
  </p>
  <p>
    <a href="https://github.com/GeRRockz/mobile-proxy-client/releases"><img alt="Releases" src="https://img.shields.io/github/v/release/GeRRockz/mobile-proxy-client?include_prereleases&style=flat-square&label=release"></a>
    <a href="LICENSE"><img alt="GPL-3.0" src="https://img.shields.io/badge/license-GPL--3.0--only-blue?style=flat-square"></a>
    <img alt="iOS 17+" src="https://img.shields.io/badge/iOS-17%2B-111111?style=flat-square&logo=apple">
    <img alt="Android in development" src="https://img.shields.io/badge/Android-in%20development-3DDC84?style=flat-square&logo=android">
    <img alt="Go and Swift" src="https://img.shields.io/badge/core-Go%20%2B%20SwiftUI-00ADD8?style=flat-square">
  </p>
  <p><a href="https://github.com/GeRRockz/mobile-proxy-client/releases/latest"><strong>Download iOS IPA</strong></a> · <a href="#protocols">Protocols</a> · <a href="#build-from-source">Build from source</a></p>
</div>

## Overview

Kagi is an open-source mobile client for personal proxy configurations and subscriptions. It combines a native SwiftUI interface with a shared Go networking core, offering one place to manage different protocols, choose servers, route traffic and inspect the active connection. The project is iOS-first; a Kotlin Android port shares the core and is in active development.

## What makes Kagi useful

| Feature | Benefit |
| --- | --- |
| **Multiple networking engines** | Use Xray profiles and specialized Mieru, Naive, AmneziaWG, OpenFlux and S3/fedarisha adapters from one application. |
| **Configurable Auto mode** | Select eligible servers in a subscription, exclude nodes or choose a preferred adapter, and see the active host while connected. |
| **Subscriptions and manual profiles** | Import share links or subscriptions, manage multiple profiles and refresh subscriptions without losing the previous working list on an update failure. |
| **Session insights** | Inspect the live connection, traffic counters, latency where available and subscription information. |
| **Routing and DNS** | Choose panel routing or local rules, configure DNS, use geo-based routing and control IPv6 behavior. |
| **Diagnostics** | View tunnel logs, memory statistics and sanitized diagnostic export; integration tests use locally supplied credentials. |
| **Native experience** | SwiftUI screens, iOS Network Extension and quick actions; a shared core supports future cross-platform parity. |

## Protocols

Support here describes the implemented iOS/core integration. Actual connectivity depends on the matching server configuration, network and protocol. Experimental transports are labeled clearly.

| Protocol / engine | Implementation and advantages |
| --- | --- |
| **[Xray-core](https://github.com/XTLS/Xray-core)** | VLESS, VMess, Trojan, Shadowsocks and Hysteria2 profiles; VLESS transports include REALITY/TLS, XHTTP and WebSocket where supported by the configured server. Familiar subscription formats and shared routing tools. |
| **[Mieru](https://github.com/enfein/mieru)** | Dedicated Go adapter supporting both TCP CONNECT and UDP ASSOCIATE, with remote resolution of domain targets. Imports readable and encoded Mieru profiles. |
| **[Naive](https://github.com/klzgrad/naiveproxy)** | HTTPS CONNECT adapter with multiplexed HTTP/2 streams and additional CONNECT header support for compatible servers. The Kagi implementation is TCP-oriented, not the upstream Chromium/Cronet client. |
| **[AmneziaWG](https://github.com/amnezia-vpn/amneziawg-go)** | Integrated AmneziaWG 3.1 adapter for compatible WireGuard-family profiles. |
| **S3 / fedarisha** · Experimental | Object-storage transport integrated through the vendored Xray fork. Supports S3-compatible endpoint configurations and exposes diagnostic information. It must be selected manually: automatic probing is excluded because storage requests can incur fees. |
| **[OpenFlux](https://github.com/OpenFluxTeam/OpenFlux)** | Integrated Go adapter with a gVisor-based networking stack, dedicated connection status and diagnostics. Supports the configured transport capabilities; requires a compatible OpenFlux server/profile. |

> Kagi is a client, not a hosted VPN subscription service. Bring your own authorized server or provider profile. No protocol guarantees reachability, anonymity or a particular speed.

## iOS release

- **iOS 17.0 or later**
- Download `Kagi.ipa` from [Releases](https://github.com/GeRRockz/mobile-proxy-client/releases).
- The IPA is distributed unsigned; use an appropriate signing tool and certificate that include the Network Extension entitlement. See [SETUP.md](SETUP.md).
- Android support is still in development. The public IPA is an iOS build, not an Android release.

## Architecture

```text
iOS SwiftUI / Android Kotlin
          │
Platform tunnel APIs (Network Extension / VpnService)
          │
Shared Go core + routing / DNS / diagnostics
          │
Xray · Mieru · Naive · AmneziaWG · S3 / fedarisha · OpenFlux
```

| Directory | Purpose |
| --- | --- |
| [core/](core/) | Go networking core, adapters and automated tests |
| [apps/ios/](apps/ios/) | Native SwiftUI app and PacketTunnel extension |
| [apps/android/](apps/android/) | Kotlin Android app, VPN service, storage, UI and JNI bridge |
| [third_party/](third_party/) | Vendored, licensed upstream sources |
| [core/scripts/](core/scripts/) | Cross-platform core build scripts |
| [apps/ios/scripts/](apps/ios/scripts/) | IPA packaging and Swift parser tests |

## Build from source

See [SETUP.md](SETUP.md) for Go, Swift, xtool, SDK and signing prerequisites. The iOS workflow supports cross-building on Linux using [xtool](https://github.com/xtool-org/xtool).

```sh
make test-go
make test-swift
make build-ios
```

Android development build:

```sh
cd apps/android
./gradlew assembleDebug
```

## Contributing

Issues and focused pull requests are welcome. Use synthetic credentials and example endpoints in fixtures; see [PUBLICATION.md](PUBLICATION.md) for publication and security guidance.

## License

Kagi's original source code is licensed under [GNU GPL v3.0-only](LICENSE). Third-party software retains its upstream licenses. See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for dependencies, versions, original license texts and attribution.
