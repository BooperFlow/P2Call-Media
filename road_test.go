package main

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/pion/stun/v4"
)

func signedRoad(cookie []byte, old token, user, password string) []byte {
	ask := note(airRoad, cookie, []byte("abcdefgh"), old[:], []byte{byte(len(user))}, []byte(user))
	return append(ask, seal([]byte(password), ask)...)
}

func (c *airClient) road(link Link, old token) token {
	c.t.Helper()
	c.say(signedRoad(c.cookie(), old, link.User, link.Password))
	got := c.next(airRoaded, time.Second)
	if len(got) != 8+8+12+32 {
		c.t.Fatal("дорогу не проложили:", got)
	}
	return token(got[8:16])
}

func passed(session token, channel uint16, inside []byte) []byte {
	return note(airPass, session[:], binary.BigEndian.AppendUint16(nil, channel), inside)
}

func TestRoadCarriesEverythingAndSurvivesNewAddress(t *testing.T) {
	node := testNode(t)
	link := node.store.get().Links[0]
	home := newAirClient(t, node)
	session := home.road(link, token{})

	// TURN отвечает на тот же канал.
	ask := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	home.say(passed(session, 7, ask.Raw))
	got := home.next(airPass, time.Second)
	if len(got) < 10 || token(got[:8]) != session || binary.BigEndian.Uint16(got[8:]) != 7 {
		t.Fatal("ответ не тот:", got)
	}
	answer := &stun.Message{Raw: got[10:]}
	if answer.Decode() != nil || answer.TransactionID != ask.TransactionID {
		t.Fatal("по дороге пришёл не ответ TURN")
	}
	var seen stun.XORMappedAddress
	if seen.GetFrom(answer) != nil || seen.Port != 7 || !virtual.Contains(netip.MustParseAddr(seen.IP.String())) {
		t.Fatal("канал не похож на отдельный адрес:", seen)
	}

	// И эфир тоже. Другой канал — другой человек.
	home.say(passed(session, 8, append(note(airHello, []byte("12345678")), make([]byte, 54)...)))
	got = home.next(airPass, time.Second)
	if len(got) < 12 || got[10] != airMark || got[11] != airWelcome || binary.BigEndian.Uint16(got[8:]) != 8 {
		t.Fatal("эфир по дороге молчит:", got)
	}
	place := node.door().roads
	place.mu.Lock()
	ip := place.all[session].ip
	place.mu.Unlock()
	if real := node.real(netip.AddrPortFrom(ip, 8)); !real.Addr().IsLoopback() {
		t.Fatal("в списке подключений не настоящий адрес:", real)
	}

	// Чужой узнал номер дороги, но пишет с другого адреса: его не слушают.
	moved := newAirClient(t, node)
	moved.say(passed(session, 7, ask.Raw))
	if got := moved.next(airEnd, time.Second); token(got) != session {
		t.Fatal("с другого адреса пустили без ссылки")
	}
	// А хозяин из новой сети возвращается на ту же дорогу.
	if again := moved.road(link, session); again != session {
		t.Fatal("после смены сети дорога другая")
	}
	home.say(passed(session, 7, ask.Raw))
	if got := home.next(airEnd, time.Second); token(got) != session {
		t.Fatal("прежний адрес всё ещё в силе")
	}
	moved.say(note(airKeep, session[:]))
	if got := moved.next(airKeep, time.Second); token(got) != session {
		t.Fatal("дорога не отзывается")
	}
	// Замолчавшего сервер забывает.
	place.sweep(time.Now().Add(2 * roadQuiet))
	moved.say(note(airKeep, session[:]))
	if got := moved.next(airEnd, time.Second); token(got) != session {
		t.Fatal("забытая дорога жива")
	}
}

func TestRoadIsOnlyForThoseWithTheLink(t *testing.T) {
	node := testNode(t)
	link := node.store.get().Links[0]
	stranger := newAirClient(t, node)
	stranger.say(signedRoad(stranger.cookie(), token{}, link.User, "чужой"))
	if got := stranger.next(airRefused, time.Second); len(got) != 9 || got[8] != refusedLogin {
		t.Fatal("пустили без пароля:", got)
	}
	stranger.say(signedRoad(make([]byte, 16), token{}, link.User, link.Password))
	if got := stranger.next(airRefused, time.Second); len(got) != 9 || got[8] != refusedCookie {
		t.Fatal("пустили без проверки адреса:", got)
	}
	for _, bad := range [][]byte{{airMark, airRoad}, {airMark, airPass}, note(airPass, make([]byte, 10)), note(airRoad, make([]byte, 80))} {
		stranger.say(bad)
	}
	stranger.cookie()

	// Отозвали ссылку — закрылись и дороги.
	guest := newAirClient(t, node)
	session := guest.road(link, token{})
	node.door().roads.drop(link.ID)
	if got := guest.next(airEnd, time.Second); token(got) != session {
		t.Fatal("дорога по отозванной ссылке жива")
	}
}

func TestStrictNetworksMeet(t *testing.T) {
	ports := sprayed([]uint16{1030, 65530})
	if len(ports) != sprayPorts || !slices.Contains(ports[:40], 1034) || !slices.Contains(ports[:40], 65526) {
		t.Fatal("перебор не начался с известных портов")
	}
	slices.Sort(ports)
	if len(slices.Compact(ports)) != sprayPorts || ports[0] < 1024 {
		t.Fatal("порты повторяются")
	}

	// Порт меняет наша сеть: навстречу выходит целый рой, и дорогу можно проложить с любым из него.
	node := testNode(t)
	node.private = true
	node.strict.Store(true)
	link := node.store.get().Links[0]
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	node.meet(knock{From: []string{conn.LocalAddr().String()}, Road: true})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	data, doors := make([]byte, 100), map[int]*net.UDPAddr{}
	for len(doors) < swarmSize {
		size, from, err := conn.ReadFromUDP(data)
		if err != nil {
			t.Fatal("вышло навстречу только", len(doors), err)
		}
		if size == 2 && data[1] == airPunch && from.Port != node.port {
			doors[from.Port] = from
		}
	}
	for _, door := range doors {
		own := conn.LocalAddr().(*net.UDPAddr)
		conn.Close()
		meeting, err := net.DialUDP("udp4", own, door)
		if err != nil {
			t.Fatal(err)
		}
		defer meeting.Close()
		session := (&airClient{t, meeting}).road(link, token{})
		roads := node.door().roads
		roads.sweep(time.Now().Add(swarmLives + time.Second))
		roads.mu.Lock()
		left := len(roads.extra)
		roads.mu.Unlock()
		if left != 1 {
			t.Fatal("ненужные порты остались открыты:", left)
		}
		(&airClient{t, meeting}).say(note(airKeep, session[:]))
		return
	}
}
