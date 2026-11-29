#!/usr/bin/env bash
# Патчит собранный xtool IPA: добавляет CFBundleIcons в Info.plist приложения.
# Использование: ./scripts/patch-ipa.sh xtool/NETest.ipa
set -euo pipefail

IPA="$1"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

unzip -q "$IPA" -d "$TMP"

python3 - "$TMP" <<'PY'
import plistlib, sys, glob, os, time

tmp = sys.argv[1]
build = time.strftime("%y%m%d%H%M")
for app_plist in glob.glob(os.path.join(tmp, "Payload", "*.app", "Info.plist")) + \
                 glob.glob(os.path.join(tmp, "Payload", "*.app", "PlugIns", "*.appex", "Info.plist")):
    with open(app_plist, "rb") as f:
        info = plistlib.load(f)
    info["CFBundleVersion"] = build
    if app_plist.endswith(".app/Info.plist"):
        info["NSCameraUsageDescription"] = "Камера нужна для сканирования QR-кодов подписок"
        icon_base = "AppIcon"
        info["CFBundleIcons"] = {
            "CFBundlePrimaryIcon": {
                "CFBundleIconFiles": [icon_base],
                "CFBundleIconName": icon_base,
            }
        }
        info.setdefault("CFBundleIcons~ipad", {
            "CFBundlePrimaryIcon": {
                "CFBundleIconFiles": [icon_base],
                "CFBundleIconName": icon_base,
            }
        })
    with open(app_plist, "wb") as f:
        plistlib.dump(info, f)
    print(f"patched {app_plist} (build {build})")
PY

OUT="${IPA%.ipa}-$(date +%y%m%d%H%M).ipa"
(cd "$TMP" && zip -q -r -X "$OLDPWD/$OUT" Payload)
rm "$IPA"
echo "OK: $OUT"
