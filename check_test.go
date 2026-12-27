package main

import (
	"net"
	"net/netip"
	"testing"

	"github.com/pion/stun/v4"
)

// fakeJudge — STUN-сервер с двумя адресами. С honest отвечает со второго, когда просят.
func fakeJudge(t *testing.T, honest bool) string {
	t.Helper()
	first, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	second, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2)})
	if err != nil {
		t.Skip("второго адреса нет")
	}
	t.Cleanup(func() { first.Close(); second.Close() })
	go func() {
		data := make([]byte, 1500)
		for {
			size, from, err := first.ReadFromUDP(data)
			if err != nil {
				return
			}
			ask := &stun.Message{Raw: append([]byte(nil), data[:size]...)}
			if ask.Decode() != nil {
				continue
			}
			// Судье нужен второй адрес из интернета: называем его, а отвечаем со своего.
			said := stun.MustBuild(stun.NewTransactionIDSetter(ask.TransactionID), stun.BindingSuccess,
				&stun.XORMappedAddress{IP: from.IP, Port: from.Port})
			_ = (&stun.MappedAddress{IP: net.IPv4(8, 8, 4, 4), Port: 3478}).AddToAs(said, otherAddress)
			if ask.Contains(changeRequest) {
				if honest {
					_, _ = second.WriteToUDP(said.Raw, from)
				}
				continue
			}
			_, _ = first.WriteToUDP(said.Raw, from)
		}
	}()
	return first.LocalAddr().String()
}

func TestOutsideCheck(t *testing.T) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	door := newFront(conn)
	go door.listen()
	node := &Node{burnt: nil}
	if got := node.knock(door, []string{fakeJudge(t, true)}); got != open {
		t.Fatal("открытый порт назван:", got)
	}
	if got := node.knock(door, nil); got != unknown {
		t.Fatal("без судей получилось:", got)
	}
}

func TestVerdicts(t *testing.T) {
	home := netip.MustParseAddr("192.168.1.5")
	white := netip.MustParseAddr("93.184.216.34")
	for _, one := range []struct {
		local, external netip.Addr
		router          *router
		asked           bool
		want            string
	}{
		{white, white, nil, false, "host"},
		{home, white, nil, false, "router"},
		{home, white, nil, true, "router_refused"},
		{home, white, &router{outside: netip.MustParseAddr("100.64.3.3")}, true, "provider"},
		{netip.MustParseAddr("10.0.0.4"), white, nil, false, "cloud"},
	} {
		node := &Node{router: one.router}
		got := node.blame(&Config{Router: one.asked}, one.local, one.external)
		if got != one.want {
			t.Errorf("%s за %s: %s, а не %s", one.local, one.external, got, one.want)
		}
	}
}

func TestHomeServerNeedsNoOpenPorts(t *testing.T) {
	home, white := netip.MustParseAddr("192.168.1.5"), netip.MustParseAddr("93.184.216.34")
	node := &Node{}
	node.steady.Store(true)
	if got := node.blame(&Config{}, home, white); got != "p2p" {
		t.Fatal(got)
	}
	// Выключили поиск сервера — навстречу он не пойдёт.
	if got := node.blame(&Config{Silent: true}, home, white); got != "router" {
		t.Fatal(got)
	}
	if got := node.blame(&Config{}, white, white); got != "host" {
		t.Fatal(got)
	}
}

func TestGatewayIsRead(t *testing.T) {
	table := "Iface\tDestination\tGateway\tFlags\nwlan0\t0002A8C0\t00000000\t0001\nwlan0\t00000000\t0102A8C0\t0003\n"
	if got := readGateway(table); got.String() != "192.168.2.1" {
		t.Fatal(got)
	}
	if readGateway("чепуха").IsValid() {
		t.Fatal("роутер из ничего")
	}
}
