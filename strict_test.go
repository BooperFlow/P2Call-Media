package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/stun/v4"
)

// Роли для tests/strict.sh: там сервер стоит за одним роутером, а P2Call — за другим, и между ними
// маленький интернет. Сами по себе эти проверки ничего не делают.

func role(t *testing.T, name string) {
	if os.Getenv("P2CALL_STRICT") != name {
		t.Skip("нужна только в tests/strict.sh")
	}
}

// TestStrictWorld — интернет: два сервера STUN и один публичный узел.
func TestStrictWorld(t *testing.T) {
	role(t, "world")
	for _, place := range []string{"9.9.9.1:3478", "9.9.9.2:19302"} {
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort(place)))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			data := make([]byte, 1500)
			for {
				size, from, err := conn.ReadFromUDPAddrPort(data)
				if err != nil {
					return
				}
				ask := &stun.Message{Raw: data[:size]}
				if ask.Decode() != nil {
					continue
				}
				at := &stun.XORMappedAddress{IP: from.Addr().Unmap().AsSlice(), Port: int(from.Port())}
				_, _ = conn.WriteToUDPAddrPort(stun.MustBuild(ask, stun.BindingSuccess, at).Raw, from)
			}
		}()
	}
	t.Fatal(http.ListenAndServe("9.9.9.1:80", &board{last: map[string]json.RawMessage{}, readers: map[*reader]bool{}}))
}

type board struct {
	mu      sync.Mutex
	last    map[string]json.RawMessage
	readers map[*reader]bool
}

type reader struct {
	socket *websocket.Conn
	id     string
	wants  []string
}

func (b *board) ServeHTTP(out http.ResponseWriter, ask *http.Request) {
	socket, err := websocket.Accept(out, ask, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	ctx := context.Background()
	say := func(to *websocket.Conn, what ...any) {
		text, _ := json.Marshal(what)
		wait, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_ = to.Write(wait, websocket.MessageText, text)
	}
	var mine []*reader
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, one := range mine {
			delete(b.readers, one)
		}
	}()
	for {
		_, data, err := socket.Read(ctx)
		if err != nil {
			return
		}
		var said []json.RawMessage
		if json.Unmarshal(data, &said) != nil || len(said) < 2 {
			continue
		}
		b.mu.Lock()
		switch string(said[0]) {
		case `"REQ"`:
			one := &reader{socket: socket}
			_ = json.Unmarshal(said[1], &one.id)
			for _, filter := range said[2:] {
				var tags map[string]json.RawMessage
				_ = json.Unmarshal(filter, &tags)
				for name, value := range tags {
					var list []string
					if strings.HasPrefix(name, "#") && json.Unmarshal(value, &list) == nil {
						one.wants = append(one.wants, list...)
					}
				}
			}
			for _, want := range one.wants {
				if event := b.last[want]; event != nil {
					say(socket, "EVENT", one.id, event)
				}
			}
			mine = append(mine, one)
			b.readers[one] = true
			say(socket, "EOSE", one.id)
		case `"EVENT"`:
			var event struct {
				ID   string
				Kind int
				Tags [][]string
			}
			_ = json.Unmarshal(said[1], &event)
			for _, tag := range event.Tags {
				if len(tag) < 2 {
					continue
				}
				if event.Kind == beaconKind {
					b.last[tag[1]] = said[1]
				}
				for one := range b.readers {
					if slices.Contains(one.wants, tag[1]) {
						say(one.socket, "EVENT", one.id, said[1])
					}
				}
			}
			say(socket, "OK", event.ID, true, "")
		}
		b.mu.Unlock()
	}
}

// TestStrictServer — сервер за своим роутером.
func TestStrictServer(t *testing.T) {
	role(t, "server")
	beaconNodes = []string{"ws://9.9.9.1"}
	mirrors = []string{"9.9.9.1:3478", "9.9.9.2:19302"}
	store, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.change(func(c *Config) error {
		c.Links[0].User, c.Links[0].Password = "p2call", "test-password"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	node := newNode(store, &Log{})
	if err := node.start(); err != nil {
		t.Fatal(err)
	}
	go node.work(nil)
	for {
		time.Sleep(3 * time.Second)
		six, ok := node.sixAt()
		conf := store.get()
		external := node.external.Load()
		if external == nil {
			t.Log("адреса пока нет")
			continue
		}
		local, _ := localIP()
		roads := node.door().roads
		roads.mu.Lock()
		many := len(roads.all)
		roads.mu.Unlock()
		t.Log(external, "строгая:", node.strict.Load(), "ровная:", node.steady.Load(), "IPv6:", ok, six.Port(),
			"дорог:", many, "вердикт:", node.blame(&conf, local, *external))
	}
}
