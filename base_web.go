package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Как с базой разговаривают: вход и просьбы — по HTTP, новости — по WebSocket. Адреса и вид ответов
// те же, что у Supabase, поэтому P2Call не знает, с кем говорит.

func (b *Base) handler() http.Handler {
	mux := http.NewServeMux()
	type entry struct {
		Email, Password string
		Refresh         string `json:"refresh_token"`
	}
	read := func(r *http.Request) (entry, error) {
		var ask entry
		if json.NewDecoder(r.Body).Decode(&ask) != nil {
			return ask, wrong("bad_request")
		}
		return ask, nil
	}
	mux.HandleFunc("POST /auth/v1/signup", func(w http.ResponseWriter, r *http.Request) {
		ask, err := read(r)
		var got any
		if err == nil {
			got, err = b.signUp(source(r), ask.Email, ask.Password)
		}
		respond(w, got, err)
	})
	mux.HandleFunc("POST /auth/v1/token", func(w http.ResponseWriter, r *http.Request) {
		ask, err := read(r)
		var got any
		switch {
		case err != nil:
		case r.URL.Query().Get("grant_type") == "refresh_token":
			got, err = b.refresh(source(r), ask.Refresh)
		default:
			got, err = b.signIn(source(r), ask.Email, ask.Password)
		}
		respond(w, got, err)
	})
	mux.HandleFunc("POST /auth/v1/logout", func(w http.ResponseWriter, r *http.Request) { respond(w, nil, b.signOut(bearer(r))) })
	mux.HandleFunc("PUT /auth/v1/user", func(w http.ResponseWriter, r *http.Request) {
		ask, err := read(r)
		var got any
		if err == nil {
			got, err = b.setPassword(bearer(r), ask.Password)
		}
		respond(w, got, err)
	})
	mux.HandleFunc("POST /rest/v1/rpc/{name}", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			respond(w, nil, wrong("bad_request"))
			return
		}
		got, err := b.call(r.PathValue("name"), bearer(r), body)
		respond(w, got, err)
	})
	mux.HandleFunc("GET /realtime/v1/websocket", b.hub.serve)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("apikey")
		if key == "" {
			key = r.URL.Query().Get("apikey")
		}
		if subtle.ConstantTimeCompare([]byte(key), []byte(b.Key)) != 1 {
			respond(w, nil, &Trouble{401, "invalid_key", "Invalid API key"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r)
	})
}

