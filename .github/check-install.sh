#!/usr/bin/env bash
# Ставит сервер на эту машину, пользуется им и убирает. Только для временных машин GitHub:
#   .github/check-install.sh docker|native
set -euo pipefail
[ -n "${GITHUB_ACTIONS:-}" ] || { echo "только на GitHub"; exit 1; }
cd "$(dirname "$0")/.."
how="$1"
flags=(ru --quiet)
[ "$how" = docker ] || flags+=(--native)
python3 -m http.server 8099 --bind 127.0.0.1 --directory dist >/dev/null 2>&1 &
trap 'kill %1' EXIT
from=http://127.0.0.1:8099
install() { sudo env P2CALL_MEDIA_FROM="$from" sh dist/install.sh "${flags[@]}"; }

say() { echo; echo "== $*"; }
login() { sudo p2call-media status | grep -oE 'turn:[^@]+' | head -1 | cut -d: -f2-; }

if [ "$how" = docker ]; then
  say "Прежний сервер из инструкции P2Call: порт освобождается, а ссылка живёт дальше"
  docker run -d --name p2call-media --network host coturn/coturn --user=p2call:old-password --realm=p2call >/dev/null
fi
sudo ufw --force enable >/dev/null
say "Установка"
install
[ "$how" != docker ] || [ "$(login)" = p2call:old-password ]
sudo ufw status | grep -q '3478/udp' && sudo ufw status | grep -q '49160:49400/udp'

say "Стрим через сервер"
go run ./tests/load -login "$(login)" -mbit 10 -viewers 2 -for 5s

say "Прав у сервера нет"
if [ "$how" = docker ]; then
  docker inspect -f '{{.Config.User}} {{.HostConfig.ReadonlyRootfs}} {{.HostConfig.CapDrop}} {{.HostConfig.RestartPolicy.Name}}' p2call-media | tee /dev/stderr | grep -qx '47800:47800 true \[ALL\] unless-stopped'
else
  [ "$(ps -o uid= -p "$(systemctl show -p MainPID --value p2call-media)" | tr -d ' ')" = 47800 ]
fi
sudo stat -c '%a %u' /var/lib/p2call-media/config.json | grep -qx '600 47800'
ss -Hltn 'sport = :47800' | awk '{print $4}' | grep -qx 127.0.0.1:47800

say "Повторная установка ссылку не меняет"
was="$(login)"
install >/dev/null
[ "$(login)" = "$was" ]

say "Переключатель переживает перезапуск"
sudo p2call-media off
sudo p2call-media restart; sleep 3
sudo p2call-media health
[ -z "$(ss -Hlun 'sport = :3478')" ]
sudo p2call-media on
[ -n "$(ss -Hlun 'sport = :3478')" ]

say "Меню"
said="$(printf '2\nПапа\n0\n' | sudo p2call-media menu)"
grep -q 'Папа' <<< "$said"

say "Удаление"
sudo p2call-media remove --yes
[ ! -e /var/lib/p2call-media ] && [ ! -e /usr/local/bin/p2call-media ] && [ -z "$(ss -Hlun 'sport = :3478')" ]
if sudo ufw status | grep -q 3478; then exit 1; fi
[ -z "$(docker ps -aq --filter name=p2call-media)" ]

say "Подменённую программу установщик не запускает"
printf x >> dist/p2call-media-linux-amd64
if install; then echo "установилась подделка"; exit 1; fi
[ ! -e /usr/local/bin/p2call-media ]
