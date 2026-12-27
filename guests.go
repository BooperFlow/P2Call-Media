package main

import (
	"cmp"
	"net/netip"
	"slices"
	"time"
)

// Кто сейчас подключён. Владельцу сервера видно, по какой ссылке пришли, чем заняты и давно ли, но не
// IP-адреса: друзья доверили ему связь, а не то, где они живут. Имён зрителей сервер не знает и сам.

// CallView — устройство, которое разговаривает через сервер.
type CallView struct {
	Link  string    `json:"link"`
	Home  bool      `json:"home"`
	Since time.Time `json:"since"`
	Mbit  float64   `json:"mbit"`
}

// CastView — идущий стрим.
type CastView struct {
	Link    string     `json:"link"`
	Home    bool       `json:"home"`
	Since   time.Time  `json:"since"`
	Mbit    float64    `json:"mbit"`
	Viewers int        `json:"viewers"`
	People  []SeatView `json:"people"`
}

// SeatView — зритель стрима.
type SeatView struct {
	Home  bool      `json:"home"`
	Since time.Time `json:"since"`
}

func atHome(at netip.AddrPort) bool {
	ip := at.Addr().Unmap()
	return ip.IsLoopback() || neighbour(ip)
}

func rounded(bits float64) float64 { return float64(int(bits/1e5+0.5)) / 10 }

// calls собирает порты по устройствам: одно соединение может занять их несколько.
func (n *Node) calls() []CallView {
	type device struct {
		link string
		at   netip.AddrPort
	}
	found := map[device]*CallView{}
	now := time.Now()
	for _, one := range n.all() {
		at := one.at.Load()
		if at == nil {
			continue
		}
		key := device{one.link, *at}
		call := found[key]
		if call == nil {
			call = &CallView{Link: one.link, Home: atHome(n.real(*at)), Since: one.since}
			found[key] = call
		}
		if one.since.Before(call.Since) {
			call.Since = one.since
		}
		call.Mbit += one.pace.rate(one.total.Load(), now)
	}
	list := make([]CallView, 0, len(found))
	for _, call := range found {
		call.Mbit = rounded(call.Mbit)
		list = append(list, *call)
	}
	slices.SortFunc(list, func(a, b CallView) int { return a.Since.Compare(b.Since) })
	return list
}

func (a *Air) view() []CastView {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := []CastView{}
	for _, one := range a.casts {
		cast := CastView{one.link, atHome(a.node.real(one.at)), one.since, rounded(one.rate), len(one.viewers), []SeatView{}}
		for _, who := range one.viewers {
			cast.People = append(cast.People, SeatView{atHome(a.node.real(who.at)), who.since})
		}
		slices.SortFunc(cast.People, func(a, b SeatView) int { return a.Since.Compare(b.Since) })
		list = append(list, cast)
	}
	slices.SortFunc(list, func(a, b CastView) int { return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.Link, b.Link)) })
	return list
}
