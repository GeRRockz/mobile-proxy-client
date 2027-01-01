<div align="center">
  <img src="apps/ios/Resources/AppIcon.png" alt="Иконка Kagi" width="112" />
  <h1>Kagi · Mobile Proxy Client</h1>
  <p><strong>Один мобильный клиент. Несколько прокси-протоколов. Нативный интерфейс iOS.</strong></p>
  <p>
    <a href="README.md">English</a> · <a href="README.ru.md">Русский</a>
  </p>
  <p>
    <a href="https://github.com/GeRRockz/mobile-proxy-client/releases"><img alt="Релизы" src="https://img.shields.io/github/v/release/GeRRockz/mobile-proxy-client?include_prereleases&style=flat-square&label=release"></a>
    <a href="LICENSE"><img alt="GPL-3.0" src="https://img.shields.io/badge/license-GPL--3.0--only-blue?style=flat-square"></a>
    <img alt="iOS 17+" src="https://img.shields.io/badge/iOS-17%2B-111111?style=flat-square&logo=apple">
    <img alt="Android в разработке" src="https://img.shields.io/badge/Android-in%20development-3DDC84?style=flat-square&logo=android">
    <img alt="Go и Swift" src="https://img.shields.io/badge/core-Go%20%2B%20SwiftUI-00ADD8?style=flat-square">
  </p>
  <p><a href="https://github.com/GeRRockz/mobile-proxy-client/releases/latest"><strong>Скачать IPA для iOS</strong></a> · <a href="#протоколы">Протоколы</a> · <a href="#сборка-из-исходников">Сборка из исходников</a></p>
</div>

## О проекте

Kagi — мобильный клиент с открытым исходным кодом для работы с личными прокси-конфигурациями и подписками. Нативный интерфейс SwiftUI и общее сетевое ядро на Go позволяют управлять разными протоколами, выбирать серверы, настраивать маршрутизацию и анализировать подключение в одном приложении. Основная платформа сейчас iOS; Android-версия на Kotlin использует общее ядро и активно развивается.

## Преимущества Kagi

| Возможность | Что это даёт |
| --- | --- |
| **Несколько сетевых ядер** | Профили Xray и специализированные адаптеры Mieru, Naive, AmneziaWG, OpenFlux и S3/fedarisha в одном приложении. |
| **Настраиваемый режим «Авто»** | Выбор доступных серверов из подписки, исключение узлов, приоритет адаптера и отображение активного хоста при подключении. |
| **Подписки и ручные профили** | Импорт ссылок и подписок, управление несколькими профилями и обновление подписок с сохранением прежнего рабочего списка при ошибке. |
| **Статистика сессии** | Данные активного подключения, счётчики трафика, задержка при наличии измерения и информация о подписке. |
| **Маршрутизация и DNS** | Режимы правил панели и локальные правила, собственные настройки DNS, географические правила и управление IPv6. |
| **Диагностика** | Журнал туннеля, статистика памяти и экспорт диагностики с маскированием секретов. |
| **Нативное приложение** | Интерфейс SwiftUI, системный Network Extension и быстрые действия iOS; общее ядро для развития Android-версии. |

## Протоколы

Поддержка описывает реализованную интеграцию в iOS и ядре. Работа зависит от совместимого серверного профиля, сети и конкретного протокола. Экспериментальные транспорты отмечены отдельно.

| Протокол / ядро | Реализация и преимущества |
| --- | --- |
| **[Xray-core](https://github.com/XTLS/Xray-core)** | Профили VLESS, VMess, Trojan, Shadowsocks и Hysteria2; VLESS-транспорты REALITY/TLS, XHTTP и WebSocket при соответствующей серверной конфигурации. Знакомые форматы подписок и единые средства маршрутизации. |
| **[Mieru](https://github.com/enfein/mieru)** | Отдельный Go-адаптер с TCP CONNECT и UDP ASSOCIATE, разрешением доменных адресов на удалённой стороне. Импорт читаемых и закодированных профилей Mieru. |
| **[Naive](https://github.com/klzgrad/naiveproxy)** | HTTPS CONNECT через HTTP/2 с мультиплексированием потоков и поддержкой дополнительных заголовков CONNECT на совместимом сервере. Реализация Kagi ориентирована на TCP и отличается от оригинального Chromium/Cronet-клиента. |
| **[AmneziaWG](https://github.com/amnezia-vpn/amneziawg-go)** | Интегрированный адаптер AmneziaWG 3.1 для совместимых профилей семейства WireGuard. |
| **S3 / fedarisha** · Экспериментальный | Транспорт через объектное хранилище, интегрированный в поставляемый форк Xray. Поддержка конфигураций S3-совместимых endpoint и диагностические сведения. Выбирается вручную: автоматические проверки отключены из-за возможной оплаты запросов к хранилищу. |
| **[OpenFlux](https://github.com/OpenFluxTeam/OpenFlux)** | Интегрированный Go-адаптер с сетевым стеком gVisor, отдельным статусом соединения и диагностикой. Использует возможности выбранного транспорта; нужен совместимый профиль и сервер OpenFlux. |

> Kagi — клиент, а не сервис продажи подписок. Используйте свой сервер или профиль от авторизованного провайдера. Приложение не гарантирует доступность, анонимность или конкретную скорость подключения.

## Релиз для iOS

- **iOS 17.0 и новее**
- Файл `Kagi.ipa` доступен в разделе [Releases](https://github.com/GeRRockz/mobile-proxy-client/releases).
- IPA распространяется без пользовательской подписи. Для установки требуется инструмент подписи и сертификат с правом Network Extension. Инструкция: [SETUP.md](SETUP.md).
- Android-версия пока в разработке; текущий IPA предназначен только для iOS.

## Архитектура

```text
iOS SwiftUI / Android Kotlin
          │
Системные туннели (Network Extension / VpnService)
          │
Общее Go-ядро + маршрутизация / DNS / диагностика
          │
Xray · Mieru · Naive · AmneziaWG · S3 / fedarisha · OpenFlux
```

| Каталог | Назначение |
| --- | --- |
| [core/](core/) | Сетевое Go-ядро, адаптеры и автоматические тесты |
| [apps/ios/](apps/ios/) | Нативное приложение SwiftUI и PacketTunnel |
| [apps/android/](apps/android/) | Клиент Kotlin, VPN-сервис, хранилище, UI и мост JNI |
| [third_party/](third_party/) | Сторонние исходники с оригинальными лицензиями |
| [core/scripts/](core/scripts/) | Кроссплатформенные скрипты сборки ядра |
| [apps/ios/scripts/](apps/ios/scripts/) | Упаковка IPA и тесты Swift-парсера |

## Сборка из исходников

Подробности окружения Go, Swift, xtool, SDK и подписи в [SETUP.md](SETUP.md). Сборка iOS на Linux поддерживается через [xtool](https://github.com/xtool-org/xtool).

```sh
make test-go
make test-swift
make build-ios
```

Отладочная сборка Android:

```sh
cd apps/android
./gradlew assembleDebug
```

## Участие в разработке

Предложения, отчёты об ошибках и небольшие pull request приветствуются. Используйте вымышленные значения в тестовых конфигурациях; реальные ключи и адреса не добавляйте. Правила публикации: [PUBLICATION.md](PUBLICATION.md).

## Лицензия

Собственный исходный код Kagi распространяется по [GNU GPL v3.0-only](LICENSE). Сторонние компоненты сохраняют оригинальные лицензии. Версии, ссылки и тексты лицензий: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