// source — откуда пришла просьба. У IPv6 одному человеку достаётся целая сеть адресов, поэтому берём её.
func source(r *http.Request) string {
	at, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	ip := at.Addr().Unmap().WithZone("")
	if ip.Is6() {
		if net, err := ip.Prefix(48); err == nil {
			return net.String()
		}
	}
	return ip.String()
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func respond(w http.ResponseWriter, body any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		var trouble *Trouble
		if !errors.As(err, &trouble) {
			trouble = &Trouble{500, "failed", "failed"}
		}
		w.WriteHeader(trouble.status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": trouble.code, "message": trouble.text})
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

// ------------------------------------------------------------------ новости

const (
	mostSockets = 3000
	mostTopics  = 220
	hubQueue    = 512
)

type meta struct {
	ref   string
	state map[string]any
	from  *listener
}

type joined struct {
	ref string // номер входа на канал: по нему приложение узнаёт свои сообщения
	key string
}

// listener — одно открытое приложение.
type listener struct {
	socket  *websocket.Conn
	out     chan []byte
	user    string
	session string
	until   time.Time
	topics  map[string]joined
	gone    bool
	pace    int
	since   time.Time
}

type hub struct {
	base *Base
	mu   sync.Mutex
	all  map[*listener]bool
	// канал → кто слушает; канал → ключ → отметка
	topics  map[string]map[*listener]bool
	present map[string]map[string]*meta
	closed  bool
}

func newHub(b *Base) *hub {
	return &hub{base: b, all: map[*listener]bool{}, topics: map[string]map[*listener]bool{}, present: map[string]map[string]*meta{}}
}

type phrase struct {
	Topic   string          `json:"topic"`
	Event   string          `json:"event"`
	Ref     *string         `json:"ref"`
	JoinRef *string         `json:"join_ref"`
	Payload json.RawMessage `json:"payload"`
}

const realtimePrefix = "realtime:"

func spoken(topic, event string, ref *string, payload any) []byte {
	if topic != "phoenix" {
		topic = realtimePrefix + topic
	}
	text, _ := json.Marshal(map[string]any{"topic": topic, "event": event, "ref": ref, "payload": payload})
	return text
}

// tell кладёт в очередь. Кто не успевает читать, с тем связь рвётся: он вернётся и всё перечитает.
func (l *listener) tell(text []byte) {
	if l.gone {
		return
	}
	select {
	case l.out <- text:
	default:
		l.leave()
	}
}

func (l *listener) leave() {
	if !l.gone {
		l.gone = true
		close(l.out)
	}
}

func (h *hub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	full := h.closed || len(h.all) >= mostSockets
	h.mu.Unlock()
	if full {
		respond(w, nil, &Trouble{503, "full", "full"})
		return
	}
	// Страницам в браузере сюда незачем, поэтому чужие источники библиотека отклоняет сама.
	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	socket.SetReadLimit(256 << 10)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	me := &listener{socket: socket, out: make(chan []byte, hubQueue), topics: map[string]joined{}, until: time.Now().Add(30 * time.Second), since: time.Now()}
	h.mu.Lock()
	h.all[me] = true
	h.mu.Unlock()
	defer h.forget(me)
	go func() {
		defer stop()
		for text := range me.out {
			wait, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := socket.Write(wait, websocket.MessageText, text)
			cancel()
			if err != nil {
				return
			}
		}
		_ = socket.Close(websocket.StatusNormalClosure, "")
	}()
	for {
		// Приложение шлёт удар сердца каждые 20 секунд.
		wait, cancel := context.WithTimeout(ctx, 60*time.Second)
		_, data, err := socket.Read(wait)
		cancel()
		if err != nil {
			return
		}
		var said phrase
		if json.Unmarshal(data, &said) != nil || !h.hear(me, &said) {
			return
		}
	}
}

func (h *hub) hear(me *listener, said *phrase) bool {
	now := time.Now()
	h.mu.Lock()
	if now.Sub(me.since) > time.Minute {
		me.since, me.pace = now, 0
	}
	me.pace++
	good := me.pace <= 1500 && !me.gone && now.Before(me.until.Add(time.Minute))
	h.mu.Unlock()
	if !good {
		return false
	}
	reply := func(status string, response any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		topic := strings.TrimPrefix(said.Topic, realtimePrefix)
		me.tell(spoken(topic, "phx_reply", said.Ref, map[string]any{"status": status, "response": response}))
	}
	topic, ours := strings.CutPrefix(said.Topic, realtimePrefix)
	if !ours {
		if said.Topic == "phoenix" && said.Event == "heartbeat" {
			reply("ok", none{})
		}
		return true
	}
	switch said.Event {
	case "phx_join":
		var ask struct {
			Token  string `json:"access_token"`
			Config struct {
				Presence struct {
					Enabled bool   `json:"enabled"`
					Key     string `json:"key"`
				} `json:"presence"`
			} `json:"config"`
		}
		_ = json.Unmarshal(said.Payload, &ask)
		if !h.enter(me, ask.Token) || !h.base.mayListen(me.user, topic) {
			reply("error", map[string]string{"reason": "Unauthorized"})
			return true
		}
		h.join(me, topic, said.Ref, ask.Config.Presence.Key)
	case "phx_leave":
		func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.quit(me, topic)
		}()
		reply("ok", none{})
	case "access_token":
		var ask struct {
			Token string `json:"access_token"`
		}
		_ = json.Unmarshal(said.Payload, &ask)
		h.enter(me, ask.Token)
	case "presence":
		var ask struct {
			Event   string         `json:"event"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal(said.Payload, &ask) != nil || len(said.Payload) > 8000 || !strings.HasPrefix(topic, "server:") {
			return true
		}
		if ask.Event == "track" {
			h.track(me, topic, ask.Payload)
		} else {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.untrack(me, topic)
		}
	}
	return true
}

// enter проверяет пропуск. Одно соединение — один человек.
func (h *hub) enter(me *listener, token string) bool {
	one, session, until, err := h.base.whoUntil(token)
	if err != nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if me.user != "" && (me.user != one.ID || me.session != session) {
		return false
	}
	me.user, me.session, me.until = one.ID, session, until
	return true
}

func (b *Base) whoUntil(token string) (*Account, string, time.Time, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	one, session, err := b.who(token)
	pass, _ := b.read(token)
	return one, session, pass.until, err
}

func (b *Base) mayListen(user, topic string) bool {
	if topic == "user:"+user {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rest, ok := strings.CutPrefix(topic, "server:")
	id, _, _ := strings.Cut(rest, ":")
	hall := b.halls[id]
	return ok && hall != nil && member(hall, user) && topicOf(hall) == topic
}

func (h *hub) join(me *listener, topic string, ref *string, key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if me.gone || len(me.topics) >= mostTopics || len(key) > 100 {
		return
	}
	h.quit(me, topic)
	if key == "" {
		key = newID()
	}
	number := ""
	if ref != nil {
		number = *ref
	}
	me.topics[topic] = joined{number, key}
	if h.topics[topic] == nil {
		h.topics[topic] = map[*listener]bool{}
	}
	h.topics[topic][me] = true
	me.tell(spoken(topic, "phx_reply", ref, map[string]any{"status": "ok", "response": map[string]any{"postgres_changes": []any{}}}))
	if strings.HasPrefix(topic, "server:") {
		list := map[string]any{}
		for key, one := range h.present[topic] {
			list[key] = map[string]any{"metas": []any{one.view("")}}
		}
		me.tell(spoken(topic, "presence_state", nil, list))
	}
}

func (m *meta) view(previous string) map[string]any {
	view := map[string]any{}
	for name, value := range m.state {
		view[name] = value
	}
	view["phx_ref"] = m.ref
	if previous != "" {
		view["phx_ref_prev"] = previous
	}
	return view
}

func (h *hub) quit(me *listener, topic string) {
	if _, ok := me.topics[topic]; !ok {
		return
	}
	h.untrack(me, topic)
	delete(me.topics, topic)
	delete(h.topics[topic], me)
	if len(h.topics[topic]) == 0 {
		delete(h.topics, topic)
	}
}

func (h *hub) track(me *listener, topic string, state map[string]any) {
	ref, err := random(8)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	place, ok := me.topics[topic]
	if !ok || me.gone {
		return
	}
	if h.present[topic] == nil {
		h.present[topic] = map[string]*meta{}
	}
	was := h.present[topic][place.key]
	fresh := &meta{ref: ref, state: state, from: me}
	h.present[topic][place.key] = fresh
	leaves, previous := map[string]any{}, ""
	if was != nil {
		previous = was.ref
		leaves[place.key] = map[string]any{"metas": []any{was.view("")}}
	}
	h.shout(topic, spoken(topic, "presence_diff", nil, map[string]any{
		"joins": map[string]any{place.key: map[string]any{"metas": []any{fresh.view(previous)}}}, "leaves": leaves,
	}))
}

func (h *hub) untrack(me *listener, topic string) {
	key := me.topics[topic].key
	// Под тем же ключом уже могло вернуться новое соединение: его отметку не трогаем.
	was := h.present[topic][key]
	if was == nil || was.from != me {
		return
	}
	delete(h.present[topic], key)
	if len(h.present[topic]) == 0 {
		delete(h.present, topic)
	}
	h.shout(topic, spoken(topic, "presence_diff", nil, map[string]any{
		"joins": none{}, "leaves": map[string]any{key: map[string]any{"metas": []any{was.view("")}}},
	}))
}

func (h *hub) shout(topic string, text []byte) {
	for one := range h.topics[topic] {
		one.tell(text)
	}
}

func (h *hub) send(topic, event string, payload any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.topics[topic]) > 0 {
		h.shout(topic, spoken(topic, "broadcast", nil, map[string]any{"type": "broadcast", "event": event, "payload": payload}))
	}
}

func (h *hub) forget(me *listener) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for topic := range me.topics {
		h.quit(me, topic)
	}
	delete(h.all, me)
	me.leave()
}

// drop рвёт связь с устройством, на котором вышли.
func (h *hub) drop(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for one := range h.all {
		if one.session == session {
			one.leave()
		}
	}
}

// expel убирает человека с каналов сервера; пусто — всех.
func (h *hub) expel(user, hall string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for one := range h.all {
		if user != "" && one.user != user {
			continue
		}
		for topic := range one.topics {
			if topic == "server:"+hall || strings.HasPrefix(topic, "server:"+hall+":") {
				h.quit(one, topic)
				one.tell(spoken(topic, "phx_close", nil, none{}))
			}
		}
	}
}

func (h *hub) online() map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := map[string]bool{}
	for one := range h.all {
		list[one.user] = true
	}
	return list
}

func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for one := range h.all {
		one.leave()
	}
}
