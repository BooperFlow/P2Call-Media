// P2Call Media — медиасервер для P2Call, который ставится и настраивается в пару кликов.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/stun/v4"
	_ "golang.org/x/crypto/x509roots/fallback"
)

// version подставляет сборка.
var version = "0.0.0"

const project = "BooperFlow/P2Call-Media"

func itoa(number int) string { return strconv.Itoa(number) }

func main() {
	ownNames()
	args := os.Args[1:]
	verb := ""
	if len(args) > 0 {
		verb, args = args[0], args[1:]
	}
	var err error
	switch verb {
	case "serve":
		err = serve(dataDir(), false, nil)
	case "", "background":
		err = desktop(verb == "background")
	case "menu":
		err = menu(dataDir(), args)
	case "status":
		err = status(dataDir(), args)
	case "who":
		err = who(dataDir(), args)
	case "health":
		err = health(dataDir())
	case "panel":
		var door Door
		if door, err = readDoor(dataDir()); err == nil {
			err = json.NewEncoder(os.Stdout).Encode(door)
		}
	case "ports":
		// Для установщика: что открыть в экране системы.
		var store *Store
		if store, err = openStore(dataDir()); err == nil {
			conf := store.get()
			fmt.Println(conf.Port, conf.Min, conf.Max)
		}
	case "on", "off":
		err = power(dataDir(), verb == "on", args)
	case "allow-firewall":
		err = allowFirewall()
	case "version":
		fmt.Println(version)
	default:
		err = fmt.Errorf("unknown command %q", verb)
	}
	if err != nil {
		var fault Fault
		if errors.As(err, &fault) {
			fmt.Fprintln(os.Stderr, say(language(args), string(fault)))
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}

// ownNames учит находить адреса там, где системных настроек не видно: на Android их передаёт приложение.
func ownNames() {
	servers := strings.Fields(os.Getenv("P2CALL_MEDIA_DNS"))
	if len(servers) == 0 {
		return
	}
	// Молчит один — следующая попытка пойдёт к другому.
	var turn atomic.Uint32
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer
		server := servers[int(turn.Add(1)-1)%len(servers)]
		return dialer.DialContext(ctx, network, net.JoinHostPort(server, "53"))
	}}
}

func dataDir() string {
	if dir := os.Getenv("P2CALL_MEDIA_DIR"); dir != "" {
		return dir
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	return filepath.Join(base, "P2Call Media")
}

// serve работает, пока не попросят остановиться. ready вызывается, когда панель уже отвечает.
func serve(dir string, desk bool, ready func(*App)) error {
	store, err := openStore(dir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	events := &Log{}
	app := &App{dir: dir, store: store, log: events, node: newNode(store, events), quit: stop}
	app.node.private = os.Getenv("P2CALL_MEDIA_TEST") == "private"
	if desk {
		app.desk = newDesk(app)
	}
	listener, err := app.openPanel()
	if err != nil {
		return err
	}
	// Без базы сервер всё равно нужен: звонки идут и через него.
	_ = app.startBase()
	defer app.stopBase()
	app.startPost()
	defer app.stopPost()
	if app.wanted() {
		if err := app.node.start(); err != nil {
			if !desk {
				return err
			}
			events.add("log_failed", "")
		}
	}
	defer app.node.stop()
	web := &http.Server{Handler: app.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		wait, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = web.Shutdown(wait)
	}()
	go app.node.work(ctx.Done())
	go app.watchVersion(ctx.Done())
	go app.keepCopies(ctx.Done())
	if ready != nil {
		go ready(app)
	}
	if err := web.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// health спрашивает сервер так же, как это сделал бы P2Call.
func health(dir string) error {
	store, err := openStore(dir)
	if err != nil {
		return err
	}
	if store.get().Off {
		// Выключен нарочно: достаточно, что отвечает панель.
		p, err := call(dir, "en")
		if err == nil {
			_, err = p.ask("/api/state", nil)
		}
		return err
	}
	conn, err := net.Dial("udp4", "127.0.0.1:"+itoa(store.get().Port))
	if err != nil {
		return err
	}
	defer conn.Close()
	ask := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(ask.Raw); err != nil {
		return err
	}
	data := make([]byte, 1500)
	size, err := conn.Read(data)
	if err != nil {
		return err
	}
	text := &stun.Message{Raw: data[:size]}
	if err := text.Decode(); err != nil || text.TransactionID != ask.TransactionID {
		return errors.New("strange answer")
	}
	return nil
}

func newestVersion() (string, error) {
	got, err := (&http.Client{Timeout: 15 * time.Second}).Get("https://api.github.com/repos/" + project + "/releases/latest")
	if err != nil {
		return "", err
	}
	defer got.Body.Close()
	var page struct {
		Tag string `json:"tag_name"`
	}
	if got.StatusCode != http.StatusOK {
		return "", errors.New(got.Status)
	}
	if err := json.NewDecoder(got.Body).Decode(&page); err != nil {
		return "", err
	}
	return strings.TrimPrefix(page.Tag, "v"), nil
}

func newer(one, two string) bool {
	parts := func(text string) (list [3]int) {
		for i, part := range strings.SplitN(text, ".", 3) {
			list[i], _ = strconv.Atoi(part)
		}
		return
	}
	a, b := parts(one), parts(two)
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func onWindows() bool { return runtime.GOOS == "windows" }
