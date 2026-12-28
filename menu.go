package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// phone — разговор меню с работающим сервером: через ту же панель, что и браузер.
type phone struct {
	door Door
	lang string
}

func call(dir, lang string) (*phone, error) {
	door, err := readDoor(dir)
	if err != nil {
		return nil, Fault("not_running")
	}
	return &phone{door, lang}, nil
}

func (p *phone) ask(path string, body any) (State, error) {
	var state State
	method, data := http.MethodGet, []byte(nil)
	if body != nil {
		method = http.MethodPost
		data, _ = json.Marshal(body)
	}
	ask, err := http.NewRequest(method, "http://"+p.door.Address+path, bytes.NewReader(data))
	if err != nil {
		return state, err
	}
	ask.Header.Set("Authorization", "Bearer "+p.door.Token)
	got, err := (&http.Client{Timeout: 3 * time.Minute}).Do(ask)
	if err != nil {
		return state, Fault("not_running")
	}
	defer got.Body.Close()
	if got.StatusCode == http.StatusBadRequest {
		var fault struct{ Fault, More string }
		if json.NewDecoder(got.Body).Decode(&fault) == nil && fault.Fault != "failed" {
			return state, Fault(fault.Fault)
		}
		return state, errors.New(fault.More)
	}
	return state, json.NewDecoder(got.Body).Decode(&state)
}

func (p *phone) say(key string) string { return say(p.lang, key) }

func gigabytes(bytes uint64) string { return fmt.Sprintf("%.2f GB", float64(bytes)/1e9) }

// power — переключатель для терминала.
func power(dir string, on bool, args []string) error {
	p, err := call(dir, language(args))
	if err != nil {
		return err
	}
	if _, err := p.ask("/api/power", map[string]bool{"on": on}); err != nil {
		return err
	}
	fmt.Println(p.say(map[bool]string{true: "log_started", false: "log_stopped"}[on]))
	return nil
}

