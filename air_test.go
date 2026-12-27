package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/coder/websocket"
	"golang.org/x/crypto/chacha20poly1305"
)

type airClient struct {
	t    *testing.T
	conn *net.UDPConn
}

func newAirClient(t *testing.T, node *Node) *airClient {
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &airClient{t, conn}
}

// next ждёт пакет нужного вида; пусто — не пришёл.
func (c *airClient) next(kind byte, wait time.Duration) []byte {
	_ = c.conn.SetReadDeadline(time.Now().Add(wait))
	data := make([]byte, 2000)
	for {
		size, err := c.conn.Read(data)
		if err != nil {
			return nil
		}
		if data[0] == airMark && data[1] == kind {
			return append([]byte(nil), data[2:size]...)
		}
	}
}

func (c *airClient) say(data []byte) { _, _ = c.conn.Write(data) }

func (c *airClient) cookie() []byte {
	c.say(append(note(airHello, []byte("12345678")), make([]byte, 54)...))
	got := c.next(airWelcome, time.Second)
	if len(got) != 25 {
		c.t.Fatal("нет приветствия:", got)
	}
	return got[8:24]
}

func signedOpen(cookie []byte, group [16]byte, user, password string) []byte {
	ask := note(airOpen, cookie, []byte("abcdefgh"), group[:], []byte{byte(len(user))}, []byte(user))
	return append(ask, seal([]byte(password), ask)...)
}

func signedJoin(cookie []byte, group [16]byte, key []byte) []byte {
	ask := note(airJoin, cookie, []byte("abcdefgh"), group[:])
	return append(ask, seal(key, ask)...)
}

func airBody(number uint32, text string) []byte {
	body := make([]byte, airHead)
	binary.BigEndian.PutUint32(body, number)
	return append(body, text...)
}

func TestStreamIsHandedToEveryViewer(t *testing.T) {
	node := testNode(t)
	link := node.store.get().Links[0]
	group := [16]byte{1, 2, 3}
	key := viewerKey(link.Password, group[:])

	host := newAirClient(t, node)
	host.say(signedOpen(host.cookie(), group, link.User, link.Password))
	opened := host.next(airOpened, time.Second)
	if len(opened) != 8+8+6+6+32 {
		t.Fatal("эфир не начался:", opened)
	}
	session := opened[8:16]
	if !bytes.Equal(opened[28:], seal([]byte(link.Password), note(airOpened, opened[:28]))) {
		t.Fatal("ответ сервера не подписан")
	}

	viewers := []*airClient{}
	for range 3 {
		viewer := newAirClient(t, node)
		viewer.say(signedJoin(viewer.cookie(), group, key))
		if joined := viewer.next(airJoined, time.Second); len(joined) != 48 {
			t.Fatal("зрителя не пустили:", joined)
		}
		viewers = append(viewers, viewer)
	}
	if report := host.next(airReport, time.Second); len(report) < 25 || report[24]&1 == 0 {
		t.Fatal("новому зрителю нужен полный кадр, а стример об этом не узнал:", report)
	}
	send := func(number uint32, text string) { host.say(note(airData, session, airBody(number, text))) }
	send(1, "раз")
	send(2, "два")
	// Третий потерялся: сервер заметит сам и попросит.
	send(4, "четыре")
	missed := host.next(airMiss, time.Second)
	if len(missed) != 12 || binary.BigEndian.Uint32(missed[8:]) != 3 {
		t.Fatal("потерю не заметили:", missed)
	}
	send(3, "три")
	send(3, "три")
	for _, viewer := range viewers {
		got := ""
		for range 4 {
			got += string(viewer.next(airCast, time.Second)[airHead:]) + " "
		}
		if got != "раз два четыре три " {
			t.Fatal("зритель получил:", got)
		}
		if extra := viewer.next(airCast, 50*time.Millisecond); extra != nil {
			t.Fatal("повтор разослан второй раз")
		}
	}

	// Потерянное зрителем повторяет сервер, стример об этом не знает.
	viewers[0].say(signedJoin(viewers[0].cookie(), group, key))
	own := viewers[0].next(airJoined, time.Second)[8:16]
	viewers[0].say(note(airWant, own, binary.BigEndian.AppendUint32(nil, 2), binary.BigEndian.AppendUint32(nil, 99)))
	if again := viewers[0].next(airCast, time.Second); again == nil || string(again[airHead:]) != "два" {
		t.Fatal("повтора нет:", again)
	}

	if casts := node.door().air.view(); len(casts) != 1 || casts[0].Viewers != 3 || len(casts[0].People) != 3 || casts[0].People[0].Since.IsZero() || casts[0].Since.IsZero() {
		t.Fatal(casts)
	}
	node.door().air.settleAll()
	if node.store.get().Links[0].Month == 0 {
		t.Fatal("трафик стрима не посчитан")
	}
	host.say(note(airEnd, session))
	if viewers[1].next(airEnd, time.Second) == nil {
		t.Fatal("зритель не узнал, что стрим закончился")
	}
	air := node.door().air
	air.mu.Lock()
	defer air.mu.Unlock()
	if len(air.people) != 0 {
		t.Fatal("после стрима кто-то остался")
	}
}

