package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rsc.io/qr"
)

//go:embed web
var webFiles embed.FS

const panelPort = "47800"

// App — всё вместе: сервер, его настройки и панель. Панель слышна только на этом же компьютере, с
// другого к ней ходят через SSH.
type App struct {
	dir     string
	store   *Store
	log     *Log
	node    *Node
	token   string
	address string
	newest  atomic.Pointer[string]
	// Программа с окном: умеет ставить сервер и на другие компьютеры.
	desk *Desk
	quit context.CancelFunc

	keeping   sync.Mutex
	restoring sync.Mutex
	keeper    *Keeper
	post      *Post
	copyFault atomic.Value // почему не вышла последняя копия
}

// Door — где панель и чем её открыть. Лежит в файле, который может читать только владелец.
type Door struct {
	Address string `json:"address"`
	Token   string `json:"token"`
}

func (d Door) page() string { return "http://" + d.Address + "/#" + d.Token }

func readDoor(dir string) (Door, error) {
	var door Door
	data, err := os.ReadFile(filepath.Join(dir, "panel.json"))
	if err == nil {
		err = json.Unmarshal(data, &door)
	}
	return door, err
}

func (a *App) openPanel() (net.Listener, error) {
	token, err := random(24)
	if err != nil {
		return nil, err
	}
	if was, err := readDoor(a.dir); err == nil && len(was.Token) == len(token) {
		token = was.Token
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:"+panelPort)
	if err != nil {
		if listener, err = net.Listen("tcp4", "127.0.0.1:0"); err != nil {
			return nil, err
		}
	}
	a.token, a.address = token, listener.Addr().String()
	data, err := json.Marshal(Door{a.address, token})
	if err == nil {
		err = writePrivate(filepath.Join(a.dir, "panel.json"), data)
	}
	if err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func (a *App) handler() http.Handler {
	site, _ := fs.Sub(webFiles, "web")
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(site))
	api := http.NewServeMux()
	api.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) { reply(w, a.state(), nil) })
	api.HandleFunc("POST /api/check", act(a, func(struct{}) error { a.node.refresh(); a.node.check(); return nil }))
	api.HandleFunc("POST /api/link/new", act(a, func(ask struct{ Name string }) error { return a.addLink(ask.Name) }))
	api.HandleFunc("POST /api/link/name", act(a, func(ask struct{ ID, Name string }) error { return a.nameLink(ask.ID, ask.Name) }))
	api.HandleFunc("POST /api/link/renew", act(a, func(ask struct{ ID string }) error { return a.renewLink(ask.ID) }))
	api.HandleFunc("POST /api/link/drop", act(a, func(ask struct{ ID string }) error { return a.dropLink(ask.ID) }))
	api.HandleFunc("POST /api/settings", act(a, a.settings))
	api.HandleFunc("POST /api/power", act(a, func(ask struct{ On bool }) error { return a.power(ask.On) }))
	a.baseRoutes(api)
	a.autoRoutes(api)
	if a.desk != nil {
		a.desk.routes(api)
	}
	mux.Handle("/api/", http.MaxBytesHandler(api, 1<<16))
	mux.HandleFunc("POST /api/base/restore", a.baseRestore)
	return a.guard(mux)
}

// guard не даёт говорить с панелью чужим страницам в том же браузере и другим людям на компьютере.
func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil || host != "127.0.0.1" && host != "localhost" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		head := w.Header()
		head.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		head.Set("X-Content-Type-Options", "nosniff")
		head.Set("Referrer-Policy", "no-referrer")
		head.Set("Cache-Control", "no-store")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(given), []byte(a.token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, body any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		var fault Fault
		if !errors.As(err, &fault) {
			// Подробность покажем, но без перевода: это сбой, а не ошибка человека.
			_ = json.NewEncoder(w).Encode(map[string]string{"fault": "failed", "more": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"fault": string(fault)})
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

// act — действие: принимает просьбу, а отвечает новым состоянием.
func act[T any](a *App, do func(T) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var ask T
		if err := json.NewDecoder(r.Body).Decode(&ask); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		err := do(ask)
		reply(w, a.state(), err)
	}
}

// LinkView — ссылка на экране.
type LinkView struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Link   string    `json:"link"`
	Code   []string  `json:"code"`
	Active int       `json:"active"`
	Month  uint64    `json:"month"`
	Used   time.Time `json:"used"`
}

