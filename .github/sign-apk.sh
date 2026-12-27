#!/usr/bin/env bash
# Подписывает APK и сверяет сертификат с тем, что уже стоит у людей: с чужим обновление не встало бы.
set -euo pipefail
umask 077
root="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
base64 -d <<< "$KEYSTORE" > "$work/key.jks"
tools="$(find "$ANDROID_HOME/build-tools" -mindepth 1 -maxdepth 1 | sort -V | tail -1)"
"$tools/zipalign" -P 16 -f 4 "$1" "$work/aligned.apk"
"$tools/apksigner" sign --ks "$work/key.jks" --ks-key-alias p2call-media \
  --ks-pass env:KEYSTORE_PASSWORD --key-pass env:KEYSTORE_PASSWORD --out "$2" "$work/aligned.apk"
rm -f "$2.idsig"
"$tools/apksigner" verify --print-certs "$2" > "$work/certificate"
grep -q "SHA-256 digest: $(cat "$root/android-certificate")" "$work/certificate"
"$tools/aapt2" dump badging "$2" > "$work/badging"
head -1 "$work/badging"
if grep -q application-debuggable "$work/badging"; then exit 1; fi
