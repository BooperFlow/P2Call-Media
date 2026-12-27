#!/usr/bin/env bash
# В репозитории не место ссылкам на настоящие серверы, ключам и адресам чьей-то домашней сети.
set -euo pipefail
pattern='turn:p[0-9a-f]{10}:[0-9a-f]{32}@|[a-z0-9]{20}\.supabase\.(co|in)|sb_(publishable|secret)_[A-Za-z0-9_-]{10,}|BEGIN [A-Z ]*PRIVATE KEY|192\.168\.178\.[0-9]+'
found="$(git log --all -p --no-color -- . ':!.github/check-leaks.sh' | grep -E '^\+' | grep -Eo "$pattern" | sort -u || true)"
if [ -n "$found" ]; then
  sed -E 's/^(.{10}).*/\1…/' <<< "$found"
  exit 1
fi
echo "Ссылок и ключей нет"
