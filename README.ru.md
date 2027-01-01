# VPN Client (iOS + Android)

Мультиплатформенный VPN-клиент с мультипротокольными ядрами: общий Go-код (`core/`), iOS-клиент на SwiftUI, Android-клиент на Kotlin. iOS-IPA собирается на Linux через [xtool](https://github.com/xtool-org/xtool), подпись на устройстве через GBox (см. `SETUP.md`).

## Стек

- **SwiftUI** — UI приложения (`apps/ios/Sources/Kagi/`)
- **Network Extension (PacketTunnel)** — системный VPN-туннель iOS
- **Kotlin** — Android-клиент (`apps/android/`): Gradle-модули `app`, `storage`, `vpn`, `corebridge`, `ui`
- **Xray-core** — ядро, обёрнутое в Go-библиотеку (`core/`): iOS — XCFramework (c-archive), Android — JNI-мост (`apps/android/corebridge`)
- **xtool** — кросс-сборка IPA на Linux, патч `-all_load` для app extensions (`patches/`)

## Структура

| Путь | Назначение |
|------|------------|
| `core/` | Go-обёртка над Xray-core, корень Go-модуля, unit-тесты `*_test.go` |
| `apps/ios/Sources/Kagi` | SwiftUI UI: главная, серверы, настройки |
| `apps/ios/Sources/PacketTunnel` | PacketTunnel — системный VPN-туннель |
| `apps/ios/Sources/GeoDataShared` | Общие geo-данные (UI + туннель) |
| `apps/android/corebridge` | JNI-мост Android к тому же Go-ядру `core/` |
| `apps/android/` | Модули `app`, `storage` (парсеры ссылок, БД), `vpn` (VPN-сервис), `ui` |
| `core/scripts/` | Кросс-сборка ядра: `build-ios.sh`, `build-android.sh` |
| `apps/ios/scripts/` | `patch-ipa.sh`, Linux-тест Swift-парсера |
| `patches/` | Патч xtool |
| `testfixtures/` | Тестовые фикстуры (конфиги, ссылки, подписки) |
| `SETUP.md` | Воспроизведение окружения сборки |

## Сборка

См. `SETUP.md` — шаги по установке xtool, сборке ядра и сборке IPA. Кратко:

- iOS-ядро: `make build-core-ios` → XCFramework в `build/ios/`.
- Полный IPA: `make build-ios` (ядро + копирование XCFramework + `xtool dev build --ipa` + `patch-ipa.sh`; требует xtool и Darwin SDK; `patch-ipa.sh` заменяет исходный `xtool/Kagi.ipa` на `Kagi-<дата>.ipa`).
- Android: `cd apps/android && ./gradlew assembleDebug` (нужны JDK и Android SDK).

## Тесты

- `make test` — полный прогон: Go-тесты ядра + Swift-тест парсера (~2 мин).
- `make test-go` — `go test ./...` в `core/` (~2 мин): unit-тесты Go-ядра.
- `make test-swift` — `apps/ios/scripts/test-s3-import.sh` (~2 с): 95 проверок Swift-парсера подписок через swiftc.


## Лицензия

Собственный исходный код Kagi: [GNU GPL v3.0-only](LICENSE). Сторонние компоненты сохраняют исходные лицензии; перечень зависимостей, ссылки и тексты лицензий приведены в [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
