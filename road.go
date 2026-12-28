package main

import (
	"crypto/hmac"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Дорога — одно пробитое соединение, по которому к серверу идёт всё: звонки, сообщения, файлы и
// стримы. Пробиваться через роутер и мобильную сеть приходится один раз, а не для каждого разговора.
//
// Внутри дороги у человека много каналов. Каждый для остального сервера выглядит как отдельный адрес
// из 240.0.0.0/4: таких в интернете не бывает, и спутать их не с чем. Описание — в PROTOCOL.md.

const (
	airRoad   = 18
	airRoaded = 19
	airPass   = 20

	roadHead  = 12 // отметка, вид, номер дороги, канал
	roadQuiet = 45 * time.Second
	roadMost  = 256 // дорог на одну ссылку: в группе до ста человек, и у каждого их две
)

type passage struct {
	session token
	link    string
	ip      netip.Addr
	conn    *net.UDPConn
	at      netip.AddrPort
	since   time.Time
	seen    time.Time
	base    bool // по этой ссылке ходят в базу
	guest   bool // пришли по пропуску
}

// bee — один порт из роя: когда открыт и кому навстречу.
type bee struct {
	opened time.Time
	to     netip.AddrPort
}

type parcel struct {
	data []byte
	from netip.AddrPort
}

// Roads — все дороги. Для библиотеки TURN это ещё один порт, на который приходят люди.
type Roads struct {
	node *Node
	main *net.UDPConn

	mu    sync.Mutex
	all   map[token]*passage
	ips   map[netip.Addr]*passage
	last  uint32
	extra map[*net.UDPConn]bee
	six   *net.UDPConn

	inbox chan parcel
	done  chan struct{}
	once  sync.Once
}

func newRoads(node *Node, main *net.UDPConn) *Roads {
	return &Roads{
		node: node, main: main, all: map[token]*passage{}, ips: map[netip.Addr]*passage{},
		extra: map[*net.UDPConn]bee{}, inbox: make(chan parcel, 1024), done: make(chan struct{}),
	}
}

var virtual = netip.MustParsePrefix("240.0.0.0/4")

// take разбирает то, что касается дорог. false — это не к нам.
func (r *Roads) take(air *Air, conn *net.UDPConn, data []byte, at netip.AddrPort) bool {
	at = netip.AddrPortFrom(at.Addr().Unmap(), at.Port())
	if len(data) < 10 || data[0] != airMark {
		return false
	}
	now := time.Now()
	switch data[1] {
	case airHello:
		if conn == r.main {
			return false // ответит эфир: правила те же
		}
		if len(data) >= 64 {
			_, _ = conn.WriteToUDPAddrPort(note(airWelcome, data[2:10], air.cookie(at, now), []byte{airVersion}), at)
		}
		return true
	case airRoad:
		if answer := r.open(air, conn, data, at, now); answer != nil {
			_, _ = conn.WriteToUDPAddrPort(answer, at)
		}
		return true
	case airPass:
		if len(data) <= roadHead {
			return true
		}
		session := token(data[2:10])
		r.mu.Lock()
		one := r.all[session]
		known := one != nil && one.conn == conn && one.at == at
		if known {
			one.seen = now
		}
		r.mu.Unlock()
		if !known {
			// Сервер перезапускали или роутер выдал другой порт: пусть представится заново.
			_, _ = conn.WriteToUDPAddrPort(note(airEnd, session[:]), at)
			return true
		}
		from := netip.AddrPortFrom(one.ip, binary.BigEndian.Uint16(data[10:]))
		switch inside := data[roadHead:]; inside[0] {
		case airMark:
			air.take(inside, from)
		case baseMark:
			if door := r.node.base.Load(); door != nil && one.base {
				door.take(inside[1:], from)
			}
		case postMark:
			if door := r.node.post.Load(); door != nil && !one.guest {
				door.take(inside[1:], from)
			}
		default:
			select {
			case r.inbox <- parcel{append([]byte(nil), inside...), from}:
			default: // очередь полна: UDP имеет право терять
			}
		}
		return true
	case airKeep, airEnd:
		session := token(data[2:10])
		r.mu.Lock()
		defer r.mu.Unlock()
		one := r.all[session]
		if one == nil {
			if conn == r.main {
				return false
			}
			_, _ = conn.WriteToUDPAddrPort(note(airEnd, session[:]), at)
			return true
		}
		if one.conn != conn || one.at != at {
			_, _ = conn.WriteToUDPAddrPort(note(airEnd, session[:]), at)
		} else if data[1] == airEnd {
			r.forget(one)
		} else {
			one.seen = now
			_, _ = conn.WriteToUDPAddrPort(note(airKeep, session[:]), at)
		}
		return true
	}
	return conn != r.main
}

// open пускает того, у кого есть ссылка. С прежним номером дорога остаётся той же, хоть бы человек и
// перешёл из Wi-Fi в мобильную сеть: разговоры на ней не рвутся.
func (r *Roads) open(air *Air, conn *net.UDPConn, data []byte, at netip.AddrPort, now time.Time) []byte {
	const fixed = 2 + 16 + 8 + 8 + 1
	if len(data) < fixed || len(data) != fixed+int(data[fixed-1])+32 {
		return nil
	}
	cookie, nonce, old := data[2:18], data[18:26], token(data[26:34])
	user, mac := string(data[fixed:len(data)-32]), data[len(data)-32:]
	no := func(why byte) []byte { return note(airRefused, nonce, []byte{why}) }
	if !air.fresh(cookie, at, now) {
		return no(refusedCookie)
	}
	link, ok := r.node.store.login(user)
	if !ok || !hmac.Equal(mac, seal([]byte(link.Password), data[:len(data)-32])) {
		r.node.refuse()
		return no(refusedLogin)
	}
	if r.node.store.spent(now) {
		return no(refusedLimit)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	one := r.all[old]
	if one != nil && one.link != link.ID {
		one = nil
	}
	mine := 0
	for _, other := range r.all {
		if other.link != link.ID {
			continue
		}
		mine++
		// Наш ответ потерялся, и человек просит снова.
		if one == nil && other.conn == conn && other.at == at {
			one = other
		}
	}
	if one == nil {
		if most := roadsFor(&link); mine >= most {
			return no(refusedFull)
		}
		r.last = r.last%0x0FFFFFFE + 1
		ip := [4]byte{}
		binary.BigEndian.PutUint32(ip[:], 0xF0000000|r.last)
		one = &passage{session: newToken(), link: link.ID, ip: netip.AddrFrom4(ip), since: now, base: link.Base && !link.Guest, guest: link.Guest}
		if r.ips[one.ip] != nil {
			return no(refusedFull)
		}
		r.all[one.session], r.ips[one.ip] = one, one
	}
	one.conn, one.at, one.seen = conn, at, now
	// Встретились: остальной рой больше не нужен, а место в нём ждёт следующего.
	if met, ok := r.extra[conn]; ok {
		busy := map[*net.UDPConn]bool{}
		for _, road := range r.all {
			busy[road.conn] = true
		}
		for other, bee := range r.extra {
			if !busy[other] && bee.to == met.to {
				delete(r.extra, other)
				other.Close()
			}
		}
	}
	external, local := r.node.addresses()
	said := note(airRoaded, nonce, one.session[:], fourAndTwo(external.Addr(), int(external.Port())), fourAndTwo(local.Addr(), int(local.Port())))
	return append(said, seal([]byte(link.Password), said)...)
}

// roadsFor: код базы один на всех, и у каждого по нему две дороги — к базе и к медиасерверу.
func roadsFor(link *Link) int {
	if link.Base {
		return 2 * baseGuests
	}
	return roadMost
}

// write отправляет по дороге, если адрес — её канал.
func (r *Roads) write(data []byte, to netip.AddrPort) bool {
	if !virtual.Contains(to.Addr()) {
		return false
	}
	r.mu.Lock()
	one := r.ips[to.Addr()]
	if one == nil {
		r.mu.Unlock()
		return true
	}
	conn, at, session := one.conn, one.at, one.session
	r.mu.Unlock()
	packet := make([]byte, 0, roadHead+len(data))
	packet = append(packet, airMark, airPass)
	packet = append(packet, session[:]...)
	packet = binary.BigEndian.AppendUint16(packet, to.Port())
	_, _ = conn.WriteToUDPAddrPort(append(packet, data...), at)
	return true
}

// real — откуда на самом деле пришёл тот, кто для сервера сидит на канале дороги.
func (r *Roads) real(at netip.AddrPort) netip.AddrPort {
	r.mu.Lock()
	defer r.mu.Unlock()
	if one := r.ips[at.Addr().Unmap()]; one != nil {
		return one.at
	}
	return at
}

// linkAt — чья это дорога.
func (r *Roads) linkAt(ip netip.Addr) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if one := r.ips[ip]; one != nil && !one.guest {
		return one.link
	}
	return ""
}

func (r *Roads) forget(one *passage) {
	delete(r.all, one.session)
	delete(r.ips, one.ip)
}

func (r *Roads) drop(link string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, one := range r.all {
		if link == "" || one.link == link {
			_, _ = one.conn.WriteToUDPAddrPort(note(airEnd, one.session[:]), one.at)
			r.forget(one)
		}
	}
}

// sweep забывает молчащих и закрывает порты, которыми никто не воспользовался.
func (r *Roads) sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	used := map[*net.UDPConn]bool{}
	for _, one := range r.all {
		if now.Sub(one.seen) > roadQuiet {
			r.forget(one)
			continue
		}
		used[one.conn] = true
	}
	for conn, one := range r.extra {
		if !used[conn] && now.Sub(one.opened) > swarmLives {
			delete(r.extra, conn)
			conn.Close()
		}
	}
}

