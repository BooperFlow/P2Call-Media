package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"net/netip"
	"sync"
	"time"
)

// Эфир — раздача стримов. Стример присылает серверу одну копию, а сервер раздаёт её всем зрителям,
// так что число зрителей на канал стримера не влияет. Кадры зашифрованы ключом, которого у сервера
// нет: он видит лишь номера пакетов. Потерянное зрители просят у сервера, а не у стримера.
//
// Всё идёт через тот же порт, что и TURN: у пакетов эфира свой первый байт. Описание — в PROTOCOL.md.

const (
	airMark    = 0xC5
	airVersion = 1

	airHello   = 1
	airWelcome = 2
	airOpen    = 3
	airOpened  = 4
	airJoin    = 5
	airJoined  = 6
	airRefused = 7
	airData    = 8
	airCast    = 9
	airKeep    = 10
	airWant    = 11
	airMiss    = 12
	airReport  = 13
	airKeyAsk  = 14
	airEnd     = 15

	refusedCookie = 1
	refusedLogin  = 2
	refusedGone   = 3
	refusedFull   = 4
	refusedLimit  = 5
)

const (
	airTail     = 4096 // столько последних пакетов помним: несколько секунд стрима
	airPacket   = 1300
	airHead     = 17 // номер, кадр, часть, частей, метки, время
	airViewers  = 200
	airCasts    = 4
	airQuiet    = 8 * time.Second
	airTick     = 20 * time.Millisecond
	airReports  = 250 * time.Millisecond
	airGiveUp   = time.Second
	airResend   = 600 // повторов в секунду одному зрителю
	airBurst    = 400
	airWantMost = 64
)

type token [8]byte

type viewer struct {
	session token
	at      netip.AddrPort
	seen    time.Time
	// Сколько ещё можно повторить ему сейчас: иначе один зритель забрал бы весь канал.
	credit float64
}

type gap struct{ since, asked time.Time }

type kept struct {
	number uint32
	size   int
	data   [airPacket]byte
}

// cast — один стрим.
type cast struct {
	link    string
	group   [16]byte
	key     []byte
	session token
	at      netip.AddrPort
	seen    time.Time
	viewers map[token]*viewer

	tail    []kept
	started bool
	high    uint32
	gaps    map[uint32]*gap

	received, lost uint32
	bytes          uint64
	slowest        float64
	base           int64
	baseAt         time.Time
	keyAsked       bool
	told           time.Time
	called         time.Time
	rate           float64
	rated          uint64
}

type Air struct {
	node *Node
	send func([]byte, netip.AddrPort)

	mu     sync.Mutex
	secret [32]byte
	casts  map[[16]byte]*cast
	// И стример, и зрители узнаются по случайному номеру и адресу.
	people map[token]*cast
	out    []byte
}

func newAir(node *Node, send func([]byte, netip.AddrPort)) *Air {
	air := &Air{node: node, send: send, casts: map[[16]byte]*cast{}, people: map[token]*cast{}}
	_, _ = rand.Read(air.secret[:])
	return air
}

func seal(key []byte, parts ...[]byte) []byte {
	mac := hmac.New(sha256.New, key)
	for _, part := range parts {
		mac.Write(part)
	}
	return mac.Sum(nil)
}

// viewerKey стример считает сам и передаёт зрителям: пароль от сервера им знать незачем.
func viewerKey(password string, group []byte) []byte {
	return seal([]byte(password), []byte("p2call viewer"), group)
}

// cookie доказывает, что человек и правда на том адресе, с которого пишет. До этого сервер ничего о
// нём не запоминает и не отвечает длиннее, чем спросили.
func (a *Air) cookie(at netip.AddrPort, now time.Time) []byte {
	place, _ := at.MarshalBinary()
	return seal(a.secret[:], place, binary.BigEndian.AppendUint64(nil, uint64(now.Unix()/60)))[:16]
}

func (a *Air) fresh(cookie []byte, at netip.AddrPort, now time.Time) bool {
	return hmac.Equal(cookie, a.cookie(at, now)) || hmac.Equal(cookie, a.cookie(at, now.Add(-time.Minute)))
}

