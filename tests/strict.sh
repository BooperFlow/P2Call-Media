#!/usr/bin/env bash
# Сервер за закрытым роутером, P2Call — за другим. Настоящие роутеры заменяет nftables.
#
#   tests/strict.sh <роутер сервера> <роутер P2Call> <IPv6: 4 или 6> <команда…>
#
# С NEAR=1 команда запускается дважды: дома у сервера и снаружи. Роутер бывает soft (домашний: порт снаружи один на всех) и hard (мобильный оператор: для каждого
# собеседника свой). Обычных прав достаточно: сеть живёт в отдельном пространстве имён.
set -euo pipefail
export PATH="$PATH:/sbin:/usr/sbin"
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tester=$(mktemp -d)
	trap 'rm -rf "$tester"' EXIT
	go test -c -o "$tester/roles" .
	ROLES="$tester" unshare -rnm --pid --fork --kill-child bash "$PWD/tests/strict.sh" inside "$@"
	exit
fi
shift
home=$1 mobile=$2 six=$3
shift 3

mount -t proc proc /proc
mount -t tmpfs tmpfs /run
mkdir /run/netns
printf '127.0.0.1 localhost\n9.9.9.2 stun.l.google.com\n9.9.9.1 stun.cloudflare.com\n' > "$ROLES/hosts"
mount --bind "$ROLES/hosts" /etc/hosts
: > "$ROLES/resolv"
mount --bind "$ROLES/resolv" "$(readlink -f /etc/resolv.conf)"

for name in world homegw server mobgw client; do
	ip netns add $name
	ip -n $name link set lo up
	ip netns exec $name sysctl -qw net.ipv6.conf.default.accept_dad=0 net.ipv6.conf.all.accept_dad=0
done
ip -n world link add br0 type bridge
ip -n world link set br0 up
ip -n world addr add 9.9.9.1/24 dev br0
ip -n world addr add 9.9.9.2/24 dev br0
ip -n world addr add 2620:fe:0:1::1/64 dev br0

# side <роутер> <дом> <вид> <внешний> <сеть> <номер IPv6>
side() {
	local gw=$1 inner=$2 kind=$3 wan=$4 lan=$5 net=$6
	ip -n world link add "w$gw" type veth peer name wan0 netns "$gw"
	ip -n world link set "w$gw" master br0 up
	ip -n "$gw" link add lan0 type veth peer name eth0 netns "$inner"
	ip -n "$gw" link set wan0 up
	ip -n "$gw" link set lan0 up
	ip -n "$inner" link set eth0 up
	ip -n "$gw" addr add "$wan/24" dev wan0
	ip -n "$gw" addr add "$lan.1/24" dev lan0
	ip -n "$inner" addr add "$lan.5/24" dev eth0
	ip -n "$inner" route add default via "$lan.1"
	ip netns exec "$gw" sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
	local how="masquerade"
	[ "$kind" = hard ] && how="masquerade random,fully-random"
	ip netns exec "$gw" nft -f - <<-N
		table inet box {
			chain post { type nat hook postrouting priority 100; meta nfproto ipv4 oifname "wan0" $how; }
			chain pass { type filter hook forward priority 0; policy drop;
				ct state established,related accept; iifname "lan0" accept; }
			chain own { type filter hook input priority 0; policy accept;
				iifname "wan0" meta l4proto udp ct state new drop; }
		}
	N
	if [ "$six" = 6 ]; then
		ip -n "$gw" addr add "2620:fe:0:1::$net/64" dev wan0
		ip -n "$gw" addr add "2620:fe:0:$net::1/64" dev lan0
		ip -n "$inner" addr add "2620:fe:0:$net::5/64" dev eth0
		ip -n "$inner" route add default via "2620:fe:0:$net::1"
		ip -n "$gw" route add default via 2620:fe:0:1::1
		ip -n world route add "2620:fe:0:$net::/64" via "2620:fe:0:1::$net"
	fi
}
side homegw server "$home" 9.9.9.10 "${HOME_LAN:-192.168.50}" 50
side mobgw client "$mobile" 9.9.9.20 100.64.7 64
ip netns exec world sysctl -qw net.ipv6.conf.all.forwarding=1

P2CALL_STRICT=world ip netns exec world "$ROLES/roles" -test.run TestStrictWorld -test.timeout 0 &
sleep 1
# С SIDE=server команда запускается на том же устройстве, что и сервер, а HOME_LAN=100.64.9 — это сервер
# на телефоне в мобильной сети.
# BASE=1: у сервера есть и база данных, а команда получает код подключения к ней.
if [ -n "${BASE:-}" ]; then
	P2CALL_STRICT=base P2CALL_BASE_CODE="$ROLES/code" ip netns exec server "$ROLES/roles" -test.run TestBaseAtHome -test.timeout 0 -test.v &
	for _ in $(seq 40); do [ -s "$ROLES/code" ] && break; sleep 0.5; done
	sleep 3
	ip netns exec "${SIDE:-client}" env P2CALL_TEST_CODE="$(cat "$ROLES/code")" P2CALL_NODES=ws://9.9.9.1 "$@"
	exit
fi
P2CALL_STRICT=server ip netns exec server "$ROLES/roles" -test.run TestStrictServer -test.timeout 0 -test.v &
sleep 5
# NEAR=1: ссылка есть только у того, кто дома рядом с сервером, а второй стучится снаружи без неё.
if [ -n "${NEAR:-}" ]; then
	export P2CALL_SHARE="$ROLES/share"
	ip netns exec server env P2CALL_SIDE=home P2CALL_STRICT=ws://9.9.9.1 "$@" &
	near=$!
	ip netns exec client env P2CALL_SIDE=away P2CALL_STRICT=ws://9.9.9.1 "$@"
	wait $near
	exit
fi
ip netns exec "${SIDE:-client}" env P2CALL_STRICT=ws://9.9.9.1 "$@"
