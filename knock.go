package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/chacha20poly1305"
)

// Сервер дома может не открывать порты вовсе. Роутер пропускает к нему ответы тех, кому он написал
// сам. Поэтому тот, кто хочет подключиться, сначала сообщает свой адрес, и сервер шлёт ему навстречу
// пустой пакет: дорога открыта в обе стороны, но только для этого человека.
//
// Адрес приходит двумя путями: зрителей называет стример, который уже подключён, а сам он стучится
// через публичные узлы, запечатав просьбу ключом из ссылки.

const (
	airCall  = 16
	airPunch = 17

	knockKind   = 25519 // мимолётные события: узлы их не хранят
	knockFresh  = 2 * time.Minute
	punchMost   = 8
	punchTimes  = 12
	punchPause  = 150 * time.Millisecond
	knockPauses = 3 * time.Second
)

// punch открывает дорогу к этим адресам. Пакет пустой и уходит считаное число раз: засыпать кого-то
// чужого так не выйдет.
func (n *Node) punch(places []netip.AddrPort) {
	door := n.door()
	if door == nil {
		return
	}
	var good []netip.AddrPort
	for _, place := range places {
		place = netip.AddrPortFrom(place.Addr().Unmap(), place.Port())
		if len(good) < punchMost && n.reachable(place) {
			good = append(good, place)
		}
	}
	if len(good) == 0 {
		return
	}
	go func() {
		for range punchTimes {
			for _, place := range good {
				_, _ = door.WriteToUDPAddrPort([]byte{airMark, airPunch}, place)
			}
			time.Sleep(punchPause)
		}
	}()
}

// reachable — можно ли писать на этот адрес первым.
func (n *Node) reachable(place netip.AddrPort) bool {
	return place.Port() >= 1024 && (n.private || public(place.Addr()) || neighbour(place.Addr()))
}

type knock struct {
	From []string `json:"from"`
	Six  string   `json:"six"`
	// Его сеть меняет порт для каждого адреса.
	Hard bool  `json:"hard"`
	Road bool  `json:"road"`
	At   int64 `json:"at"`
}

// meet идёт навстречу тому, кто постучался.
func (n *Node) meet(said knock) {
	if six, err := netip.ParseAddrPort(said.Six); err == nil {
		n.punchSix(six)
	}
	places := said.places()
	n.punch(places)
	switch {
	case !said.Road:
	case said.Hard && !n.strict.Load():
		n.spray(places)
	case !said.Hard && n.strict.Load():
		n.swarm(places)
	}
}

func (k *knock) places() (places []netip.AddrPort) {
	for _, text := range k.From {
		if place, err := netip.ParseAddrPort(text); err == nil && place.Addr().Unmap().Is4() {
			places = append(places, netip.AddrPortFrom(place.Addr().Unmap(), place.Port()))
		}
	}
	return
}

// knockName — под каким именем стучатся по этой ссылке.
func knockName(link *Link) string { return hex.EncodeToString(derive(link, "knock")[:16]) }

func openKnock(link *Link, content string, now time.Time) (said knock, ok bool) {
	keys, err := keysOf(link)
	if err != nil {
		return said, false
	}
	sealed, err := base64.StdEncoding.DecodeString(content)
	if err != nil || len(sealed) < chacha20poly1305.NonceSizeX {
		return said, false
	}
	box, err := chacha20poly1305.NewX(keys.seal)
	if err != nil {
		return said, false
	}
	size := box.NonceSize()
	text, err := box.Open(nil, sealed[:size], sealed[size:], []byte(knockName(link)))
	if err != nil || json.Unmarshal(text, &said) != nil || now.Sub(time.Unix(said.At, 0)).Abs() > knockFresh {
		return knock{}, false
	}
	return said, len(said.From) > 0 || said.Six != ""
}

// listening — нужны ли узлы: серверу с постоянным адресом стучаться незачем.
func (n *Node) listening() bool {
	conf := n.store.get()
	external := n.external.Load()
	local, ok := localIP()
	return ok && n.running() && !conf.Silent && !n.private && external != nil && *external != local
}

// hearKnocks держит связь с одним узлом и ждёт просьб.
func (n *Node) hearKnocks(node string, done <-chan struct{}) {
	pause := time.Second
	for {
		if n.listening() {
			began := time.Now()
			n.hearSession(node, done)
			if time.Since(began) > time.Minute {
				pause = time.Second
			}
			pause = min(2*pause, 5*time.Minute)
		} else {
			pause = 5 * time.Second
		}
		select {
		case <-done:
			return
		case <-time.After(pause):
		}
	}
}

func (n *Node) hearSession(node string, done <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dial, enough := context.WithTimeout(ctx, 15*time.Second)
	defer enough()
	socket, _, err := websocket.Dial(dial, node, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	socket.SetReadLimit(1 << 16)
	conf := n.store.get()
	names, links := []string{}, map[string]*Link{}
	days := guestDays(time.Now())
	for i := range conf.Links {
		doors := []Link{conf.Links[i]}
		for _, day := range days {
			doors = append(doors, guestOf(&conf.Links[i], day))
		}
		for _, link := range doors {
			name := knockName(&link)
			names, links[name] = append(names, name), &link
		}
	}
	if len(names) == 0 {
		return
	}
	id, _ := random(8)
	ask, _ := json.Marshal([]any{"REQ", id, map[string]any{"kinds": []int{knockKind}, "#x": names, "limit": 0}})
	if socket.Write(dial, websocket.MessageText, ask) != nil {
		return
	}
	version := n.store.linksVersion()
	go func() {
		// Роутеры забывают молчащие соединения, а список ссылок мог измениться.
		beat := time.NewTicker(5 * time.Second)
		defer beat.Stop()
		for count := 1; ; count++ {
			select {
			case <-ctx.Done():
				return
			case <-done:
				cancel()
				return
			case <-beat.C:
			}
			if !n.listening() || n.store.linksVersion() != version || guestDays(time.Now()) != days {
				cancel()
				return
			}
			if count%9 == 0 {
				wait, stop := context.WithTimeout(ctx, 15*time.Second)
				err := socket.Ping(wait)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	last := map[string]time.Time{}
	for {
		_, data, err := socket.Read(ctx)
		if err != nil {
			return
		}
		var message []json.RawMessage
		var event struct {
			Content string
			Tags    [][]string
		}
		if json.Unmarshal(data, &message) != nil || len(message) < 3 || string(message[0]) != `"EVENT"` || json.Unmarshal(message[2], &event) != nil {
			continue
		}
		for _, tag := range event.Tags {
			if len(tag) < 2 || tag[0] != "x" || links[tag[1]] == nil || time.Since(last[tag[1]]) < knockPauses {
				continue
			}
			if said, ok := openKnock(links[tag[1]], event.Content, time.Now()); ok {
				last[tag[1]] = time.Now()
				n.meet(said)
			}
			break
		}
	}
}
