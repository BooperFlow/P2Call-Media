package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestFirstStartMakesALink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	store, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	conf := store.get()
	if len(conf.Links) != 1 || len(conf.Links[0].Password) != 32 || conf.Port != defaultPort {
		t.Fatalf("странное начало: %+v", conf)
	}
	again, err := openStore(dir)
	if err != nil || again.get().Links[0].Password != conf.Links[0].Password {
		t.Fatal("после перезапуска ссылка другая", err)
	}
	// Пароли на диске видит только владелец.
	if info, _ := os.Stat(filepath.Join(dir, "config.json")); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatal("файл открыт для чужих:", info.Mode())
	}
}

func TestOldServerKeepsItsLogin(t *testing.T) {
	t.Setenv("P2CALL_MEDIA_LOGIN", "p2call:old_Password-1")
	store, _ := openStore(t.TempDir())
	if link := store.get().Links[0]; link.User != "p2call" || link.Password != "old_Password-1" {
		t.Fatalf("%+v", link)
	}
	t.Setenv("P2CALL_MEDIA_LOGIN", "p2call:с пробелом@")
	store, _ = openStore(t.TempDir())
	if link := store.get().Links[0]; link.User == "p2call" {
		t.Fatal("взяли негодный пароль")
	}
}

func TestBadChangeLeavesEverythingAsItWas(t *testing.T) {
	store, _ := openStore(t.TempDir())
	for name, edit := range map[string]func(*Config){
		"адрес":       func(c *Config) { c.Address = "http://x" },
		"порт":        func(c *Config) { c.Port = 80 },
		"порт внутри": func(c *Config) { c.Port = c.Min + 5 },
		"мало портов": func(c *Config) { c.Max = c.Min + 1 },
		"лимит":       func(c *Config) { c.LimitGB = -1 },
		"имя":         func(c *Config) { c.DuckName = "home" },
	} {
		if err := store.change(func(c *Config) error { edit(c); return nil }); err == nil {
			t.Error(name, "прошло")
		}
	}
	if conf := store.get(); conf.Address != "" || conf.Port != defaultPort || conf.Max != defaultMax || conf.DuckName != "" {
		t.Fatalf("осталось чужое: %+v", conf)
	}
}

func TestTrafficIsCountedByMonth(t *testing.T) {
	dir := t.TempDir()
	store, _ := openStore(dir)
	id := store.get().Links[0].ID
	_ = store.change(func(c *Config) error { c.LimitGB = 1; return nil })
	day := time.Date(2026, 5, 31, 12, 0, 0, 0, time.UTC)
	store.count(id, 999_999_999, day)
	if store.spent(day) {
		t.Fatal("лимит кончился раньше времени")
	}
	store.count(id, 1, day)
	if !store.spent(day) {
		t.Fatal("лимит не сработал")
	}
	if err := store.flush(); err != nil {
		t.Fatal(err)
	}
	store, _ = openStore(dir)
	if store.get().Links[0].Month != 1_000_000_000 {
		t.Fatal("счёт не записан")
	}
	if store.spent(day.AddDate(0, 0, 1)) {
		t.Fatal("с нового месяца счёт должен начаться заново")
	}
}
