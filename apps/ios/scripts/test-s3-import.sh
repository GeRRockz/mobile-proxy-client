#!/usr/bin/env bash
# Linux-тесты импорта/валидации fedarisha (S3): компилируют
# Sources/Kagi/ShareLinkParser.swift (чистый Foundation) вместе с
# scripts/s3-import-tests.swift через swiftc и запускают бинарь.
# App.swift сюда не входит — тянет SwiftUI.
# Использование: ./scripts/test-s3-import.sh [путь к swiftc]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
PARSER="$APP_DIR/Sources/Kagi/ShareLinkParser.swift"
TESTS="$SCRIPT_DIR/s3-import-tests.swift"

SWIFT="${1:-}"
if [[ -z "$SWIFT" ]]; then
    if command -v swiftc >/dev/null 2>&1; then
        SWIFT="$(command -v swiftc)"
    elif [[ -x "$HOME/swift/usr/bin/swiftc" ]]; then
        SWIFT="$HOME/swift/usr/bin/swiftc"
    else
        echo "swiftc не найден: передайте путь аргументом" >&2
        exit 2
    fi
fi

BIN="$(mktemp --tmpdir s3-import-tests.XXXXXX)"
trap 'rm -f "$BIN"' EXIT

"$SWIFT" -parse-as-library "$PARSER" "$TESTS" -o "$BIN"
"$BIN"
