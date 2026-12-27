package main

import (
	"math/rand/v2"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

type gate string

const (
	open    gate = "open"
	closed  gate = "closed"
	unknown gate = "unknown"
)

// Check — доберутся ли до сервера люди из интернета и что делать, если нет.
type Check struct {
	At       time.Time `json:"at"`
	External string    `json:"external"`
	Local    string    `json:"local"`
	Main     gate      `json:"main"`
	Relay    gate      `json:"relay"`
	// Verdict — ключ из texts.json: verdict_… и что делать, hint_….
	Verdict string `json:"verdict"`
}

// check узнаёт, открыт ли порт на самом деле, а не только у нас. Просим чужой STUN-сервер ответить
// с адреса, которому мы не писали: дойдёт такой ответ — дойдут и люди.
func (n *Node) check() Check {
	n.checking.Lock()
	defer n.checking.Unlock()
	conf := n.store.get()
	result := Check{At: time.Now(), Main: unknown, Relay: unknown}
	if local, ok := localIP(); ok {
		result.Local = local.String()
	}
	if external := n.external.Load(); external != nil {
		result.External = external.String()
	}
	door, picked := n.door(), n.pick()
	if door != nil && !n.steady.Load() {
		// При запуске ответить успели не все: спросим ещё раз.
		n.findExternal(&conf)
	}
	last := n.last.Load()
	if door != nil && picked == nil && last != nil {
		return *last
	}
	switch {
	case door == nil:
		result.Verdict = "off"
	case result.External == "" || result.Local == "":
		result.Verdict = "offline"
	default:
		n.judge(&conf, door, picked, &result)
	}
	n.last.Store(&result)
	return result
}

func (n *Node) judge(conf *Config, door *front, picked []string, result *Check) {
	var group sync.WaitGroup
	group.Go(func() { result.Main = n.knock(door, picked[:len(picked)/2]) })
	group.Go(func() {
		low, high := span(conf)
		for _, shift := range rand.Perm(high - low + 1) {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: low + shift})
			if err != nil {
				continue
			}
			defer conn.Close()
			extra := newFront(conn)
			go extra.listen()
			result.Relay = n.knock(extra, picked[len(picked)/2:])
			return
		}
	})
	group.Wait()

	external, _ := netip.ParseAddr(result.External)
	local, _ := netip.ParseAddr(result.Local)
	switch {
	case !n.named(conf, external):
		result.Verdict = "name"
	case result.Main == open && result.Relay == open:
		result.Verdict = "ok"
	case result.Main == unknown && result.Relay == unknown:
		result.Verdict = "unknown"
	case result.Main == unknown || result.Relay == unknown:
		// Один порт проверить удалось, и он открыт — либо закрыт, и тогда причина та же.
		if result.Main == open || result.Relay == open {
			result.Verdict = "unknown"
			break
		}
		fallthrough
	default:
		result.Verdict = n.blame(conf, local, external)
	}
}

// blame — кто не пускает людей к закрытому порту.
func (n *Node) blame(conf *Config, local, external netip.Addr) string {
	switch {
	case external == local:
		return "host"
	case n.steady.Load() && !conf.Silent:
		// Порты закрыты, но сервер сам пойдёт навстречу каждому.
		return "p2p"
	case n.strict.Load() && !conf.Silent:
		// Мобильная сеть. По IPv6 дорога есть всегда, а по IPv4 — если у человека сеть попроще.
		if _, ok := n.sixAt(); ok {
			return "p2p"
		}
		return "strict"
	case n.behindProvider(external):
		return "provider"
	case conf.Router && n.routerFailed():
		return "router_refused"
	case strings.HasPrefix(local.String(), "192.168."):
		return "router"
	}
	return "cloud"
}

// named — ведёт ли имя из настроек сюда.
func (n *Node) named(conf *Config, external netip.Addr) bool {
	host := linkHost(conf)
	if host == "" {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip == external
	}
	found, ok := resolve(net.JoinHostPort(host, "3478"))
	return ok && found.Addr() == external
}

// pick выбирает судей. Кому мы недавно писали сами, тому роутер на время открылся, и он ошибётся.
func (n *Node) pick() []string {
	var fresh []string
	for _, i := range rand.Perm(len(judges)) {
		if time.Since(n.burnt[judges[i]]) >= 5*time.Minute {
			fresh = append(fresh, judges[i])
		}
	}
	if len(fresh) < 4 {
		return nil
	}
	return fresh[:min(len(fresh), 6)]
}

var burning sync.Mutex

func (n *Node) knock(door *front, places []string) gate {
	verdict := unknown
	for _, place := range places {
		at, ok := resolve(place)
		if !ok {
			continue
		}
		first, ok := door.ask(at, 0, 700*time.Millisecond)
		if !ok {
			continue
		}
		other, ok := first.other()
		if !ok || !public(other.Addr()) || other.Addr() == at.Addr() {
			continue
		}
		stranger := func() bool {
			got, ok := door.ask(at, changeBoth, 900*time.Millisecond)
			return ok && got.from.Addr() != at.Addr()
		}
		if stranger() {
			return open
		}
		// Не дошло. Теперь пишем на второй адрес сами: если и после этого тишина, подвёл судья.
		burning.Lock()
		n.burnt[place] = time.Now()
		burning.Unlock()
		door.ask(other, 0, 500*time.Millisecond)
		if stranger() {
			if verdict == closed {
				return closed
			}
			verdict = closed
		}
	}
	return verdict
}
