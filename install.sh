#!/bin/sh
# Ставит медиасервер P2Call. Запуск:
#   curl -fsSL https://github.com/BooperFlow/P2Call-Media/releases/latest/download/install.sh | sudo sh -s ru
# Дополнительно: --native — без Docker, --quiet — без вопросов в конце.
# Повторный запуск обновляет сервер, ссылки при этом остаются прежними.
set -eu

VERSION='@VERSION@'
SUMS='@SUMS@'
FROM="${P2CALL_MEDIA_FROM:-https://github.com/BooperFlow/P2Call-Media/releases/download/v$VERSION}"
NAME=p2call-media
DATA=/var/lib/p2call-media
LIB=/usr/local/lib/p2call-media
COMMAND=/usr/local/bin/p2call-media
# Под этим номером сервер работает и в контейнере, и без него. Прав у него нет никаких.
OWNER=47800

lang='' native='' quiet=''
for arg in "$@"; do
  case "$arg" in
    ru|en) lang=$arg ;;
    --native) native=1 ;;
    --quiet) quiet=1 ;;
    *) echo "unknown option: $arg" >&2; exit 2 ;;
  esac
done
[ -n "$lang" ] || case "${LC_ALL:-${LANG:-}}" in ru*|be*|uk*) lang=ru ;; *) lang=en ;; esac

# tell 'по-русски' 'in English'
tell() { if [ "$lang" = ru ]; then echo "$1"; else echo "$2"; fi; }
fail() { tell "Ошибка: $1" "Error: $2" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

[ "$(uname -s)" = Linux ] || fail 'этот установщик для Linux' 'this installer is for Linux'
[ "$(id -u)" = 0 ] || fail 'запустите с sudo' 'run it with sudo'

case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  armv7*|armv8l) arch=armv7 ;;
  armv6*) arch=armv6 ;;
  i?86) arch=386 ;;
  riscv64) arch=riscv64 ;;
  *) fail "неизвестный процессор $(uname -m)" "unknown processor $(uname -m)" ;;
esac
# Система может быть 32-битной и на 64-битном процессоре.
case "$arch$(getconf LONG_BIT 2>/dev/null || echo 64)" in arm6432) arch=armv7 ;; amd6432) arch=386 ;; esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

file="p2call-media-linux-$arch"
tell "Скачиваем P2Call Media $VERSION ($arch)…" "Downloading P2Call Media $VERSION ($arch)…"
if have curl; then curl -fsSL --retry 3 -o "$work/p2call-media" "$FROM/$file"
elif have wget; then wget -qO "$work/p2call-media" "$FROM/$file"
else fail 'нужен curl или wget' 'curl or wget is needed'; fi || fail 'не скачалось с GitHub' 'could not download from GitHub'
sum=$(echo "$SUMS" | tr ' ' '\n' | sed -n "s/^$file=//p")
[ -n "$sum" ] && [ "$(sha256sum "$work/p2call-media" | cut -d' ' -f1)" = "$sum" ] ||
  fail 'файл повреждён или подменён: контрольная сумма не сошлась' 'the file is damaged or replaced: checksum mismatch'
chmod 755 "$work/p2call-media"
"$work/p2call-media" version >/dev/null || fail 'программа не запускается на этом процессоре' 'the program does not run on this processor'

# Прежний сервер из инструкции P2Call: освобождаем порт, а ссылки на него оставляем рабочими.
login=''
if have docker && docker inspect "$NAME" >/dev/null 2>&1; then
  if [ ! -f "$DATA/config.json" ]; then
    login=$(docker inspect -f '{{range .Args}}{{println .}}{{end}}' "$NAME" | sed -n 's/^--user=//p' | head -1)
  fi
  docker rm -f "$NAME" >/dev/null
fi
if have systemctl && systemctl cat "$NAME.service" >/dev/null 2>&1; then
  systemctl disable --now "$NAME.service" >/dev/null 2>&1 || true
  rm -f "/etc/systemd/system/$NAME.service"
  systemctl daemon-reload
fi

mkdir -p "$DATA"
chown -R "$OWNER:$OWNER" "$DATA"
chmod 700 "$DATA"

get_docker() {
  have docker && return 0
  tell 'Ставим Docker…' 'Installing Docker…'
  if have apt-get; then
    export DEBIAN_FRONTEND=noninteractive
    { apt-get update -q && apt-get install -yq --no-install-recommends docker.io; } >"$work/log" 2>&1
  elif have apk; then { apk add docker && rc-update add docker default; } >"$work/log" 2>&1
  elif have pacman; then pacman -Sy --noconfirm --needed docker >"$work/log" 2>&1
  elif have zypper; then zypper -n install docker >"$work/log" 2>&1
  elif have dnf; then dnf install -yq moby-engine >"$work/log" 2>&1 || dnf install -yq docker-ce >"$work/log" 2>&1
  else return 1; fi
}