func TestAirKeepsStrangersOut(t *testing.T) {
	node := testNode(t)
	link := node.store.get().Links[0]
	group := [16]byte{9}
	host := newAirClient(t, node)
	refused := func(client *airClient, ask []byte, why byte) {
		t.Helper()
		client.say(ask)
		if got := client.next(airRefused, time.Second); len(got) != 9 || got[8] != why {
			t.Fatalf("ждали отказ %d, а пришло %v", why, got)
		}
	}
	refused(host, signedOpen(host.cookie(), group, link.User, "wrong"), refusedLogin)
	refused(host, signedOpen(make([]byte, 16), group, link.User, link.Password), refusedCookie)
	refused(host, signedJoin(host.cookie(), group, make([]byte, 32)), refusedGone)
	host.say(signedOpen(host.cookie(), group, link.User, link.Password))
	session := host.next(airOpened, time.Second)[8:16]
	viewer := newAirClient(t, node)
	refused(viewer, signedJoin(viewer.cookie(), group, make([]byte, 32)), refusedGone)
	// Чужая метка не подходит: просьбу с подделанного адреса так не повторить.
	refused(viewer, signedJoin(host.cookie(), group, viewerKey(link.Password, group[:])), refusedCookie)

	key := viewerKey(link.Password, group[:])
	viewer.say(signedJoin(viewer.cookie(), group, key))
	own := viewer.next(airJoined, time.Second)[8:16]
	// Ни зритель, ни посторонний с чужим номером вещать не могут.
	viewer.say(note(airData, own, airBody(1, "подделка")))
	viewer.say(note(airData, session, airBody(1, "подделка")))
	if got := viewer.next(airCast, 100*time.Millisecond); got != nil {
		t.Fatal("подделку раздали")
	}
	// Короткая просьба не получает ответа длиннее себя.
	viewer.say(note(airHello, []byte("12345678")))
	if viewer.next(airWelcome, 100*time.Millisecond) != nil {
		t.Fatal("сервером можно усилить чужую атаку")
	}
	for size := range 80 {
		for kind := range byte(20) {
			viewer.say(append([]byte{airMark, kind}, make([]byte, size)...))
		}
	}
	node.drop(link.ID)
	if viewer.next(airEnd, time.Second) == nil {
		t.Fatal("ссылку отозвали, а стрим идёт")
	}
}

func TestServerGoesToMeetTheViewer(t *testing.T) {
	node := testNode(t)
	node.private = true
	link := node.store.get().Links[0]
	host := newAirClient(t, node)
	host.say(signedOpen(host.cookie(), [16]byte{5}, link.User, link.Password))
	session := host.next(airOpened, time.Second)[8:16]
	// Этот сокет сам серверу ещё не писал.
	viewer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	port := viewer.LocalAddr().(*net.UDPAddr).Port
	host.say(note(airCall, session, []byte{127, 0, 0, 1}, binary.BigEndian.AppendUint16(nil, uint16(port))))
	data := make([]byte, 100)
	_ = viewer.SetReadDeadline(time.Now().Add(time.Second))
	size, from, err := viewer.ReadFromUDP(data)
	if err != nil || size != 2 || data[1] != airPunch || from.Port != node.port {
		t.Fatal("сервер не пошёл навстречу:", size, from, err)
	}
}

func TestKnockIsReadOnlyWithTheLink(t *testing.T) {
	link, _ := newLink("")
	keys, _ := keysOf(&link)
	box, _ := chacha20poly1305.NewX(keys.seal)
	now := time.Now()
	write := func(at time.Time, name string) string {
		text, _ := json.Marshal(knock{From: []string{"93.184.216.34:5000", "[::1]:5000", "чепуха"}, At: at.Unix()})
		nonce := make([]byte, 24)
		return base64.StdEncoding.EncodeToString(box.Seal(nonce, nonce, text, []byte(name)))
	}
	said, ok := openKnock(&link, write(now, knockName(&link)), now)
	places := said.places()
	if !ok || len(places) != 1 || places[0].String() != "93.184.216.34:5000" {
		t.Fatal(places, ok)
	}
	if _, ok := openKnock(&link, write(now.Add(-time.Hour), knockName(&link)), now); ok {
		t.Fatal("принята старая просьба")
	}
	if _, ok := openKnock(&link, write(now, keys.name), now); ok {
		t.Fatal("записка с адресом сошла за просьбу")
	}
	other, _ := newLink("")
	if _, ok := openKnock(&other, write(now, knockName(&other)), now); ok {
		t.Fatal("чужая просьба принята")
	}
	for _, bad := range []string{"", "AAAA", "не база64"} {
		if _, ok := openKnock(&link, bad, now); ok {
			t.Fatal(bad)
		}
	}
}

