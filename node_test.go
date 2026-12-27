package main

import (
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"
)

// testNode запускает настоящий сервер на свободных портах.
func testNode(t *testing.T) *Node {
	t.Helper()
	store, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	free, _ := net.ListenUDP("udp4", nil)
	port := free.LocalAddr().(*net.UDPAddr).Port
	free.Close()
	if err := store.change(func(c *Config) error {
		c.Port, c.Min, c.Max = port, 20000, 20099
		if port >= 19000 && port < 21000 {
			c.Min, c.Max = 22000, 22099
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	node := newNode(store, &Log{})
	if err := node.start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.stop)
	address := netip.MustParseAddr("127.0.0.1")
	if local, ok := localIP(); ok {
		address = local
	}
	node.external.Store(&address)
	return node
}

func enter(t *testing.T, node *Node, user, password string) (net.PacketConn, error) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	quiet := logging.NewDefaultLoggerFactory()
	quiet.DefaultLogLevel = logging.LogLevelDisabled
	place := "127.0.0.1:" + itoa(node.port)
	client, err := turn.NewClient(&turn.ClientConfig{
		TURNServerAddr: place, STUNServerAddr: place, Conn: conn, Username: user, Password: password,
		Realm: realm, LoggerFactory: quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close(); conn.Close() })
	return client.Allocate()
}

func TestTwoPeopleTalkThroughTheServer(t *testing.T) {
	node := testNode(t)
	// Внешний адрес, которого у компьютера нет: пакеты не должны уходить наружу.
	outside := netip.MustParseAddr("8.8.4.4")
	node.external.Store(&outside)
	link := node.store.get().Links[0]
	one, err := enter(t, node, link.User, link.Password)
	if err != nil {
		t.Fatal(err)
	}
	two, err := enter(t, node, link.User, link.Password)
	if err != nil {
		t.Fatal(err)
	}
	if ip := one.LocalAddr().(*net.UDPAddr).IP.String(); ip != "8.8.4.4" {
		t.Fatal("собеседнику назвали не тот адрес:", ip)
	}
	_, _ = one.WriteTo([]byte("открыть"), two.LocalAddr())
	got := make([]byte, 100)
	for try := range 20 {
		if _, err := two.WriteTo([]byte("привет"), one.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		_ = one.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		size, from, err := one.ReadFrom(got)
		if err == nil {
			if string(got[:size]) != "привет" || from.String() != two.LocalAddr().String() {
				t.Fatal("пришло не то:", string(got[:size]), from)
			}
			break
		}
		if try == 19 {
			t.Fatal("не дошло")
		}
	}
	for _, relay := range node.all() {
		relay.settle()
	}
	if node.store.get().Links[0].Month == 0 {
		t.Fatal("трафик не посчитан")
	}

	// Оба видны владельцу сервера, но без адресов.
	calls := node.calls()
	if len(calls) != 2 || calls[0].Link != link.ID || time.Since(calls[0].Since) > time.Minute {
		t.Fatal("подключения показаны неверно:", calls)
	}
	shown, _ := json.Marshal(calls)
	if at := one.LocalAddr().(*net.UDPAddr); regexp.MustCompile(`\d+\.\d+\.\d+\.\d+`).Match(shown) || strings.Contains(string(shown), at.IP.String()) {
		t.Fatal("в списке подключений виден адрес:", string(shown))
	}

	// Отозванная ссылка перестаёт работать сразу, даже посреди разговора.
	app := &App{store: node.store, node: node, log: node.log}
	if err := app.renewLink(link.ID); err != nil {
		t.Fatal(err)
	}
	if left := len(node.all()); left != 0 {
		t.Fatal("осталось соединений:", left)
	}
	if _, err := enter(t, node, link.User, link.Password); err == nil {
		t.Fatal("по старой ссылке пустили")
	}
}

func TestStrangersAreRefused(t *testing.T) {
	node := testNode(t)
	link := node.store.get().Links[0]
	if _, err := enter(t, node, link.User, "wrong"); err == nil {
		t.Fatal("пустили с чужим паролем")
	}
	if _, err := enter(t, node, "nobody", link.Password); err == nil {
		t.Fatal("пустили незнакомого")
	}
	if node.refused.Load() == 0 {
		t.Fatal("неверные входы не посчитаны")
	}
	_ = node.store.change(func(c *Config) error { c.LimitGB = 1; return nil })
	node.store.count(link.ID, 1e9, time.Now())
	if _, err := enter(t, node, link.User, link.Password); err == nil {
		t.Fatal("пустили сверх лимита")
	}
}

func TestHomeNetworkIsClosed(t *testing.T) {
	node := &Node{}
	at := func(ip string) net.Addr { return &net.UDPAddr{IP: net.ParseIP(ip), Port: 1} }
	for _, one := range []struct {
		client, peer string
		good         bool
	}{
		{"8.8.8.8", "1.1.1.1", true},
		{"8.8.8.8", "192.168.1.1", false},
		{"8.8.8.8", "127.0.0.1", false},
		{"8.8.8.8", "169.254.169.254", false},
		{"8.8.8.8", "10.0.0.5", false},
		{"8.8.8.8", "100.64.0.1", false},
		{"8.8.8.8", "224.0.0.1", false},
		{"8.8.8.8", "::1", false},
		{"8.8.8.8", "::ffff:127.0.0.1", false},
		{"8.8.8.8", "2001:db8::1", false},
		// Сосед по сети помогает соседу, но не за счёт самого сервера.
		{"192.168.1.20", "192.168.1.30", true},
		{"192.168.1.20", "127.0.0.1", false},
		{"192.168.1.20", "169.254.169.254", false},
		// За роутером, подменяющим адреса, может оказаться кто угодно.
		{"192.168.1.1", "192.168.1.30", false},
		{"192.168.1.254", "192.168.1.30", false},
	} {
		if got := node.allowed(at(one.client), net.ParseIP(one.peer)); got != one.good {
			t.Errorf("%s → %s: %v", one.client, one.peer, got)
		}
	}
}

func TestServerItselfIsNotReachable(t *testing.T) {
	node := testNode(t)
	here, ok := localIP()
	if !ok {
		t.Skip("нет сети")
	}
	link := node.store.get().Links[0]
	one, err := enter(t, node, link.User, link.Password)
	if err != nil {
		t.Fatal(err)
	}
	// Другая служба того же компьютера: снаружи до неё через сервер не добраться.
	service, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	relay := node.all()[0]
	size, err := relay.WriteTo([]byte("привет"), &net.UDPAddr{IP: here.AsSlice(), Port: service.LocalAddr().(*net.UDPAddr).Port})
	if err != nil || size == 0 {
		t.Fatal(size, err)
	}
	_ = service.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := service.ReadFrom(make([]byte, 100)); err == nil {
		t.Fatal("дошло до чужой службы")
	}
	_ = one
}

func TestBusyPortIsExplained(t *testing.T) {
	node := testNode(t)
	other := newNode(node.store, &Log{})
	if err := other.start(); err != Fault("port_busy") {
		t.Fatal(err)
	}
}