wait_docker() {
  if have systemctl; then systemctl enable --now docker >/dev/null 2>&1 || true
  elif have rc-service; then rc-service docker start >/dev/null 2>&1 || true
  fi
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    docker info >/dev/null 2>&1 && return 0
    sleep 1
  done
  return 1
}

# Образ собираем прямо здесь из проверенного файла: внутри ничего, кроме него.
in_docker() {
  get_docker && wait_docker || return 1
  tar -C "$work" --owner=0 --group=0 -cf - p2call-media |
    docker import -c 'ENTRYPOINT ["/p2call-media"]' -c 'CMD ["serve"]' - "$NAME:$VERSION" >/dev/null || return 1
  docker run -d --name "$NAME" --restart unless-stopped --network host \
    --user "$OWNER:$OWNER" --read-only --cap-drop ALL --security-opt no-new-privileges \
    --memory 512m --pids-limit 200 --log-opt max-size=5m --log-opt max-file=2 \
    -v "$DATA:/data" -e P2CALL_MEDIA_DIR=/data -e "P2CALL_MEDIA_LOGIN=$login" \
    "$NAME:$VERSION" >/dev/null || { docker rm -f "$NAME" >/dev/null 2>&1; return 1; }
  # Старые образы больше не нужны.
  for old in $(docker images -q "$NAME" | sort -u); do
    [ "$old" = "$(docker images -q "$NAME:$VERSION")" ] || docker rmi "$old" >/dev/null 2>&1 || true
  done
  how=docker
}

on_its_own() {
  have systemctl && [ -d /run/systemd/system ] ||
    fail 'Docker не поставился, а systemd в системе нет' 'Docker did not install and the system has no systemd'
  mkdir -p "$LIB"
  install -m 755 "$work/p2call-media" "$LIB/server"
  # systemd не запустит программу от имени, которого в системе нет.
  if ! getent passwd "$OWNER" >/dev/null; then
    groupadd -r -g "$OWNER" "$NAME" 2>/dev/null || true
    useradd -K SYS_UID_MAX=65000 -r -u "$OWNER" -g "$OWNER" -d "$DATA" -M -s /usr/sbin/nologin "$NAME" ||
      fail 'не создать пользователя для сервера' 'cannot create a user for the server'
  fi
  cat >"/etc/systemd/system/$NAME.service" <<END
[Unit]
Description=P2Call Media
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=$LIB/server serve
Environment=P2CALL_MEDIA_DIR=$DATA
Environment=P2CALL_MEDIA_LOGIN=$login
User=$OWNER
Group=$OWNER
Restart=always
RestartSec=3
MemoryMax=512M
TasksMax=200
NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ReadWritePaths=$DATA
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_NETLINK AF_UNIX
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
END
  chmod 600 "/etc/systemd/system/$NAME.service"
  systemctl daemon-reload
  systemctl enable --now "$NAME.service" >/dev/null 2>&1
  how=systemd
}

how=''
if [ -n "$native" ] || ! in_docker; then
  [ -n "$native" ] || tell 'Docker здесь не работает. Ставим без него.' 'Docker does not work here. Installing without it.'
  on_its_own
fi