func TestLostHostFreesTheServer(t *testing.T) {
	node := testNode(t)
	link := node.store.get().Links[0]
	host := newAirClient(t, node)
	host.say(signedOpen(host.cookie(), [16]byte{7}, link.User, link.Password))
	host.next(airOpened, time.Second)
	air := node.door().air
	air.mu.Lock()
	for _, one := range air.casts {
		air.tend(one, time.Now().Add(airQuiet+time.Second))
	}
	left := len(air.casts) + len(air.people)
	air.mu.Unlock()
	if left != 0 {
		t.Fatal("пропавший стример занимает место")
	}
}

func TestBeaconIsReadOnlyWithTheLink(t *testing.T) {
	link, _ := newLink("")
	place := whereabouts{External: "93.184.216.34:3478", Local: "192.168.1.5:3478", At: 1_800_000_000}
	event, id, err := beaconEvent(&link, place)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{link.User, link.Password, "93.184", "192.168", "p2call"} {
		if strings.Contains(strings.ToLower(string(event)), secret) {
			t.Fatal("в записке видно:", secret)
		}
	}
	var whole []json.RawMessage
	_ = json.Unmarshal(event, &whole)
	var body struct {
		ID, Pubkey, Content, Sig string
	}
	_ = json.Unmarshal(whole[1], &body)
	public, _ := hex.DecodeString(body.Pubkey)
	number, _ := hex.DecodeString(id)
	mark, _ := hex.DecodeString(body.Sig)
	author, err := schnorr.ParsePubKey(public)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := schnorr.ParseSignature(mark)
	if err != nil || body.ID != id || !signature.Verify(number, author) {
		t.Fatal("подпись не сходится", err)
	}
	keys, _ := keysOf(&link)
	box, _ := chacha20poly1305.NewX(keys.seal)
	sealed, _ := base64.StdEncoding.DecodeString(body.Content)
	text, err := box.Open(nil, sealed[:24], sealed[24:], []byte(keys.name))
	var got whereabouts
	if err != nil || json.Unmarshal(text, &got) != nil || got != place {
		t.Fatal(err, got)
	}
}

func TestBeaconIsPublishedOnce(t *testing.T) {
	local, ok := localIP()
	if !ok {
		t.Skip("нет сети")
	}
	got := make(chan int, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		count := 0
		for {
			_, data, err := socket.Read(context.Background())
			if err != nil {
				got <- count
				return
			}
			count++
			var message []json.RawMessage
			var event struct{ ID string }
			_ = json.Unmarshal(data, &message)
			_ = json.Unmarshal(message[1], &event)
			said, _ := json.Marshal([]any{"OK", event.ID, true, ""})
			_ = socket.Write(context.Background(), websocket.MessageText, said)
		}
	}))
	defer server.Close()
	was := beaconNodes
	beaconNodes = []string{"ws" + strings.TrimPrefix(server.URL, "http"), "ws://127.0.0.1:1"}
	defer func() { beaconNodes = was }()
	store, _ := openStore(t.TempDir())
	node := newNode(store, &Log{})
	conf := store.get()
	outside := netip.MustParseAddr("93.184.216.34")
	node.announce(&conf, outside)
	if count := <-got; count != 1 {
		t.Fatal("записок:", count)
	}
	node.announce(&conf, outside)
	node.announce(&conf, local) // постоянный адрес искать не надо
	conf.Silent = true
	node.announce(&conf, netip.MustParseAddr("93.184.216.35"))
	select {
	case <-got:
		t.Fatal("записка оставлена без нужды")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSwitchSurvivesRestart(t *testing.T) {
	app := testApp(t)
	if err := app.power(false); err != nil {
		t.Fatal(err)
	}
	if app.node.running() || app.wanted() {
		t.Fatal("сервер работает")
	}
	if err := app.power(true); err != nil {
		t.Fatal(err)
	}
	if !app.node.running() || !app.wanted() {
		t.Fatal("сервер не включился")
	}
}
