# NE Test — проверка Packet Tunnel через xtool + Feather

Минимальный проект для закрытия главного риска фазы 0:
собирается ли на Linux через xtool iOS-приложение с Network Extension
(`NEPacketTunnelProvider`), и запускается ли туннель после переподписи
через Feather.

## Структура

- `Sources/NETest/App.swift` — SwiftUI-приложение: кнопки Start/Stop VPN
  через `NETunnelProviderManager`.
- `Sources/PacketTunnel/PacketTunnelProvider.swift` — расширение
  `.appex`: поднимает TUN-интерфейс (10.0.0.2/24, DNS 1.1.1.1) и читает
  пакеты (отбрасывает — трафика не будет, но значок VPN появиться должен).
- `Support/PacketTunnel-Info.plist` — `NSExtensionPointIdentifier` =
  `com.apple.networkextension.packet-tunnel`.
- `xtool.yml` — регистрация расширения.

## Сборка (Linux)

```bash
export PATH="$HOME/bin:$HOME/swift/usr/bin:$PATH"
cd ne-test
xtool dev build --configuration release --ipa
# результат: bundle/NETest.ipa (неподписанный)
```

## Проверка на устройстве

1. Переподписать `NETest.ipa` в Feather тем же сертификатом, что и Incy.
2. Установить на iPhone, открыть, нажать **Start VPN**.
3. Критерии успеха:
   - iOS показывает системный запрос на добавление VPN-конфигурации;
   - появляется значок VPN в статус-баре;
   - в Настройки → VPN виден профиль NETest.
4. Дополнительно проверить entitlement в подписанном IPA:

```bash
unzip -o NETest-signed.ipa -d /tmp/netest
openssl smime -inform der -verify -noverify \
  -in /tmp/netest/Payload/NETest.app/embedded.mobileprovision 2>/dev/null \
  | grep -A3 networkextension
# То же для расширения:
openssl smime -inform der -verify -noverify \
  -in /tmp/netest/Payload/NETest.app/PlugIns/PacketTunnel.appex/embedded.mobileprovision 2>/dev/null \
  | grep -A3 networkextension
```

## Если туннель не стартует

- Проверить, что в профиле расширения есть
  `com.apple.developer.networking.networkextension` = `packet-tunnel-provider`.
- Посмотреть логи расширения на устройстве (Console / idevice syslog,
  subsystem `dev.netest.app`).
- Известные проблемы xtool: issues #352 (entitlement NE), #313 (упаковка appex).
