package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

func TestGuestComesByAPass(t *testing.T) {
	// То же число проверяет и P2Call: guest_login в crates/cast.
	known := guestOf(&Link{User: "p2call", Password: "test-password"}, 20000)
	if known.User != "p2call~20000" || known.Password != "40f68c11394f95674d0262ee1db1081c" {
		t.Fatal(known.User, known.Password)
	}

	node := testNode(t)
	link := node.store.get().Links[0]
	today := time.Now().Unix() / 86400
	guest := guestOf(&link, today)
	if _, err := enter(t, node, guest.User, guest.Password); err != nil {
		t.Fatal("по пропуску не пустили:", err)
	}
	client := newAirClient(t, node)
	client.road(guest, token{})
	for _, day := range []int64{today - 3, today + 3} {
		if old := guestOf(&link, day); func() bool { _, ok := node.store.login(old.User); return ok }() {
			t.Fatal("пропуск на другой день подошёл:", day-today)
		}
	}
	for _, user := range []string{link.User + "~", "~", link.User + "~x", guest.User + "~" + itoa(int(today)), "нет~" + itoa(int(today))} {
		if _, ok := node.store.login(user); ok {
			t.Fatal("подошёл странный логин:", user)
		}
	}

	// Свои стримы гость не раздаёт.
	client.say(signedOpen(client.cookie(), [16]byte{7}, guest.User, guest.Password))
	if got := client.next(airRefused, time.Second); len(got) != 9 || got[8] != refusedLogin {
		t.Fatal("гость раздаёт стрим:", got)
	}
	// Пропуск не пережил смену пароля.
	if err := node.store.change(func(c *Config) error {
		c.Links[0].Password = strings.Repeat("n", 24)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if now, ok := node.store.login(guest.User); ok && now.Password == guest.Password {
		t.Fatal("ссылку сменили, а пропуск действует")
	}
}

func TestSilentSeatsAreReused(t *testing.T) {
	node := testNode(t)
	// Столько портов, сколько нужно двоим, в настройках не задать.
	node.store.mu.Lock()
	node.store.conf.Max = node.store.conf.Min + 1
	node.store.mu.Unlock()
	link := node.store.get().Links[0]
	first, err := enter(t, node, link.User, link.Password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enter(t, node, link.User, link.Password); err != nil {
		t.Fatal(err)
	}
	if _, err := enter(t, node, link.User, link.Password); err == nil {
		t.Fatal("заняли место того, кто ещё говорит")
	}
	port := first.LocalAddr().(*net.UDPAddr).Port
	for _, one := range node.all() {
		if one.port == port {
			one.last.Store(time.Now().Add(-2 * seatQuiet).UnixNano())
		}
	}
	last, err := enter(t, node, link.User, link.Password)
	if err != nil || last.LocalAddr().(*net.UDPAddr).Port != port {
		t.Fatal("место замолчавшего не освободилось:", err)
	}
}
