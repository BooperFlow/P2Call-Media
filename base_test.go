package main

import (
	"net/http"
	"os"
	"strconv"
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

// TestStrictBase — роль для tests/strict.sh и для crates/core/tests/home.rs: весь сервер с базой.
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