func note(kind byte, parts ...[]byte) []byte {
	return append([]byte{airMark, kind}, bytes.Join(parts, nil)...)
}

// take разбирает один пакет. Вызывается из единственного места, что читает порт.
func (a *Air) take(data []byte, at netip.AddrPort) {
	if len(data) < 2 {
		return
	}
	at = netip.AddrPortFrom(at.Addr().Unmap(), at.Port())
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	body := data[2:]
	switch data[1] {
	case airHello:
		if len(data) >= 64 {
			a.send(note(airWelcome, body[:8], a.cookie(at, now), []byte{airVersion}), at)
		}
	case airOpen:
		a.open(data, at, now)
	case airJoin:
		a.join(data, at, now)
	case airData:
		if len(body) > 8+airHead && len(body)-8 <= airPacket {
			a.spread(token(body[:8]), body[8:], at, now)
		}
	case airKeep, airWant, airKeyAsk, airEnd, airCall:
		if len(body) >= 8 {
			a.listen(data[1], token(body[:8]), body[8:], at, now)
		}
	}
}

func (a *Air) refuse(nonce []byte, why byte, at netip.AddrPort) {
	a.send(note(airRefused, nonce, []byte{why}), at)
}

func fourAndTwo(ip netip.Addr, port int) []byte {
	four := [4]byte{}
	if ip.Is4() {
		four = ip.As4()
	}
	return binary.BigEndian.AppendUint16(four[:], uint16(port))
}

func newToken() (t token) {
	_, _ = rand.Read(t[:])
	return
}

// open: стример начинает эфир. С пустым номером эфира это лишь вопрос, где сейчас сервер.
func (a *Air) open(data []byte, at netip.AddrPort, now time.Time) {
	const fixed = 2 + 16 + 8 + 16 + 1
	if len(data) < fixed || len(data) != fixed+int(data[fixed-1])+32 {
		return
	}
	cookie, nonce, group := data[2:18], data[18:26], [16]byte(data[26:42])
	user, mac := string(data[fixed:len(data)-32]), data[len(data)-32:]
	if !a.fresh(cookie, at, now) {
		a.refuse(nonce, refusedCookie, at)
		return
	}
	link, ok := a.node.store.login(user)
	if !ok || !hmac.Equal(mac, seal([]byte(link.Password), data[:len(data)-32])) {
		a.node.refuse()
		a.refuse(nonce, refusedLogin, at)
		return
	}
	session := token{}
	if group != ([16]byte{}) {
		if a.node.store.spent(now) {
			a.node.log.add("log_limit", "")
			a.refuse(nonce, refusedLimit, at)
			return
		}
		one := a.casts[group]
		if one != nil && one.link != link.ID {
			a.refuse(nonce, refusedLogin, at)
			return
		}
		if one == nil {
			mine := 0
			for _, other := range a.casts {
				if other.link == link.ID {
					mine++
				}
			}
			if mine >= airCasts {
				a.refuse(nonce, refusedFull, at)
				return
			}
			one = &cast{link: link.ID, group: group, viewers: map[token]*viewer{}, gaps: map[uint32]*gap{}, tail: make([]kept, airTail)}
			a.casts[group] = one
			a.node.log.add("log_cast", link.Name)
		}
		// Повтор той же просьбы или возвращение после обрыва: зрители остаются.
		if one.at != at || one.session == (token{}) {
			delete(a.people, one.session)
			one.session = newToken()
			a.people[one.session] = one
		}
		one.key, one.at, one.seen = viewerKey(link.Password, group[:]), at, now
		session = one.session
	}
	external := netip.AddrPort{}
	if known := a.node.external.Load(); known != nil {
		external = netip.AddrPortFrom(*known, uint16(a.node.port))
		if outside := a.node.outside.Load(); outside != nil && outside.Addr() == *known && !a.node.store.get().Router {
			external = *outside
		}
	}
	local, _ := localIP()
	said := note(airOpened, nonce, session[:], fourAndTwo(external.Addr(), int(external.Port())), fourAndTwo(local, a.node.port))
	a.send(append(said, seal([]byte(link.Password), said)...), at)
}