cat >"$work/command" <<'END'
#!/bin/sh
# Команда p2call-media: всё о медиасервере P2Call на этом компьютере.
set -eu
HOW='@HOW@' DATA=/var/lib/p2call-media NAME=p2call-media LANGUAGE_SET='@LANG@'
[ "$(id -u)" = 0 ] || exec sudo "$0" "$@"
have() { command -v "$1" >/dev/null 2>&1; }
tell() { if [ "$LANGUAGE_SET" = ru ]; then echo "$1"; else echo "$2"; fi; }
inside() {
  if [ "$HOW" = docker ]; then
    if [ -t 0 ] && [ -t 1 ]; then docker exec -it "$NAME" /p2call-media "$@"; else docker exec -i "$NAME" /p2call-media "$@"; fi
  else
    # От имени root настройки достались бы root, и сервер их уже не прочитал бы.
    export P2CALL_MEDIA_DIR=$DATA
    if have setpriv; then setpriv --reuid "$NAME" --regid "$NAME" --clear-groups /usr/local/lib/p2call-media/server "$@"
    else su -s /bin/sh -c '"$0" "$@"' "$NAME" -- /usr/local/lib/p2call-media/server "$@"; fi
  fi
}
# Открывает порты сервера в экране системы (add) или закрывает (delete).
firewall() {
  ports=$(inside ports </dev/null | tr -d '\r') || return 0
  set -- "$1" $ports
  [ $# = 4 ] || return 0
  if have ufw && ufw status 2>/dev/null | grep -q '^Status: active'; then
    if [ "$1" = add ]; then ufw allow "$2/udp" >/dev/null; ufw allow "$3:$4/udp" >/dev/null
    else ufw delete allow "$2/udp" >/dev/null; ufw delete allow "$3:$4/udp" >/dev/null; fi
  elif have firewall-cmd && firewall-cmd --state >/dev/null 2>&1; then
    act=$([ "$1" = add ] && echo add || echo remove)
    firewall-cmd -q --permanent "--$act-port=$2/udp" "--$act-port=$3-$4/udp" && firewall-cmd -q --reload
  elif have iptables && iptables -S INPUT 2>/dev/null | grep -Eq '^-P INPUT DROP|-j (DROP|REJECT)'; then
    for port in "$2" "$3:$4"; do
      if [ "$1" = add ]; then
        iptables -C INPUT -p udp --dport "$port" -j ACCEPT 2>/dev/null || iptables -I INPUT -p udp --dport "$port" -j ACCEPT
      else iptables -D INPUT -p udp --dport "$port" -j ACCEPT 2>/dev/null || true; fi
    done
    if have netfilter-persistent; then netfilter-persistent save >/dev/null 2>&1 || true; fi
  fi
}
case "${1:-menu}" in
  menu)
    firewall_was=$(inside ports </dev/null || true)
    inside menu "$LANGUAGE_SET"
    [ "$firewall_was" = "$(inside ports </dev/null || true)" ] || firewall add ;;
  status|who|on|off) inside "$1" "$LANGUAGE_SET" ;;
  panel|ports|health|version) inside "$1" ;;
  firewall) firewall add ;;
  restart) if [ "$HOW" = docker ]; then docker restart "$NAME" >/dev/null; else systemctl restart "$NAME"; fi ;;
  logs) if [ "$HOW" = docker ]; then docker logs --tail 100 "$NAME"; else journalctl -u "$NAME" -n 100 --no-pager; fi ;;
  update)
    script=$(mktemp)
    trap 'rm -f "$script"' EXIT
    address=https://github.com/BooperFlow/P2Call-Media/releases/latest/download/install.sh
    if have curl; then curl -fsSL -o "$script" "$address"; else wget -qO "$script" "$address"; fi
    if [ "$HOW" = docker ]; then sh "$script" "$LANGUAGE_SET" --quiet; else sh "$script" "$LANGUAGE_SET" --quiet --native; fi ;;
  remove)
    if [ "${2:-}" != --yes ]; then
      tell 'Сервер остановится, а ссылки пропадут. Напишите «да», чтобы убрать:' 'The server will stop and its links will be lost. Type "yes" to uninstall:'
      read -r answer
      case "$answer" in да|Да|yes|y) ;; *) exit 1 ;; esac
    fi
    firewall delete || true
    if [ "$HOW" = docker ]; then
      docker rm -f "$NAME" >/dev/null
      docker images -q "$NAME" | sort -u | xargs -r docker rmi -f >/dev/null 2>&1 || true
    else
      systemctl disable --now "$NAME" >/dev/null 2>&1 || true
      rm -f "/etc/systemd/system/$NAME.service"
      systemctl daemon-reload
      userdel "$NAME" 2>/dev/null || true
    fi
    rm -rf "$DATA" /usr/local/lib/p2call-media /usr/local/bin/p2call-media
    tell 'Сервер убран.' 'The server was uninstalled.' ;;
  *)
    tell 'p2call-media — меню; ещё: status, who, on, off, restart, logs, firewall, update, remove' \
      'p2call-media opens the menu; also: status, who, on, off, restart, logs, firewall, update, remove' ;;
esac
END
sed "s/@HOW@/$how/; s/@LANG@/$lang/" "$work/command" >"$work/command.ready"
install -m 755 "$work/command.ready" "$COMMAND"

tell 'Запускаем…' 'Starting…'
ready=''
for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
  if "$COMMAND" health >/dev/null 2>&1; then ready=1; break; fi
  sleep 1
done
if [ -z "$ready" ]; then
  "$COMMAND" logs 2>&1 | tail -5 >&2
  fail 'сервер не запустился, причина выше' 'the server did not start, the reason is above'
fi
"$COMMAND" firewall
tell "Готово. Сервер запускается сам вместе с системой." "Done. The server starts by itself with the system."
"$COMMAND" status
tell 'Настроить: sudo p2call-media' 'Settings: sudo p2call-media'
if [ -z "$quiet" ] && [ -t 1 ] && [ -e /dev/tty ]; then "$COMMAND" menu </dev/tty || true; fi
