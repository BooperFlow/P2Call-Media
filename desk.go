package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Desk — программа с окном: сервер на этом компьютере и помощник для остальных.
type Desk struct {
	app  *App
	mu   sync.Mutex
	list []Server
	job  *Job
	// Открытые дороги к панелям других серверов.
	roads map[string]*road
}

// Server — компьютер, на который уже заходили. Паролей от него мы не храним.
type Server struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user"`
	// Key — отпечаток, по которому узнаём, что это тот же самый компьютер.
	Key string `json:"key"`
}

// Job — то, что делается сейчас на другом компьютере.
type Job struct {
	Do    string   `json:"do"`
	Host  string   `json:"host"`
	Busy  bool     `json:"busy"`
	Lines []string `json:"lines"`
	Fault string   `json:"fault,omitempty"`
	More  string   `json:"more,omitempty"`
	// Key — отпечаток незнакомого компьютера: человек должен сказать, верить ли ему.
	Key  string `json:"key,omitempty"`
	Open string `json:"open,omitempty"`
}

type DeskView struct {
	Local     bool     `json:"local"`
	Autostart bool     `json:"autostart"`
	Servers   []Server `json:"servers"`
	Job       *Job     `json:"job,omitempty"`
	Windows   bool     `json:"windows"`
}

func newDesk(app *App) *Desk {
	d := &Desk{app: app, roads: map[string]*road{}}
	if data, err := readFile(d.file()); err == nil {
		_ = json.Unmarshal(data, &d.list)
	}
	return d
}

func (d *Desk) file() string { return filepath.Join(d.app.dir, "servers.json") }

func (d *Desk) view() *DeskView {
	d.mu.Lock()
	defer d.mu.Unlock()
	view := &DeskView{Local: d.app.store.get().Local, Autostart: autostart(), Windows: onWindows()}
	view.Servers = append([]Server{}, d.list...)
	if d.job != nil {
		job := *d.job
		job.Lines = append([]string{}, job.Lines...)
		view.Job = &job
	}
	return view
}

func (d *Desk) routes(api *http.ServeMux) {
	a := d.app
	api.HandleFunc("POST /api/desk/autostart", act(a, func(ask struct{ On bool }) error { return setAutostart(ask.On) }))
	api.HandleFunc("POST /api/desk/remote", act(a, d.remote))
	api.HandleFunc("POST /api/desk/done", act(a, func(struct{}) error { return d.done() }))
	api.HandleFunc("POST /api/desk/forget", act(a, func(ask struct{ Host string }) error { return d.forget(ask.Host) }))
	api.HandleFunc("POST /api/desk/quit", act(a, func(struct{}) error {
		// Сначала ответим странице, а потом закроемся.
		time.AfterFunc(300*time.Millisecond, a.quit)
		return nil
	}))
}

func (d *Desk) done() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.job != nil && !d.job.Busy {
		d.job = nil
	}
	return nil
}

func (d *Desk) forget(host string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if open := d.roads[host]; open != nil {
		open.close()
		delete(d.roads, host)
	}
	kept := d.list[:0]
	for _, one := range d.list {
		if one.Host != host {
			kept = append(kept, one)
		}
	}
	d.list = kept
	return d.save()
}

func (d *Desk) remember(server Server) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.list {
		if d.list[i].Host == server.Host {
			d.list[i] = server
			return d.save()
		}
	}
	d.list = append(d.list, server)
	sort.Slice(d.list, func(i, j int) bool { return d.list[i].Host < d.list[j].Host })
	return d.save()
}

func (d *Desk) save() error {
	data, err := json.MarshalIndent(d.list, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(d.file(), data)
}

func (d *Desk) known(host string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, one := range d.list {
		if one.Host == host {
			return one.Key
		}
	}
	return ""
}

func (d *Desk) tell(line string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.job != nil {
		d.job.Lines = append(d.job.Lines, line)
		if len(d.job.Lines) > 200 {
			d.job.Lines = d.job.Lines[len(d.job.Lines)-200:]
		}
	}
}
