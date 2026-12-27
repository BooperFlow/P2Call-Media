package main

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/pion/stun/v4"
)

// front — открытый порт сервера. Своими же вопросами о внешнем адресе он делится с проверкой, а
// остальное отдаёт библиотеке TURN.
type front struct {
	air   *Air
	roads *Roads
	*net.UDPConn
	mu   sync.Mutex
	asks map[[stun.TransactionIDSize]byte]chan answer
}

type answer struct {
	from netip.AddrPort
	text *stun.Message
}

func newFront(conn *net.UDPConn) *front {
	return &front{UDPConn: conn, asks: map[[stun.TransactionIDSize]byte]chan answer{}}
}

func (f *front) ReadFrom(data []byte) (int, net.Addr, error) {
	for {
		size, from, err := f.UDPConn.ReadFromUDPAddrPort(data)
		if err != nil {
			return size, nil, err
		}
		if size > 0 && data[0] == airMark {
			if f.air != nil && !f.roads.take(f.air, f.UDPConn, data[:size], from) {
				f.air.take(data[:size], from)
			}
			continue
		}
		if f.ours(data[:size], from) {
			continue
		}
		return size, net.UDPAddrFromAddrPort(netip.AddrPortFrom(from.Addr().Unmap(), from.Port())), nil
	}
}

const bindingAnswer = 0x0101

func (f *front) ours(data []byte, from netip.AddrPort) bool {
	if len(data) < 20 || binary.BigEndian.Uint16(data) != bindingAnswer {
		return false
	}
	text := &stun.Message{Raw: append([]byte(nil), data...)}
	if text.Decode() != nil {
		return false
	}
	f.mu.Lock()
	wait := f.asks[text.TransactionID]
	f.mu.Unlock()
	if wait == nil {
		return false
	}
	select {
	case wait <- answer{netip.AddrPortFrom(from.Addr().Unmap(), from.Port()), text}:
	default:
	}
	return true
}

// listen сам читает порт, когда библиотека TURN его не слушает.
func (f *front) listen() {
	data := make([]byte, 1500)
	for {
		if _, _, err := f.ReadFrom(data); err != nil {
			return
		}
	}
}

const (
	changeRequest = stun.AttrType(0x0003)
	otherAddress  = stun.AttrType(0x802c)
	oldOther      = stun.AttrType(0x0005)
	// Ответить с другого адреса и другого порта.
	changeBoth = 6
)

// ask задаёт вопрос STUN-серверу. С change ответ должен прийти с другого его адреса.
func (f *front) ask(to netip.AddrPort, change byte, wait time.Duration) (answer, bool) {
	text, err := stun.Build(stun.TransactionID, stun.BindingRequest)
	if err != nil {
		return answer{}, false
	}
	if change != 0 {
		text.Add(changeRequest, []byte{0, 0, 0, change})
	}
	got := make(chan answer, 1)
	f.mu.Lock()
	f.asks[text.TransactionID] = got
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.asks, text.TransactionID)
		f.mu.Unlock()
	}()
	for range 2 {
		if _, err := f.WriteToUDPAddrPort(text.Raw, to); err != nil {
			return answer{}, false
		}
		select {
		case one := <-got:
			return one, true
		case <-time.After(wait):
		}
	}
	return answer{}, false
}

func (a answer) mapped() (netip.AddrPort, bool) {
	var found stun.XORMappedAddress
	if found.GetFrom(a.text) != nil {
		var plain stun.MappedAddress
		if plain.GetFrom(a.text) != nil {
			return netip.AddrPort{}, false
		}
		found.IP, found.Port = plain.IP, plain.Port
	}
	ip, ok := netip.AddrFromSlice(found.IP)
	return netip.AddrPortFrom(ip.Unmap(), uint16(found.Port)), ok && ip.Unmap().Is4()
}

func (a answer) other() (netip.AddrPort, bool) {
	for _, kind := range []stun.AttrType{otherAddress, oldOther} {
		var found stun.MappedAddress
		if found.GetFromAs(a.text, kind) == nil {
			ip, ok := netip.AddrFromSlice(found.IP)
			if ok && ip.Unmap().Is4() {
				return netip.AddrPortFrom(ip.Unmap(), uint16(found.Port)), true
			}
		}
	}
	return netip.AddrPort{}, false
}

var (
	// Просто говорят, каким нас видят.
	mirrors = []string{"stun.cloudflare.com:3478", "stun.l.google.com:19302", "stun.nextcloud.com:3478"}
	// Умеют ответить с другого своего адреса: так видно, пустят ли к нам незнакомого.
	judges = []string{
		"stun.voipgate.com:3478", "stun.nextcloud.com:3478", "stun.bethesda.net:3478",
		"stun.siptrunk.com:3478", "stun.sonetel.com:3478", "stunserver2025.stunprotocol.org:3478",
		"stun.schlund.de:3478", "stun.gmx.net:3478", "stun.12connect.com:3478",
		"stun.voipbuster.com:3478", "stun.internetcalls.com:3478", "stun.1und1.de:3478",
	}
)

func resolve(place string) (netip.AddrPort, bool) {
	host, port, err := net.SplitHostPort(place)
	if err != nil {
		return netip.AddrPort{}, false
	}
	wait, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	found, err := net.DefaultResolver.LookupNetIP(wait, "ip4", host)
	number, err2 := net.DefaultResolver.LookupPort(wait, "udp", port)
	if err != nil || err2 != nil || len(found) == 0 {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(found[0].Unmap(), uint16(number)), true
}

func (n *Node) door() *front {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.front
}

// findExternal узнаёт адрес, под которым нас видят из интернета.
func (n *Node) findExternal(conf *Config) (netip.Addr, bool) {
	if ip, err := netip.ParseAddr(conf.Address); err == nil && ip.Unmap().Is4() {
		return ip.Unmap(), true
	}
	if door := n.door(); door != nil && !n.private {
		var first netip.AddrPort
		for _, place := range mirrors {
			at, ok := resolve(place)
			if !ok {
				continue
			}
			if got, ok := door.ask(at, 0, time.Second); ok {
				if seen, ok := got.mapped(); ok {
					if first.IsValid() {
						n.steady.Store(seen == first)
						n.strict.Store(seen != first)
						break
					}
					first = seen
					n.outside.Store(&first)
				}
			}
		}
		if first.IsValid() {
			return first.Addr(), true
		}
	}
	// Интернета нет, но в своей сети сервер полезен и так. Известный адрес при этом не забываем.
	if n.external.Load() == nil || n.private {
		return localIP()
	}
	return netip.Addr{}, false
}

// keepAlive напоминает о себе роутеру: у многих порт остаётся доступен, пока через него что-то идёт.
func (n *Node) keepAlive() {
	last := n.last.Load()
	if door := n.door(); door != nil && !n.private && (last == nil || last.External != last.Local) {
		if at, ok := resolve(mirrors[0]); ok {
			text, _ := stun.Build(stun.TransactionID, stun.BindingRequest)
			_, _ = door.WriteToUDPAddrPort(text.Raw, at)
		}
	}
}

// localIP — адрес в своей сети. Ничего не отправляет: система лишь выбирает дорогу.
func localIP() (netip.Addr, bool) {
	conn, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return netip.Addr{}, false
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), true
}
