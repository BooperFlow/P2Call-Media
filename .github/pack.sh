#!/usr/bin/env bash
# Вписывает в установщик версию и контрольные суммы собранных файлов: .github/pack.sh 1.2.3
set -euo pipefail
cd "$(dirname "$0")/.."
sums=''
for file in dist/p2call-media-linux-*; do
  sums+="$(basename "$file")=$(sha256sum "$file" | cut -d' ' -f1) "
done
sed -e "s/@VERSION@/$1/" -e "s/@SUMS@/${sums% }/" install.sh > dist/install.sh
chmod +x dist/install.sh
! grep -q '^\(VERSION\|SUMS\)=.*@' dist/install.sh