func (r *Roads) work(done <-chan struct{}) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case now := <-tick.C:
			r.sweep(now)
		}
	}
}

// listen читает порт, который открыт только для дорог.
func (r *Roads) listen(air *Air, conn *net.UDPConn) {
	data := make([]byte, 1600)
	for {
		size, from, err := conn.ReadFromUDPAddrPort(data)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		r.take(air, conn, data[:size], from)
	}
}

// Дальше — порт, каким его видит библиотека TURN.

func (r *Roads) ReadFrom(data []byte) (int, net.Addr, error) {
	select {
	case one := <-r.inbox:
		return copy(data, one.data), net.UDPAddrFromAddrPort(one.from), nil
	case <-r.done:
		return 0, nil, net.ErrClosed
	}
}

func (r *Roads) WriteTo(data []byte, to net.Addr) (int, error) {
	if at, ok := to.(*net.UDPAddr); ok {
		place := at.AddrPort()
		r.write(data, netip.AddrPortFrom(place.Addr().Unmap(), place.Port()))
	}
	return len(data), nil
}

func (r *Roads) Close() error {
	r.once.Do(func() {
		close(r.done)
		r.mu.Lock()
		defer r.mu.Unlock()
		for conn := range r.extra {
			conn.Close()
		}
		clear(r.extra)
		if r.six != nil {
			r.six.Close()
			r.six = nil
		}
	})
	return nil
}