func (a *Air) join(data []byte, at netip.AddrPort, now time.Time) {
	if len(data) != 2+16+8+16+32 {
		return
	}
	cookie, nonce, group, mac := data[2:18], data[18:26], [16]byte(data[26:42]), data[42:]
	if !a.fresh(cookie, at, now) {
		a.refuse(nonce, refusedCookie, at)
		return
	}
	one := a.casts[group]
	if one == nil || !hmac.Equal(mac, seal(one.key, data[:42])) {
		a.refuse(nonce, refusedGone, at)
		return
	}
	var who *viewer
	for _, known := range one.viewers {
		if known.at == at {
			who = known
		}
	}
	if who == nil {
		if len(one.viewers) >= airViewers {
			a.refuse(nonce, refusedFull, at)
			return
		}
		who = &viewer{session: newToken(), at: at, credit: airBurst}
		one.viewers[who.session] = who
		a.people[who.session] = one
		// Начать смотреть можно только с полного кадра.
		one.keyAsked = true
	}
	who.seen = now
	said := note(airJoined, nonce, who.session[:])
	a.send(append(said, seal(one.key, said)...), at)
}

// spread раздаёт пакет стримера зрителям.
func (a *Air) spread(session token, body []byte, at netip.AddrPort, now time.Time) {
	one := a.people[session]
	if one == nil || one.session != session || one.at != at {
		return
	}
	one.seen = now
	number := binary.BigEndian.Uint32(body)
	if !one.started {
		one.started, one.high = true, number-1
	}
	ahead := int32(number - one.high)
	switch {
	case ahead > airTail || ahead <= -airTail:
		// Стример начал счёт заново или прислал что-то совсем старое.
		if ahead <= -airTail && ahead > -4*airTail {
			return
		}
		clear(one.gaps)
		one.high = number
	case ahead > 0:
		for missed := one.high + 1; missed != number; missed++ {
			one.gaps[missed] = &gap{since: now}
		}
		one.high = number
	default:
		if one.gaps[number] == nil {
			return // уже было
		}
		delete(one.gaps, number)
	}
	slot := &one.tail[number%airTail]
	slot.number, slot.size = number, 2+copy(slot.data[2:], body)
	slot.data[0], slot.data[1] = airMark, airCast
	one.received++
	one.bytes += uint64(len(body)) * uint64(1+len(one.viewers))
	one.rated += uint64(len(body))
	one.measure(int64(binary.BigEndian.Uint32(body[13:17])), now)
	for _, who := range one.viewers {
		a.send(slot.data[:slot.size], who.at)
	}
}

// measure следит, не копятся ли пакеты по дороге к нам: тогда стримеру пора убавить качество.
func (c *cast) measure(sent int64, now time.Time) {
	way := now.UnixMilli()&0xFFFFFFFF - sent
	if c.baseAt.IsZero() || way < c.base || now.Sub(c.baseAt) > 20*time.Second {
		c.base, c.baseAt = way, now
	}
	if late := float64(way - c.base); late > c.slowest {
		c.slowest = late
	}
}

// listen — просьбы зрителей и прощания.
func (a *Air) listen(kind byte, session token, body []byte, at netip.AddrPort, now time.Time) {
	one := a.people[session]
	if one == nil {
		// Сервер перезапускали: пусть подключатся заново.
		a.send(note(airEnd, session[:]), at)
		return
	}
	if one.session == session {
		if one.at != at {
			// Роутер выдал ему другой порт: пусть представится заново.
			a.send(note(airEnd, session[:]), at)
			return
		}
		one.seen = now
		switch kind {
		case airEnd:
			a.finish(one)
		case airCall:
			// Стример называет адреса зрителя: идём ему навстречу.
			if now.Sub(one.called) >= punchPause {
				one.called = now
				var places []netip.AddrPort
				for ; len(body) >= 6; body = body[6:] {
					places = append(places, netip.AddrPortFrom(netip.AddrFrom4([4]byte(body[:4])), binary.BigEndian.Uint16(body[4:])))
				}
				a.node.punch(places)
			}
		}
		return
	}
	who := one.viewers[session]
	if who == nil || who.at != at {
		a.send(note(airEnd, session[:]), at)
		return
	}
	who.seen = now
	switch kind {
	case airEnd:
		delete(one.viewers, session)
		delete(a.people, session)
	case airKeyAsk:
		one.keyAsked = true
	case airWant:
		for i := 0; i+4 <= len(body) && i < 4*airWantMost && who.credit >= 1; i += 4 {
			number := binary.BigEndian.Uint32(body[i:])
			slot := &one.tail[number%airTail]
			if slot.size > 0 && slot.number == number {
				who.credit--
				one.bytes += uint64(slot.size)
				a.send(slot.data[:slot.size], who.at)
			}
		}
	}
}

