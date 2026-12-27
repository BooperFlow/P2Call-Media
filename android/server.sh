#!/usr/bin/env bash
# Кладёт собранный сервер туда, где его найдёт сборка APK.
set -euo pipefail
cd "$(dirname "$0")"
for pair in arm64-v8a:arm64 armeabi-v7a:armv7 x86_64:amd64; do
  file="../dist/p2call-media-linux-${pair#*:}"
  [ -f "$file" ] || continue
  mkdir -p "app/src/main/jniLibs/${pair%:*}"
  cp "$file" "app/src/main/jniLibs/${pair%:*}/libserver.so"
done
