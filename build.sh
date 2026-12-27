#!/usr/bin/env bash
# Собирает программу под всё железо сразу: ./build.sh 1.2.3 [что именно, например linux-arm64]
set -euo pipefail
cd "$(dirname "$0")"
version="${1:-0.0.0}"
want="${2:-}"
mkdir -p dist
build() { # имя, GOOS, GOARCH, GOARM
  [ -z "$want" ] || [ "$want" = "$1" ] || return 0
  local flags="-s -w -X main.version=$version" end=''
  # Окно консоли в Windows не нужно: всё показывает браузер.
  if [ "$2" = windows ]; then flags+=' -H=windowsgui'; end=.exe; fi
  CGO_ENABLED=0 GOOS=$2 GOARCH=$3 GOARM=${4:-} go build -trimpath -ldflags "$flags" -o "dist/p2call-media-$1$end" .
}
build linux-amd64 linux amd64
build linux-arm64 linux arm64
build linux-armv7 linux arm 7
build linux-armv6 linux arm 6
build linux-386 linux 386
build linux-riscv64 linux riscv64
build windows-amd64 windows amd64
build windows-arm64 windows arm64
build macos-arm64 darwin arm64
build macos-amd64 darwin amd64
ls -l dist
