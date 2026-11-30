# Восстановление окружения разработки (Linux)

Проект собирается полностью на Linux, без macOS. Проверено на Ubuntu 26.04 x86_64.

## 1. Системные пакеты

```bash
sudo apt update
sudo apt install -y build-essential usbmuxd libimobiledevice-utils \
  liblzma-dev libimobiledevice-dev libplist-dev libusbmuxd-dev \
  libimobiledevice-glue-dev
```

## 2. Swift 6.4.3

```bash
cd ~ && curl -fL -o swift.tar.gz \
  "https://download.swift.org/swift-6.4.3-release/ubuntu2604/swift-6.4.3-RELEASE/swift-6.4.3-RELEASE-ubuntu26.04.tar.gz"
mkdir -p ~/swift && tar -xzf swift.tar.gz -C ~/swift --strip-components=1 && rm swift.tar.gz
~/swift/usr/bin/swift --version
```

## 3. Go

```bash
cd ~ && curl -fL -o go.tar.gz "https://go.dev/dl/go1.27.4.linux-amd64.tar.gz"
tar -xzf go.tar.gz && rm go.tar.gz
~/go/bin/go version
```

## 4. xtool (с патчем!)

Сборка вести на диске, НЕ в /tmp (tmpfs в RAM — сборка SDK там зависает от нехватки памяти).

```bash
mkdir -p ~/projects && cd ~/projects
git clone https://github.com/xtool-org/xtool xtool-src
cd xtool-src
git checkout 9f7663744778d9b9449ab3fcee9170b0d1e55eaf   # версия, на которой проверено
git apply <путь-к-репо>/patches/xtool-all_load.patch    # фикс: классы расширений вырезаются линкером
export PATH="$HOME/swift/usr/bin:$PATH"
swift build -c release --product xtool                  # ~5 минут
mkdir -p ~/bin && cp .build/release/xtool ~/bin/xtool
```

Патч добавляет `-all_load` при линковке app extensions: без него статическая
библиотека расширения линкуется пустой (principal class вырезается, т.к. на неё
нет прямых ссылок — NSExtensionMain ищет её в рантайме) и туннель падает.

## 5. Darwin SDK из Xcode.xip

Скачать Xcode 27.2 (нужен Apple ID, в браузере): https://developer.apple.com/download/all/?q=Xcode
Положить в ~/Загрузки (или указать свой путь):

```bash
export PATH="$HOME/bin:$HOME/swift/usr/bin:$PATH"
xtool sdk build ~/Загрузки/Xcode_27.2.xip ~/darwin-sdk   # ~80 секунд, на ДИСКЕ
xtool sdk install ~/darwin-sdk/darwin.xtoolsdk
swift sdk list   # должно показать: darwin
```

## 6. Сборка Go-ядра (TunnelCore.xcframework)

```bash
./core/scripts/build-ios.sh
# результат: build/ios/TunnelCore.xcframework
# скопировать в приложение:
rm -rf apps/ios/Frameworks/TunnelCore.xcframework
cp -r build/ios/TunnelCore.xcframework apps/ios/Frameworks/
```

## 7. Сборка IPA

```bash
cd apps/ios
xtool dev build --ipa          # НЕ release: release-конфиг swiftbuild собирает пустые dylib/артефакты
./scripts/patch-ipa.sh xtool/NETest.ipa
# результат: xtool/NETest-<дата>.ipa (с иконкой CFBundleIcons и уникальной версией)
```

## 8. Подпись и установка

- Подпись на устройстве через **GBox** (Feather на наших IPA падает).
- Сертификат должен иметь Network Extensions entitlement (проверено: профиль,
  которым подписан рабочий Incy, подходит).
- Проверка entitlement в подписанном IPA:
  `unzip -p app.ipa Payload/*.app/embedded.mobileprovision | openssl smime -inform der -verify -noverify 2>/dev/null | grep -A3 networkextension`

## 9. Отладка на устройстве

```bash
idevice_id -l                    # телефон по USB, «Доверять»
idevicesyslog > ~/logs/syslog.txt   # лог (писать на диск, не в /tmp!)
idevicecrashreport -e ~/logs/crashes  # crash-reports расширения
```

## Известные грабли (кратко)

1. xtool без патча → пустой бинарник расширения → краш в ExtensionFoundation.
2. `$(PRODUCT_MODULE_NAME)` в Info.plist расширения xtool не подставляет — писать класс явно.
3. Без иконки + CFBundleIcons сайдлоад-подписанты падают — делает patch-ipa.sh.
4. `setenv` из Swift не виден Go runtime — fd передаётся через `setTunFd()`.
5. tun-inbound Xray требует `"name": "utunN"` в settings.
6. SwiftPM dynamic library для iOS на OSS-тулчейне собирает пустые dylib — не использовать.
7. Тяжёлые сборки только на диске: /tmp — это RAM (14 ГБ всего).
8. Подписка отдаёт XRAY_JSON при User-Agent «Happ/1.0».
