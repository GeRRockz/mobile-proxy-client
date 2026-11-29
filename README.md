# VPN Client (iOS)

iOS-клиент VPN с мультипротокольными ядрами. Сборка IPA на Linux через [xtool](https://github.com/xtool-org/xtool), подпись Feather.

## Стек

- **SwiftUI** — UI приложения (`ne-test/Sources/NETest/`)
- **Network Extension (PacketTunnel)** — системный VPN-туннель
- **Xray-core** — ядро, обёрнутое в Go-библиотеку (`core/`), собирается в XCFramework
- **xtool** — кросс-сборка IPA на Linux, патч `-all_load` для app extensions (`patches/`)

## Структура

| Путь | Назначение |
|------|------------|
| `ne-test/` | SwiftUI-приложение: главная, серверы, настройки; PacketTunnel-провайдер |
| `core/` | Go-обёртка над Xray-core (c-archive → XCFramework) |
| `core/scripts/build-ios.sh` | Кросс-сборка ядра на Linux |
| `patches/` | Патч xtool |
| `PLAN.md` | План проекта |
| `SETUP.md` | Воспроизведение окружения сборки |
| `TODO.md` | Статус работ |

## Сборка

См. `SETUP.md` — шаги по установке xtool, сборке ядра и сборке IPA.

## Лицензия

Открытая сборка: MIT/MPL/GPL-зависимости с нотисами (`core/go.mod`, `core/go.sum`).
