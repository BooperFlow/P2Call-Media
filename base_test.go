package main

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBaseServe — не проверка, а сама база по обычному HTTP: с ней говорят тесты P2Call.
func TestBaseServe(t *testing.T) {
	place := os.Getenv("P2CALL_BASE")
	if place == "" {
		t.Skip("нужна только для crates/core/tests/live.rs")
	}
	base, err := openBase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base.Key = "sb_publishable_test"
	t.Fatal(http.ListenAndServe(place, base.handler()))
}

// TestBaseAtHome — роль для tests/strict.sh: весь сервер с базой.
// Код подключения ложится в файл.
func TestBaseAtHome(t *testing.T) {
	file := os.Getenv("P2CALL_BASE_CODE")
	if file == "" {
		t.Skip("нужна только для тестов P2Call")
	}
	if os.Getenv("P2CALL_STRICT") != "" {
		beaconNodes = []string{"ws://9.9.9.1"}
		mirrors = []string{"9.9.9.1:3478", "9.9.9.2:19302"}
	} else {
		beaconNodes, mirrors = nil, nil
	}
	dir := t.TempDir()
	store, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.change(func(c *Config) error {
		c.BaseTitle = "Дом"
		if port, err := strconv.Atoi(os.Getenv("P2CALL_BASE_PORT")); err == nil {
			c.Port, c.Min, c.Max = port, port+1, port+150
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events := &Log{}
	app := &App{dir: dir, store: store, log: events, node: newNode(store, events)}
	app.node.private = os.Getenv("P2CALL_STRICT") == ""
	if err := app.basePower(true); err != nil {
		t.Fatal(err)
	}
	go app.node.work(nil)
	for app.baseView().Text == "" || os.Getenv("P2CALL_STRICT") != "" && app.node.external.Load() == nil {
		time.Sleep(200 * time.Millisecond)
	}
	if err := os.WriteFile(file, []byte(app.baseView().Text), 0o600); err != nil {
		t.Fatal(err)
	}
	// Пока файл на месте, база работает.
	for {
		time.Sleep(time.Second)
		if _, err := os.Stat(file); err != nil {
			return
		}
	}
}

func homeApp(t *testing.T) *App {
	dir := t.TempDir()
	store, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	link, err := newLink("")
	if err != nil {
		t.Fatal(err)
	}
	free, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	port := free.LocalAddr().(*net.UDPAddr).Port
	free.Close()
	link.Base = true
	if err := store.change(func(c *Config) error {
		c.Off, c.Base, c.Links = true, true, append(c.Links, link)
		c.Port, c.Min, c.Max = port, 23000, 23099
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events := &Log{}
	app := &App{dir: dir, store: store, log: events, node: newNode(store, events)}
	app.node.private = true
	if err := app.startBase(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.stopBase)
	return app
}

// Копия ложится в папку каждый день, старые уходят, чужое остаётся, а открывается всё только паролем.
func TestBaseCopiesItselfDaily(t *testing.T) {
	app, folder := homeApp(t), t.TempDir()
	if _, err := app.keeper.base.signUp("a", "alice"+loginDomain, "correct horse"); err != nil {
		t.Fatal(err)
	}
	set := func(place, password string) error {
		return app.setAuto(struct{ Place, Password string }{place, password})
	}
	for _, bad := range [][2]string{{"copies", "correct horse"}, {folder, "short"}, {filepath.Join(folder, "нет"), "correct horse"}} {
		if set(bad[0], bad[1]) == nil || app.store.get().Auto != nil {
			t.Fatalf("приняли %q", bad)
		}
	}
	alien := filepath.Join(folder, "p2call-base-00000000-2020-01-01.p2c")
	if err := os.WriteFile(alien, []byte("чужая"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := set(folder, "пароль копии"); err != nil {
		t.Fatal(err)
	}
	ours := func() []string {
		all, err := filepath.Glob(filepath.Join(folder, copyPrefix(app.keeper)+"*.p2c"))
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	if len(ours()) != 1 || app.baseView().Copied == "" {
		t.Fatal("первой копии нет")
	}
	now := time.Now()
	app.copyDaily(now.Add(time.Hour))
	for day := 1; day <= 9; day++ {
		app.copyDaily(now.Add(time.Duration(day) * 24 * time.Hour))
	}
	if left := ours(); len(left) != copyKeeps || !strings.Contains(left[6], now.Add(9*24*time.Hour).Format("2006-01-02")) {
		t.Fatalf("осталось: %v", left)
	}
	if _, err := os.Stat(alien); err != nil {
		t.Fatal("удалили чужую копию")
	}
	if rest, _ := filepath.Glob(filepath.Join(folder, ".p2call-*")); len(rest) > 0 {
		t.Fatal("остались недописанные файлы")
	}
	sealed, err := os.ReadFile(ours()[0])
	if err != nil {
		t.Fatal(err)
	}
	conf, err := os.ReadFile(filepath.Join(app.dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("alice")) || bytes.Contains(conf, []byte("пароль копии")) || bytes.Contains(conf, []byte("AGE-SECRET-KEY")) {
		t.Fatal("тайное лежит открыто")
	}
	// Новое устройство: хватает файла и пароля.
	other := homeApp(t)
	open := func(data []byte, password string) error {
		from, err := unseal(bytes.NewReader(data), password)
		if err != nil {
			return err
		}
		return other.restoreBase(from)
	}
	broken := slices.Clone(sealed)
	broken[len(broken)-20] ^= 1
	for _, bad := range []struct {
		data     []byte
		password string
		why      Fault
	}{
		{sealed, "", "copy_password"}, {sealed, "не тот пароль", "copy_password_wrong"}, {broken, "пароль копии", "copy_bad"},
		{sealed[:len(sealed)/2], "пароль копии", "copy_bad"}, {sealed[:len(copyMark)+1], "пароль копии", "copy_bad"},
	} {
		if err := open(bad.data, bad.password); err != bad.why {
			t.Fatalf("ждали %s, вышло %v", bad.why, err)
		}
	}
	if err := open(sealed, "пароль копии"); err != nil {
		t.Fatal(err)
	}
	other.node.stop()
	if other.keeper.base.logins["alice"] == nil || other.keeper.print != app.keeper.print {
		t.Fatal("база вернулась не вся")
	}
	// Диск вынули: об этом видно, а папка сама не появляется.
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	app.copyDaily(now.Add(20 * 24 * time.Hour))
	if app.baseView().Auto.Fault == "" {
		t.Fatal("о неудаче не видно")
	}
	if _, err := os.Stat(folder); err == nil {
		t.Fatal("папка появилась сама")
	}
}