// status печатает всё главное одним экраном: работает ли сервер и что вставить в P2Call.
func status(dir string, args []string) error {
	p, err := call(dir, language(args))
	if err != nil {
		return err
	}
	var state State
	// Сразу после запуска сервер ещё узнаёт свой адрес.
	for range 40 {
		if state, err = p.ask("/api/state", nil); err == nil && (state.Check != nil || !state.Running) {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return err
	}
	p.show(os.Stdout, &state)
	return nil
}

// who печатает, кто сейчас подключён.
func who(dir string, args []string) error {
	p, err := call(dir, language(args))
	if err != nil {
		return err
	}
	state, err := p.ask("/api/state", nil)
	if err != nil {
		return err
	}
	p.guests(os.Stdout, &state)
	return nil
}

func (p *phone) guests(to io.Writer, state *State) {
	names := map[string]string{}
	for _, link := range state.Links {
		names[link.ID] = cmp.Or(link.Name, p.say("link_main"))
	}
	place := func(home bool) string { return p.say(map[bool]string{true: "from_home", false: "from_away"}[home]) }
	speed := func(mbit float64) string {
		if mbit == 0 {
			return ""
		}
		return fmt.Sprintf(" · %.1f Mbit/s", mbit)
	}
	ago := func(since time.Time) string {
		minutes := int(time.Since(since).Minutes())
		if minutes < 60 {
			return fmt.Sprintf("%d %s", minutes, p.say("minutes"))
		}
		return fmt.Sprintf("%d %s %d %s", minutes/60, p.say("hours"), minutes%60, p.say("minutes"))
	}
	fmt.Fprintf(to, "\n  %s\n", p.say("guests"))
	if len(state.Casts)+len(state.Calls) == 0 {
		fmt.Fprintf(to, "    %s\n", p.say("nobody"))
	}
	for _, one := range state.Casts {
		fmt.Fprintf(to, "    ▶ %s · %s · %s%s · %s\n", p.say("guest_cast"), names[one.Link], place(one.Home), speed(one.Mbit), ago(one.Since))
		for i, seat := range one.People {
			fmt.Fprintf(to, "        %s %d · %s · %s\n", p.say("guest_viewer"), i+1, place(seat.Home), ago(seat.Since))
		}
	}
	for _, one := range state.Calls {
		fmt.Fprintf(to, "    ● %s · %s · %s%s · %s\n", p.say("guest_call"), names[one.Link], place(one.Home), speed(one.Mbit), ago(one.Since))
	}
	fmt.Fprintf(to, "\n  %s\n\n", p.say("guests_note"))
}

func (p *phone) show(to io.Writer, state *State) {
	fmt.Fprintln(to)
	if !state.Running {
		fmt.Fprintln(to, "  ○", p.say("verdict_off"))
	} else if state.Check == nil {
		fmt.Fprintln(to, " ", p.say("verdict_wait"))
	} else {
		mark := "!"
		if state.Check.Verdict == "ok" || state.Check.Verdict == "p2p" {
			mark = "✓"
		}
		fmt.Fprintf(to, "  %s %s\n", mark, p.say("verdict_"+state.Check.Verdict))
		if hint := p.fill("hint_"+state.Check.Verdict, state); hint != "" {
			fmt.Fprintf(to, "    %s\n", hint)
		}
	}
	for _, one := range state.Casts {
		fmt.Fprintf(to, "  ▶ %s: %d · %.1f Mbit/s\n", p.say("cast"), one.Viewers, one.Mbit)
	}
	for _, link := range state.Links {
		name := link.Name
		if name == "" {
			name = p.say("link_main")
		}
		fmt.Fprintf(to, "\n  %s · %s\n", name, gigabytes(link.Month))
		if link.Link == "" {
			fmt.Fprintln(to, "   ", p.say("link_wait"))
			continue
		}
		fmt.Fprintln(to, "   ", link.Link)
	}
	fmt.Fprintf(to, "\n  %s\n  %s\n", p.say("link_one"), p.say("where_paste"))
	if base := state.Base; base != nil && base.On {
		fmt.Fprintf(to, "\n  %s · %s: %d\n    %s\n  %s\n", p.say("base_works"), p.say("accounts"), len(base.People), cmp.Or(base.Text, p.say("link_wait")), p.say("base_code_note"))
	}
	if state.Newest != "" {
		fmt.Fprintf(to, "  %s %s: p2call-media update\n", p.say("newer"), state.Newest)
	}
	fmt.Fprintln(to)
}

func (p *phone) fill(key string, state *State) string {
	text := p.say(key)
	if text == key {
		return ""
	}
	local := ""
	if state.Check != nil {
		local = state.Check.Local
	}
	return strings.NewReplacer("{port}", itoa(state.Port), "{min}", itoa(state.SpanMin), "{max}", itoa(state.SpanMax), "{local}", local).Replace(text)
}

// menu — настройка в терминале, для тех, кто зашёл по SSH.
func menu(dir string, args []string) error {
	p, err := call(dir, language(args))
	if err != nil {
		return err
	}
	keys := bufio.NewReader(os.Stdin)
	read := func(ask string) (string, bool) {
		fmt.Printf("%s: ", ask)
		text, err := keys.ReadString('\n')
		return strings.TrimSpace(text), err == nil
	}
	state, err := p.ask("/api/state", nil)
	for {
		var fault Fault
		switch {
		case errors.As(err, &fault):
			fmt.Printf("\n  ! %s\n", p.say(string(fault)))
			if fault == "not_running" {
				return nil
			}
		case err != nil:
			fmt.Printf("\n  ! %v\n", err)
		default:
			p.show(os.Stdout, &state)
		}
		for i, item := range []string{"menu_check", "menu_new", "menu_renew", "menu_drop", "menu_code", "menu_address", "menu_router", "menu_limit", "menu_log", "menu_power", "menu_guests", "menu_base"} {
			fmt.Printf("  %d. %s\n", i+1, p.say(item))
		}
		fmt.Printf("  0. %s\n\n", p.say("menu_exit"))
		choice, ok := read(p.say("menu_choose"))
		if !ok || choice == "0" || choice == "q" {
			return nil
		}
		var next State
		switch choice {
		case "1":
			fmt.Println(" ", p.say("checking"))
			next, err = p.ask("/api/check", struct{}{})
		case "2":
			name, _ := read(p.say("ask_name"))
			next, err = p.ask("/api/link/new", map[string]string{"name": name})
		case "3", "4", "5":
			link := p.pick(&state, read)
			if link == nil {
				err = nil
				continue
			}
			switch choice {
			case "3":
				next, err = p.ask("/api/link/renew", map[string]string{"id": link.ID})
			case "4":
				next, err = p.ask("/api/link/drop", map[string]string{"id": link.ID})
			default:
				printCode(link.Code)
				read(p.say("enter"))
				err = nil
				continue
			}
		case "6":
			address, _ := read(p.say("ask_address"))
			next, err = p.ask("/api/settings", map[string]string{"address": address})
		case "7":
			next, err = p.ask("/api/settings", map[string]bool{"router": !state.Router})
		case "8":
			text, _ := read(p.say("ask_limit"))
			limit := 0
			if _, bad := fmt.Sscan(text, &limit); bad != nil && text != "" {
				err = Fault("bad_limit")
				continue
			}
			next, err = p.ask("/api/settings", map[string]int{"limit_gb": limit})
		case "10":
			next, err = p.ask("/api/power", map[string]bool{"on": !state.Running})
		case "12":
			next, err = p.base(&state, read)
		case "11":
			if next, err = p.ask("/api/state", nil); err == nil {
				p.guests(os.Stdout, &next)
				read(p.say("enter"))
			}
		case "9":
			for _, entry := range state.Log {
				fmt.Printf("  %s  %s %s\n", entry.At.Local().Format("02.01 15:04"), p.say(entry.Key), entry.More)
			}
			read(p.say("enter"))
			next, err = p.ask("/api/state", nil)
		default:
			err = nil
			continue
		}
		if err == nil {
			state = next
		}
	}
}

// base — всё о базе данных. Выключенную сразу и включает: больше с ней делать нечего.
func (p *phone) base(state *State, read func(string) (string, bool)) (State, error) {
	if !state.Base.On {
		next, err := p.ask("/api/base/power", map[string]bool{"on": true})
		if err == nil {
			fmt.Printf("\n  %s\n", p.say("base_ready"))
		}
		return next, err
	}
	for _, one := range state.Base.People {
		fmt.Printf("    %s\n", one.Login)
	}
	for i, item := range []string{"code", "renew_code", "base_open", "menu_base_off"} {
		fmt.Printf("  %d. %s\n", i+1, p.say(item))
	}
	choice, _ := read(p.say("menu_choose"))
	switch choice {
	case "1":
		printCode(state.Base.Code)
		read(p.say("enter"))
	case "2":
		return p.ask("/api/base/renew", struct{}{})
	case "3":
		return p.ask("/api/base/settings", map[string]bool{"closed": !state.Base.Closed})
	case "4":
		return p.ask("/api/base/power", map[string]bool{"on": false})
	}
	return p.ask("/api/state", nil)
}

func (p *phone) pick(state *State, read func(string) (string, bool)) *LinkView {
	if len(state.Links) == 1 {
		return &state.Links[0]
	}
	for i, link := range state.Links {
		name := link.Name
		if name == "" {
			name = p.say("link_main")
		}
		fmt.Printf("  %d. %s\n", i+1, name)
	}
	text, _ := read(p.say("ask_which"))
	number := 0
	if _, err := fmt.Sscan(text, &number); err != nil || number < 1 || number > len(state.Links) {
		return nil
	}
	return &state.Links[number-1]
}

// printCode рисует QR-код половинками строк, чтобы он вышел квадратным.
func printCode(rows []string) {
	dark := func(y, x int) bool { return y >= 0 && y < len(rows) && x >= 0 && x < len(rows[y]) && rows[y][x] == '1' }
	for y := -2; y < len(rows)+2; y += 2 {
		line := "  "
		for x := -2; x < len(rows)+2; x++ {
			switch up, down := dark(y, x), dark(y+1, x); {
			case up && down:
				line += " "
			case up:
				line += "▄"
			case down:
				line += "▀"
			default:
				line += "█"
			}
		}
		fmt.Println(line)
	}
}