func (r *Roads) LocalAddr() net.Addr              { return r.main.LocalAddr() }
func (r *Roads) SetDeadline(time.Time) error      { return nil }
func (r *Roads) SetReadDeadline(time.Time) error  { return nil }
func (r *Roads) SetWriteDeadline(time.Time) error { return nil }

// ------------------------------------------------------------------ строгие сети

// Мобильные сети часто выдают новый порт для каждого адреса, которому мы пишем, и назвать его заранее
// нельзя. Тогда одна сторона открывает две сотни портов, а другая перебирает пару тысяч: чтобы они
// встретились, этого почти всегда хватает.
const (
	sprayPorts  = 3072
	sprayNear   = 512 // сначала — по соседству с тем портом, который уже видели
	sprayPause  = time.Millisecond
	swarmSize   = 192
	swarmTimes  = 5
	swarmLives  = 20 * time.Second
	swarms      = 4 // скольким людям сразу
	sprayAtOnce = 2
)

var spraying = make(chan struct{}, sprayAtOnce)

// sprayed — какие порты перебирать и в каком порядке.
func sprayed(near []uint16) []uint16 {
	seen, list := map[uint16]bool{}, make([]uint16, 0, sprayPorts)
	add := func(port int) {
		if port >= 1024 && port <= 65535 && !seen[uint16(port)] && len(list) < sprayPorts {
			seen[uint16(port)] = true
			list = append(list, uint16(port))
		}
	}
	for step := range sprayNear {
		for _, port := range near {
			add(int(port) + step)
			add(int(port) - step)
		}
	}
	for len(list) < sprayPorts {
		add(1024 + rand.IntN(65536-1024))
	}
	return list
}

// spray ищет человека, чья сеть меняет порт.
func (n *Node) spray(places []netip.AddrPort) {
	door := n.door()
	if door == nil || len(places) == 0 || !n.reachable(places[0]) {
		return
	}
	select {
	case spraying <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-spraying }()
		ip := places[0].Addr()
		near := []uint16{}
		for _, place := range places {
			if place.Addr() == ip && len(near) < 2 {
				near = append(near, place.Port())
			}
		}
		for i, port := range sprayed(near) {
			_, _ = door.WriteToUDPAddrPort([]byte{airMark, airPunch}, netip.AddrPortFrom(ip, port))
			if i%4 == 3 {
				time.Sleep(4 * sprayPause)
			}
		}
	}()
}

