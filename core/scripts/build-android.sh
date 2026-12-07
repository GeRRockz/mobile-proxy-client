#!/usr/bin/env bash
# Кросс-сборка tunnelcore (Xray-core и др.) в libtunnelcore.so для Android на Linux.
# Использование: ./scripts/build-android.sh [abi...]
#   Без аргументов собирает arm64-v8a и x86_64.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CORE="$ROOT/core"
OUT="$ROOT/build/android/jni"
NDK="${ANDROID_NDK_HOME:-$HOME/android-sdk/ndk/27.2.12479018}"
if [ ! -d "$NDK" ]; then
  echo "NDK не найден: $NDK (задайте ANDROID_NDK_HOME)" >&2
  exit 1
fi
TOOLCHAIN="$NDK/toolchains/llvm/prebuilt/linux-x86_64/bin"
MIN_SDK=26

ABIS=("$@")
if [ ${#ABIS[@]} -eq 0 ]; then
  ABIS=(arm64-v8a x86_64)
fi

export PATH="$HOME/go/bin:$PATH"
export GOPATH="$HOME/gopath"
export GOOS=android CGO_ENABLED=1

cd "$CORE"
go mod tidy

for ABI in "${ABIS[@]}"; do
  case "$ABI" in
    arm64-v8a)   GOARCH=arm64;  CLANG="$TOOLCHAIN/aarch64-linux-android$MIN_SDK-clang" ;;
    armeabi-v7a) GOARCH=arm;    CLANG="$TOOLCHAIN/armv7a-linux-androideabi$MIN_SDK-clang" ;;
    x86_64)      GOARCH=amd64;  CLANG="$TOOLCHAIN/x86_64-linux-android$MIN_SDK-clang" ;;
    *) echo "Неизвестный ABI: $ABI" >&2; exit 1 ;;
  esac

  echo "==> $ABI (GOARCH=$GOARCH)"
  export GOARCH CC="$CLANG"
  DEST="$OUT/$ABI"
  mkdir -p "$DEST"
  go build -buildmode=c-shared -trimpath -ldflags "-s -w -checklinkname=0" \
    -o "$DEST/libtunnelcore.so" .

  # JNI-шим → libkagijni.so (линкуется с libtunnelcore.so)
    "$CLANG" -shared -fPIC -O2 -Wall -Wextra \
    -I"$DEST" -L"$DEST" \
    -o "$DEST/libkagijni.so" \
    "$ROOT/apps/android/corebridge/src/main/cpp/tunnelcore_jni.c" \
    -ltunnelcore
done

# Заголовок общий для всех ABI
cp "$OUT/${ABIS[0]}/libtunnelcore.h" "$OUT/libtunnelcore.h"
rm -f "$OUT"/*/libtunnelcore.h

echo "Готово: $OUT"