type State struct {
	Version   string     `json:"version"`
	Newest    string     `json:"newest,omitempty"`
	Running   bool       `json:"running"`
	Desk      *DeskView  `json:"desk,omitempty"`
	Check     *Check     `json:"check,omitempty"`
	Links     []LinkView `json:"links"`
	Address   string     `json:"address"`
	Port      int        `json:"port"`
	Min       int        `json:"min"`
	Max       int        `json:"max"`
	SpanMin   int        `json:"span_min"`
	SpanMax   int        `json:"span_max"`
	Busy      int        `json:"busy"`
	Router    bool       `json:"router"`
	LimitGB   int        `json:"limit_gb"`
	Month     uint64     `json:"month"`
	Refused   uint64     `json:"refused"`
	DuckName  string     `json:"duck_name"`
	DuckReady bool       `json:"duck_ready"`
	Silent    bool       `json:"silent"`
	Casts     []CastView `json:"casts"`
	Calls     []CallView `json:"calls"`
	Log       []Entry    `json:"log"`
	Base      *BaseView  `json:"base"`
}

// linkHost — что стоит в ссылках: заданное имя или найденный адрес.
func linkHost(conf *Config) string {
	switch {
	case conf.Address != "":
		return conf.Address
	case conf.DuckName != "":
		return conf.DuckName + ".duckdns.org"
	}
	return ""
}

func (a *App) linkHost() string {
	conf := a.store.get()
	if host := linkHost(&conf); host != "" {
		return host
	}
	if external := a.node.external.Load(); external != nil {
		return external.String()
	}
	// Внешний адрес неизвестен: хватит и домашнего. Ссылка одна, а какой адрес сейчас годится, P2Call
	// узнаёт у самого сервера.
	if local, ok := localIP(); ok {
		return local.String()
	}
	return ""
}

func linkText(link *Link, host string, port int) string {
	text := "turn:" + link.User + ":" + link.Password + "@" + host
	if port != defaultPort {
		text += ":" + itoa(port)
	}
	return text
}

func (a *App) state() State {
	conf := a.store.get()
	low, high := span(&conf)
	state := State{
		Version: version, Running: a.node.running(), Check: a.node.last.Load(), Links: []LinkView{},
		Address: conf.Address, Port: conf.Port, Min: conf.Min, Max: conf.Max, SpanMin: low, SpanMax: high,
		Router: conf.Router, LimitGB: conf.LimitGB, Refused: a.node.refused.Load(),
		DuckName: conf.DuckName, DuckReady: conf.DuckToken != "", Log: a.log.list(),
		Silent: conf.Silent, Casts: []CastView{}, Calls: a.node.calls(),
	}
	if door := a.node.door(); door != nil {
		state.Casts = door.air.view()
	}
	if newest := a.newest.Load(); newest != nil {
		state.Newest = *newest
	}
	if a.desk != nil {
		state.Desk = a.desk.view()
	}
	state.Base = a.baseView()
	host := a.linkHost()
	active := a.node.active()
	for i := range conf.Links {
		link := &conf.Links[i]
		view := LinkView{ID: link.ID, Name: link.Name, Active: active[link.ID], Month: link.Month, Used: link.Used}
		if host != "" {
			view.Link = linkText(link, host, conf.Port)
			view.Code = drawCode(view.Link)
		}
		state.Busy += view.Active
		state.Month += link.Month
		if link.Base {
			continue // она внутри кода базы, а отдельно только сбивала бы с толку
		}
		state.Links = append(state.Links, view)
	}
	return state
}

// drawCode рисует QR-код строками из нулей и единиц.
func drawCode(text string) []string {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return nil
	}
	rows := make([]string, code.Size)
	for y := range rows {
		row := make([]byte, code.Size)
		for x := range row {
			row[x] = '0'
			if code.Black(x, y) {
				row[x] = '1'
			}
		}
		rows[y] = string(row)
	}
	return rows
}

// wanted — должен ли сервер работать. В программе с окном его сначала включают.
func (a *App) wanted() bool {
	conf := a.store.get()
	if a.desk != nil {
		return conf.Local
	}
	return !conf.Off
}

// power включает сервер и выключает его. Выбор переживает перезагрузку, а панель работает всегда.
func (a *App) power(on bool) error {
	if on {
		if err := a.node.start(); err != nil {
			return err
		}
		if a.desk != nil {
			askFirewall()
		}
	} else {
		a.node.stop()
	}
	if err := a.store.change(func(conf *Config) error {
		conf.Off = !on
		conf.Local = on
		return nil
	}); err != nil {
		return err
	}
	if on {
		a.node.refresh()
		go a.node.check()
	}
	return nil
}