// swarm идёт навстречу, когда порт меняет наша собственная сеть.
func (n *Node) swarm(places []netip.AddrPort) {
	door := n.door()
	if door == nil || len(places) == 0 || !n.reachable(places[0]) {
		return
	}
	r := door.roads
	r.mu.Lock()
	for _, one := range r.extra {
		// Прошлый рой ещё ждёт: человек лишь повторил просьбу.
		if one.to == places[0] && time.Since(one.opened) < swarmLives {
			r.mu.Unlock()
			return
		}
	}
	if len(r.extra) > (swarms-1)*swarmSize {
		r.mu.Unlock()
		return
	}
	var fresh []*net.UDPConn
	for range swarmSize {
		conn, err := net.ListenUDP("udp4", nil)
		if err != nil {
			break
		}
		r.extra[conn] = bee{time.Now(), places[0]}
		fresh = append(fresh, conn)
	}
	r.mu.Unlock()
	for _, conn := range fresh {
		go r.listen(door.air, conn)
	}
	go func() {
		for range swarmTimes {
			for i, conn := range fresh {
				_, _ = conn.WriteToUDPAddrPort([]byte{airMark, airPunch}, places[0])
				if i%8 == 7 {
					time.Sleep(4 * time.Millisecond)
				}
			}
			time.Sleep(time.Second)
		}
	}()
}

// ------------------------------------------------------------------ IPv6

// Там роутеры портов не подменяют, а только ждут, чтобы первым написали изнутри. Поэтому по IPv6
// соединяются и две мобильные сети, у которых по IPv4 не вышло бы ничего.

func outerSix() (netip.Addr, bool) {
	conn, err := net.Dial("udp6", "[2606:4700:4700::1111]:53")
	if err != nil {
		return netip.Addr{}, false
	}
	defer conn.Close()
	ip := conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr()
	return ip, publicSix(ip)
}

func publicSix(ip netip.Addr) bool {
	return ip.Is6() && !ip.Is4In6() && globalSix.Contains(ip) && !teredo.Contains(ip) && !documents.Contains(ip)
}

var (
	globalSix = netip.MustParsePrefix("2000::/3")
	teredo    = netip.MustParsePrefix("2001::/32")
	documents = netip.MustParsePrefix("2001:db8::/32")
)

// meetSix открывает порт на нынешнем адресе IPv6. Адреса там временные и время от времени меняются.
func (n *Node) meetSix() {
	door := n.door()
	if door == nil {
		return
	}
	ip, ok := outerSix()
	r := door.roads
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.six != nil {
		if ok && r.six.LocalAddr().(*net.UDPAddr).AddrPort().Addr().WithZone("") == ip {
			return
		}
		r.six.Close()
		r.six = nil
	}
	select {
	case <-r.done:
		return
	default:
	}
	if !ok {
		return
	}
	// Отвечать надо с того же адреса, на который писали, поэтому слушаем именно его.
	conn, err := net.ListenUDP("udp6", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(n.port))))
	if err != nil {
		if conn, err = net.ListenUDP("udp6", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0))); err != nil {
			return
		}
	}
	_ = conn.SetReadBuffer(4 << 20)
	_ = conn.SetWriteBuffer(4 << 20)
	r.six = conn
	go r.listen(door.air, conn)
}

// sixAt — адрес IPv6, по которому нас можно найти.
func (n *Node) sixAt() (netip.AddrPort, bool) {
	door := n.door()
	if door == nil {
		return netip.AddrPort{}, false
	}
	door.roads.mu.Lock()
	defer door.roads.mu.Unlock()
	if door.roads.six == nil {
		return netip.AddrPort{}, false
	}
	at := door.roads.six.LocalAddr().(*net.UDPAddr).AddrPort()
	return netip.AddrPortFrom(at.Addr().WithZone(""), at.Port()), true
}

func (n *Node) punchSix(place netip.AddrPort) {
	door := n.door()
	if door == nil || !publicSix(place.Addr()) || place.Port() < 1024 {
		return
	}
	door.roads.mu.Lock()
	conn := door.roads.six
	door.roads.mu.Unlock()
	if conn == nil {
		return
	}
	go func() {
		for range punchTimes {
			_, _ = conn.WriteToUDPAddrPort([]byte{airMark, airPunch}, place)
			time.Sleep(punchPause)
		}
	}()
}