func (a *Air) finish(one *cast) {
	for session, who := range one.viewers {
		a.send(note(airEnd, session[:]), who.at)
		delete(a.people, session)
	}
	a.send(note(airEnd, one.session[:]), one.at)
	delete(a.people, one.session)
	delete(a.casts, one.group)
	a.settle(one)
}

func (a *Air) settle(one *cast) {
	if one.bytes > 0 {
		a.node.store.count(one.link, one.bytes, time.Now())
		one.bytes = 0
	}
}

// drop заканчивает эфиры по отозванной ссылке; пустая — все.
func (a *Air) drop(link string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, one := range a.casts {
		if link == "" || one.link == link {
			a.finish(one)
		}
	}
}

func (a *Air) work(done <-chan struct{}) {
	tick := time.NewTicker(airTick)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case now := <-tick.C:
			a.mu.Lock()
			for _, one := range a.casts {
				a.tend(one, now)
			}
			a.mu.Unlock()
		}
	}
}

// tend: просит у стримера потерянное, рассказывает ему, как дела, и забывает ушедших.
func (a *Air) tend(one *cast, now time.Time) {
	if now.Sub(one.seen) > airQuiet {
		a.finish(one)
		return
	}
	for session, who := range one.viewers {
		who.credit = min(airBurst, who.credit+airResend*airTick.Seconds())
		if now.Sub(who.seen) > airQuiet {
			delete(one.viewers, session)
			delete(a.people, session)
		}
	}
	var ask []byte
	for number, missed := range one.gaps {
		if now.Sub(missed.since) > airGiveUp {
			delete(one.gaps, number)
			one.lost++
			continue
		}
		// Пакеты могли просто поменяться местами: просим не сразу.
		if now.Sub(missed.since) >= airTick/2 && now.Sub(missed.asked) >= 4*airTick && len(ask) < 4*airWantMost {
			missed.asked = now
			ask = binary.BigEndian.AppendUint32(ask, number)
		}
	}
	if len(ask) > 0 {
		a.send(note(airMiss, one.session[:], ask), one.at)
	}
	passed := now.Sub(one.told)
	if passed < airReports && !(one.keyAsked && passed >= 2*airTick) {
		return
	}
	if one.told.IsZero() {
		passed = airReports
	}
	one.rate = one.rate*0.7 + 0.3*float64(one.rated)*8/passed.Seconds()
	flags := byte(0)
	if one.keyAsked {
		flags = 1
	}
	said := note(airReport, one.session[:])
	said = binary.BigEndian.AppendUint16(said, uint16(len(one.viewers)))
	said = binary.BigEndian.AppendUint32(said, one.high)
	said = binary.BigEndian.AppendUint32(said, one.received)
	said = binary.BigEndian.AppendUint32(said, one.lost)
	said = binary.BigEndian.AppendUint16(said, uint16(min(one.slowest, 65535)))
	a.send(append(said, flags), one.at)
	one.told, one.keyAsked, one.rated, one.slowest = now, false, 0, 0
}

// settleAll переносит счёт трафика в настройки.
func (a *Air) settleAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, one := range a.casts {
		a.settle(one)
	}
}

// CastView — идущий стрим на экране.
type CastView struct {
	Link    string  `json:"link"`
	Viewers int     `json:"viewers"`
	Mbit    float64 `json:"mbit"`
}

func (a *Air) view() []CastView {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := []CastView{}
	for _, one := range a.casts {
		list = append(list, CastView{one.link, len(one.viewers), float64(int(one.rate/1e5)) / 10})
	}
	return list
}