func (a *App) addLink(name string) error {
	link, err := newLink(name)
	if err != nil {
		return err
	}
	return a.store.change(func(conf *Config) error {
		if len(conf.Links) >= maxLinks {
			return Fault("many_links")
		}
		conf.Links = append(conf.Links, link)
		return nil
	})
}

func (a *App) editLink(id string, edit func(*Link)) error {
	return a.store.change(func(conf *Config) error {
		for i := range conf.Links {
			if conf.Links[i].ID == id {
				edit(&conf.Links[i])
				return nil
			}
		}
		return Fault("no_link")
	})
}

func (a *App) nameLink(id, name string) error {
	name, err := cleanName(name)
	if err != nil {
		return err
	}
	return a.editLink(id, func(link *Link) { link.Name = name })
}

// renewLink меняет пароль: прежняя ссылка перестаёт работать у всех, у кого она есть.
func (a *App) renewLink(id string) error {
	fresh, err := newLink("")
	if err != nil {
		return err
	}
	err = a.editLink(id, func(link *Link) { link.User, link.Password = fresh.User, fresh.Password })
	if err == nil {
		a.node.drop(id)
	}
	return err
}

func (a *App) dropLink(id string) error {
	if link := a.baseLink(); link != nil && link.ID == id {
		return Fault("no_link")
	}
	err := a.store.change(func(conf *Config) error {
		for i := range conf.Links {
			if conf.Links[i].ID == id {
				conf.Links = append(conf.Links[:i], conf.Links[i+1:]...)
				return nil
			}
		}
		return Fault("no_link")
	})
	if err == nil {
		a.node.drop(id)
	}
	return err
}

// Settings — то, что прислала панель. Чего в просьбе нет, то не меняется.
type Settings struct {
	Address   *string `json:"address"`
	Port      *int    `json:"port"`
	Min       *int    `json:"min"`
	Max       *int    `json:"max"`
	Router    *bool   `json:"router"`
	LimitGB   *int    `json:"limit_gb"`
	DuckName  *string `json:"duck_name"`
	DuckToken *string `json:"duck_token"`
	Silent    *bool   `json:"silent"`
}

func (a *App) settings(ask Settings) error {
	was := a.store.get()
	err := a.store.change(func(conf *Config) error {
		put(&conf.Address, ask.Address, strings.TrimSpace)
		put(&conf.Port, ask.Port, nil)
		put(&conf.Min, ask.Min, nil)
		put(&conf.Max, ask.Max, nil)
		put(&conf.Router, ask.Router, nil)
		put(&conf.LimitGB, ask.LimitGB, nil)
		put(&conf.Silent, ask.Silent, nil)
		put(&conf.DuckName, ask.DuckName, func(name string) string {
			return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".duckdns.org")
		})
		put(&conf.DuckToken, ask.DuckToken, strings.TrimSpace)
		if conf.DuckName == "" {
			conf.DuckToken = ""
		}
		if ip, err := netip.ParseAddr(conf.Address); err == nil && !ip.Unmap().Is4() {
			return Fault("bad_address")
		}
		return nil
	})
	if err != nil {
		return err
	}
	now := a.store.get()
	if a.node.running() && (now.Port != was.Port || now.Min != was.Min || now.Max != was.Max) {
		if err := a.node.restart(); err != nil {
			// Новый порт занят: остаёмся на прежнем, а не без сервера.
			_ = a.store.change(func(conf *Config) error {
				conf.Port, conf.Min, conf.Max = was.Port, was.Min, was.Max
				return nil
			})
			_ = a.node.start()
			return err
		}
	}
	if now.Address != was.Address || now.DuckName != was.DuckName || now.DuckToken != was.DuckToken {
		// Забываем адрес, чтобы узнать его заново и рассказать новому имени.
		a.node.external.Store(nil)
	}
	a.node.refresh()
	if a.node.running() {
		a.node.check()
	}
	return nil
}

func put[T any](place *T, value *T, clean func(T) T) {
	if value == nil {
		return
	}
	if clean != nil {
		*place = clean(*value)
		return
	}
	*place = *value
}

// watchVersion раз в сутки узнаёт на GitHub, нет ли версии новее. Сама программа ничего не ставит.
func (a *App) watchVersion(done <-chan struct{}) {
	tick := time.NewTicker(24 * time.Hour)
	defer tick.Stop()
	for {
		if newest, err := newestVersion(); err == nil && newer(newest, version) {
			a.newest.Store(&newest)
		}
		select {
		case <-done:
			return
		case <-tick.C:
		}
	}
}
