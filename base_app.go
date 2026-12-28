package main

import (
	"net/http"
	"slices"
	"sync/atomic"
)

// Включение базы и всё, что её владелец делает на панели.

type BaseView struct {
	On     bool          `json:"on"`
	Title  string        `json:"title"`
	Closed bool          `json:"closed"`
	Text   string        `json:"text,omitempty"` // код подключения
	Code   []string      `json:"code,omitempty"`
	People []AccountView `json:"people"`
	Copied string        `json:"copied,omitempty"` // когда владелец сохранил копию
	Auto   *AutoView     `json:"auto,omitempty"`
}

// openBase открывает базу, если её включили. Работает она, пока работает и сам сервер.
func (a *App) startBase() error {
	a.keeping.Lock()
	defer a.keeping.Unlock()
	if a.keeper != nil || !a.store.get().Base {
		return nil
	}
	keeper, err := openKeeper(a.dir)
	if err != nil {
		a.log.add("log_base_failed", err.Error())
		return Fault("base_failed")
	}
	keeper.base.open = func() bool { return !a.store.get().BaseClosed }
	keeper.base.ice = a.baseIce
	keeper.base.tell = func(what string) { a.log.add("failed", what) }
	if err := a.noteCard(keeper.base); err != nil {
		a.log.add("failed", err.Error())
	}
	a.keeper = keeper
	a.node.carry(keeper.burrow)
	a.log.add("log_base_on", "")
	return nil
}

func (a *App) stopBase() {
	a.keeping.Lock()
	defer a.keeping.Unlock()
	if a.keeper == nil {
		return
	}
	a.node.carry(nil)
	a.keeper.close()
	a.keeper = nil
	a.log.add("log_base_off", "")
}

func (a *App) baseLink() *Link {
	conf := a.store.get()
	for i := range conf.Links {
		if conf.Links[i].Base {
			return &conf.Links[i]
		}
	}
	return nil
}

// baseIce назначает всей базе медиасервер: это мы сами.
func (a *App) baseIce() []any {
	link, host := a.baseLink(), a.linkHost()
	if link == nil || host == "" {
		return []any{}
	}
	return []any{map[string]any{"host": host + ":" + itoa(a.store.get().Port), "username": link.User, "password": link.Password}}
}

// basePower включает базу. Сервер, если он был выключен, включается вместе с ней: всё в одно нажатие.
func (a *App) basePower(on bool) error {
	if !on {
		a.stopBase()
		return a.store.change(func(conf *Config) error { conf.Base = false; return nil })
	}
	link, err := newLink("")
	if err != nil {
		return err
	}
	link.Base = true
	if err := a.store.change(func(conf *Config) error {
		conf.Base = true
		if !slices.ContainsFunc(conf.Links, func(one Link) bool { return one.Base }) {
			conf.Links = append(conf.Links, link)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := a.startBase(); err != nil {
		_ = a.store.change(func(conf *Config) error { conf.Base = false; return nil })
		return err
	}
	if !a.node.running() {
		return a.power(true)
	}
	return nil
}

func (a *App) baseSettings(ask struct {
	Title  *string
	Closed *bool
}) error {
	return a.store.change(func(conf *Config) error {
		if ask.Title != nil {
			title, err := cleanName(*ask.Title)
			if err != nil {
				return err
			}
			conf.BaseTitle = title
		}
		put(&conf.BaseClosed, ask.Closed, nil)
		return nil
	})
}

// renewBase выдаёт новый код. По прежнему войти уже нельзя, а аккаунты остаются.
func (a *App) renewBase() error {
	link := a.baseLink()
	if link == nil {
		return Fault("no_link")
	}
	return a.renewLink(link.ID)
}

func (a *App) running() (*Keeper, error) {
	a.keeping.Lock()
	defer a.keeping.Unlock()
	if a.keeper == nil {
		return nil, Fault("base_is_off")
	}
	return a.keeper, nil
}

func (a *App) baseRemove(ask struct{ ID string }) error {
	keeper, err := a.running()
	if err != nil {
		return err
	}
	return keeper.base.removePerson(ask.ID)
}

func (a *App) baseReset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	keeper, err := a.running()
	password := ""
	if err == nil {
		password, err = keeper.base.resetPassword(id, placeOf(keeper.print))
	}
	reply(w, map[string]string{"password": password}, err)
}

func (a *App) baseView() *BaseView {
	conf := a.store.get()
	view := &BaseView{On: conf.Base, Title: conf.BaseTitle, Closed: conf.BaseClosed, People: []AccountView{}}
	a.keeping.Lock()
	keeper := a.keeper
	a.keeping.Unlock()
	link, host := a.baseLink(), a.linkHost()
	if keeper == nil || link == nil {
		return view
	}
	view.People, view.Copied = keeper.base.people(), string(keeper.base.about("copied"))
	view.Auto = a.autoView(&conf)
	if host != "" {
		view.Text = baseCode(link, host, conf.Port, keeper.base.Key, keeper.print, conf.BaseTitle)
		view.Code = drawCode(view.Text)
	}
	return view
}

func (a *App) baseRoutes(api *http.ServeMux) {
	api.HandleFunc("POST /api/base/power", act(a, func(ask struct{ On bool }) error { return a.basePower(ask.On) }))
	api.HandleFunc("POST /api/base/settings", act(a, a.baseSettings))
	api.HandleFunc("POST /api/base/renew", act(a, func(struct{}) error { return a.renewBase() }))
	api.HandleFunc("POST /api/base/remove", act(a, a.baseRemove))
	api.HandleFunc("GET /api/base/copy", a.baseCopy)
	api.HandleFunc("POST /api/base/copied", act(a, func(struct{}) error { return a.baseCopied() }))
	api.HandleFunc("POST /api/base/reset/{id}", a.baseReset)
}

// carry пускает на дорогу пакеты базы; nil — больше не пускает.
func (n *Node) carry(base *burrow) { n.attach(&n.base, base) }

func (n *Node) attach(place *atomic.Pointer[burrow], door *burrow) {
	n.mu.Lock()
	defer n.mu.Unlock()
	place.Store(door)
	if door != nil && n.front != nil {
		door.roads.Store(n.front.roads)
	}
}

// startPost открывает почту групп. Без неё сервер тоже полезен, поэтому ошибка — только строка в журнале.
func (a *App) startPost() {
	post, err := openPost(a.dir, a.node)
	if err != nil {
		a.log.add("failed", err.Error())
		return
	}
	a.post = post
}

func (a *App) stopPost() {
	if a.post != nil {
		a.post.close()
	}
}
