package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Те же проверки, что supabase/tests/schema.mjs в P2Call: права, подмена отправителя, пределы.

type stand struct {
	t    *testing.T
	base *Base
	pass map[string]string // пропуска по логину
	id   map[string]string
}

func newStand(t *testing.T) *stand {
	base, err := openBase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.close)
	return &stand{t, base, map[string]string{}, map[string]string{}}
}

func (s *stand) user(login string) string {
	s.t.Helper()
	got, err := s.base.signUp("a", login+loginDomain, "correct horse "+login)
	if err != nil {
		s.t.Fatal(err)
	}
	s.pass[login], s.id[login] = got.(*granted).Access, got.(*granted).User["id"].(string)
	return s.id[login]
}

type args map[string]any

func (s *stand) try(login, name string, ask args) (any, error) {
	raw, _ := json.Marshal(ask)
	got, err := s.base.call(name, s.pass[login], raw)
	if err != nil {
		return nil, err
	}
	// Как увидит приложение.
	text, _ := json.Marshal(got)
	var plain any
	_ = json.Unmarshal(text, &plain)
	return plain, nil
}

func (s *stand) do(login, name string, ask args) any {
	s.t.Helper()
	got, err := s.try(login, name, ask)
	if err != nil {
		s.t.Fatalf("%s: %s: %v", login, name, err)
	}
	return got
}

func (s *stand) fails(login, name string, ask args, code string) {
	s.t.Helper()
	_, err := s.try(login, name, ask)
	var trouble *Trouble
	if !errors.As(err, &trouble) || code != "" && !strings.Contains(trouble.code+" "+trouble.text, code) {
		s.t.Fatalf("%s: %s %v: ждали отказ %q, вышло %v", login, name, ask, code, err)
	}
}

func keyOf(n byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{n}, 32)) }

func (s *stand) device(login string, n byte) string {
	s.t.Helper()
	return s.do(login, "register_device", args{"p_key": keyOf(n)}).(string)
}

func (s *stand) hall(login string) map[string]any {
	s.t.Helper()
	all := s.do(login, "my_servers", nil).([]any)
	if len(all) == 0 {
		return nil
	}
	return all[0].(map[string]any)
}

func TestBaseDevicesAndSignals(t *testing.T) {
	s := newStand(t)
	alice, bob := s.user("alice"), s.user("bob")
	da, db := s.device("alice", 1), s.device("bob", 2)
	if s.device("alice", 1) != da {
		t.Fatal("повтор даёт другой номер")
	}
	s.fails("bob", "register_device", args{"p_key": keyOf(1)}, "key_taken")
	s.fails("bob", "register_device", args{"p_key": "xx"}, "")
	if s.do("alice", "find_user", args{"p_login": "BOB "}).(map[string]any)["id"] != bob {
		t.Fatal("человек не нашёлся")
	}
	if s.do("alice", "find_user", args{"p_login": "nobody"}) != nil {
		t.Fatal("нашёлся лишний")
	}
	signal := func(from, to string, body any) args { return args{"p_from": from, "p_to": to, "p_body": body} }
	s.fails("alice", "signal", signal(db, da, args{}), "unknown_device")
	if s.do("alice", "signal", signal(da, db, args{"t": "offer"})) != true {
		t.Fatal("сигнал не ушёл")
	}
	s.fails("alice", "signal", signal(da, db, strings.Repeat("x", 300<<10)), "bad_request")
	s.do("bob", "set_blocked", args{"p_user": alice, "p_blocked": true})
	if s.do("alice", "signal", signal(da, db, args{})) != false {
		t.Fatal("заблокированный дозвонился")
	}
	for i := byte(10); i < 25; i++ {
		s.device("bob", i)
	}
	if n := len(s.do("bob", "my_devices", nil).([]any)); n != mostDevices {
		t.Fatalf("устройств %d", n)
	}
	if _, err := s.base.call("my_servers", "чужой пропуск", nil); err == nil {
		t.Fatal("без входа ответили")
	}
}

func TestBaseServersBelongToTheirOwners(t *testing.T) {
	s := newStand(t)
	alice, bob := s.user("alice"), s.user("bob")
	s.user("carol")
	id := s.do("alice", "create_server", args{"p_name": " Дом "})
	mine := s.hall("alice")
	if mine["name"] != "Дом" || len(mine["channels"].([]any)) != 2 || s.hall("bob") != nil {
		t.Fatalf("%v", mine)
	}
	invite, text := mine["invite"], mine["channels"].([]any)[0].(map[string]any)["id"]
	s.fails("bob", "join_server", args{"p_invite": "zzz"}, "bad_invite")
	if s.do("bob", "join_server", args{"p_invite": invite}) != id {
		t.Fatal("вошли не туда")
	}
	for name, ask := range map[string]args{
		"rename_server": {"p_server": id, "p_name": "x"}, "set_server_face": {"p_server": id, "p_face": strings.Repeat("a", 64)},
		"renew_invite": {"p_server": id}, "kick_member": {"p_server": id, "p_user": alice},
		"create_channel": {"p_server": id, "p_name": "x", "p_kind": "text"}, "delete_channel": {"p_channel": text},
		"rename_channel": {"p_channel": text, "p_name": "x"}, "delete_server": {"p_server": id},
	} {
		s.fails("bob", name, ask, "owner_only")
	}
	s.fails("alice", "leave_server", args{"p_server": id}, "owner_stays")
	s.fails("alice", "kick_member", args{"p_server": id, "p_user": alice}, "owner_stays")

	// Слушать можно только своё, а после исключения — ничего.
	may := s.base.mayListen
	topic := "server:" + id.(string)
	if !may(alice, "user:"+alice) || may(alice, "user:"+bob) || !may(bob, topic) || may(s.id["carol"], topic) || may(alice, "anything") {
		t.Fatal("слышно лишнее")
	}
	s.do("alice", "kick_member", args{"p_server": id, "p_user": bob})
	fresh := s.hall("alice")
	if s.hall("bob") != nil || fresh["room"] == nil || !may(alice, topic+":"+fresh["room"].(string)) || may(alice, topic) || may(bob, topic+":"+fresh["room"].(string)) {
		t.Fatal("исключённый ещё слышит")
	}
	s.fails("bob", "join_server", args{"p_invite": invite}, "bad_invite")
	s.do("alice", "delete_account", nil)
	if len(s.base.halls)+len(s.base.logins) != 2 {
		t.Fatal("после удаления что-то осталось")
	}
}

func TestBaseNotebookGoesByVersions(t *testing.T) {
	s := newStand(t)
	s.user("alice")
	write := func(from, version int) any {
		return s.do("alice", "set_notebook", args{"p_from": from, "p_version": version, "p_sealed": "YWJj"})
	}
	if write(0, 1) != true || write(0, 1) != false || write(5, 6) != false || write(1, 2) != true {
		t.Fatal("версии перепутались")
	}
	s.fails("alice", "my_contacts", nil, "notebook")
	s.fails("alice", "set_notebook", args{"p_from": 2, "p_version": 3, "p_sealed": "друзья"}, "")
}

func TestBaseHelpersStayNameless(t *testing.T) {
	s := newStand(t)
	secrets := []string{s.user("alice"), s.user("bob"), "alice", "bob"}
	da, db := s.device("alice", 1), s.device("bob", 2)
	first := s.do("alice", "join_relays", args{"p_device": da, "p_key": keyOf(101)}).(map[string]any)
	if away := s.do("bob", "join_relays", args{"p_device": db, "p_key": keyOf(102)}).(map[string]any); len(away["others"].([]any)) != 0 {
		t.Fatal("предложили того, кто закрыл приложение")
	}
	s.base.hub.all[&listener{user: secrets[0], out: make(chan []byte, 1)}] = true
	second := s.do("bob", "join_relays", args{"p_device": db, "p_key": keyOf(102)}).(map[string]any)
	if len(first["others"].([]any)) != 0 || len(second["others"].([]any)) != 1 {
		t.Fatalf("%v %v", first, second)
	}
	said, _ := json.Marshal(second)
	for _, secret := range append(secrets, da, db) {
		if bytes.Contains(said, []byte(secret)) {
			t.Fatal("помощника назвали")
		}
	}
	s.fails("bob", "join_relays", args{"p_device": da, "p_key": keyOf(103)}, "unknown_device")
	s.fails("bob", "join_relays", args{"p_device": db, "p_key": keyOf(2)}, "bad_request")
}

func TestBasePasswordsAndSessions(t *testing.T) {
	s := newStand(t)
	id := s.user("alice")
	mail := "alice" + loginDomain
	for _, bad := range []string{"someone@example.com", "x" + loginDomain, "с" + loginDomain} {
		if _, err := s.base.signUp("a", bad, "correct horse"); err == nil {
			t.Fatalf("пустили %q", bad)
		}
	}
	if _, err := s.base.signUp("a", mail, "another password"); err == nil {
		t.Fatal("логин заняли второй раз")
	}
	if _, err := s.base.signIn("a", mail, "wrong password"); err != badLogin {
		t.Fatalf("неверный пароль: %v", err)
	}
	got, err := s.base.signIn("a", mail, "correct horse alice")
	if err != nil {
		t.Fatal(err)
	}
	entry := got.(*granted)
	// Ответ мог потеряться: прежний ключ продления ещё годится, а совсем старый — нет.
	for range 2 {
		if got, err = s.base.refresh("a", entry.Refresh); err != nil {
			t.Fatal(err)
		}
	}
	next, err := s.base.refresh("a", got.(*granted).Refresh)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.base.refresh("a", next.(*granted).Refresh); err != nil {
		t.Fatal(err)
	}
	if _, err := s.base.refresh("a", entry.Refresh); err == nil {
		t.Fatal("давний ключ ещё действует")
	}
	// Временный пароль, и всё прежнее закрыто.
	fresh, err := s.base.resetPassword(id, "p2call-place")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.base.call("me", s.pass["alice"], nil); err == nil {
		t.Fatal("прежний вход жив")
	}
	if _, err := s.base.signIn("a", mail, "correct horse alice"); err == nil {
		t.Fatal("прежний пароль жив")
	}
	if _, err := s.base.signIn("a", mail, secretOf(fresh, "p2call-place", "alice")); err != nil {
		t.Fatal(err)
	}
	s.base.open = func() bool { return false }
	if _, err := s.base.signUp("a", "late"+loginDomain, "correct horse"); err == nil {
		t.Fatal("база закрыта, а человек вошёл")
	}
	// Перебор останавливается.
	for range 12 {
		_, err = s.base.signIn("a", mail, "wrong password")
	}
	if err == badLogin {
		t.Fatal("перебирать можно сколько угодно")
	}
}

// То же число стоит в crates/crypto/src/backup.rs: временный пароль должен открыться в P2Call.
func TestBaseHidesPasswordsLikeP2Call(t *testing.T) {
	if got := secretOf("верный пароль", "p2call-abc", "alice"); got != "P2c-1.cDVy5WDJ96HIqC//0Mdp/PmsbPysQ9mUiKQ7JLtVm9E=" {
		t.Fatal(got)
	}
}

func TestBaseRemembersAndKeepsNoSecrets(t *testing.T) {
	dir := t.TempDir()
	first, err := openKeeper(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := first.base.signUp("a", "alice"+loginDomain, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	entry, print, key := got.(*granted), first.print, first.base.Key
	if _, err := first.base.call("create_server", entry.Access, []byte(`{"p_name":"Дом"}`)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { first.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("база не закрывается")
	}
	data, err := os.ReadFile(filepath.Join(dir, "base.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"correct horse", entry.Access, entry.Refresh} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("на диске лежит секрет")
		}
	}
	again, err := openKeeper(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	if again.print != print || again.base.Key != key || len(again.base.halls) != 1 {
		t.Fatal("база себя не узнала")
	}
	if _, err := again.base.call("me", entry.Access, nil); err != nil {
		t.Fatal("после перезапуска пропуск не узнали:", err)
	}
	for _, bad := range []string{entry.Access + "0", "x" + entry.Access, strings.Replace(entry.Access, ".", "..", 1), "...", ""} {
		if _, err := again.base.call("me", bad, nil); err == nil {
			t.Fatal("приняли поддельный пропуск", bad)
		}
	}
	if _, err := again.base.refresh("a", entry.Refresh); err != nil {
		t.Fatal(err)
	}
}

// До базы доходят только те, у кого есть её код: ни обычная ссылка, ни гостевой пропуск не годятся.
func TestBaseDoorOpensOnlyWithItsCode(t *testing.T) {
	node := testNode(t)
	other := node.store.get().Links[0]
	link, err := newLink("")
	if err != nil {
		t.Fatal(err)
	}
	link.Base = true
	if err := node.store.change(func(c *Config) error { c.Links = append(c.Links, link); return nil }); err != nil {
		t.Fatal(err)
	}
	door := &burrow{inbox: make(chan parcel, 8), done: make(chan struct{})}
	node.carry(door)
	knock := func(link Link) bool {
		client := newAirClient(t, node)
		client.say(passed(client.road(link, token{}), 7, []byte{baseMark, 1, 2, 3}))
		select {
		case one := <-door.inbox:
			return len(one.data) == 3
		case <-time.After(300 * time.Millisecond):
			return false
		}
	}
	if !knock(link) {
		t.Fatal("с кодом не пустили")
	}
	if knock(other) {
		t.Fatal("пустили по обычной ссылке")
	}
	if knock(guestOf(&link, time.Now().Unix()/86400)) {
		t.Fatal("пустили по гостевому пропуску")
	}
	node.carry(nil)
	if knock(link) {
		t.Fatal("база выключена, а пакеты идут")
	}
}

// Кто нарочно вводит неверный пароль, закрывает вход себе, а не хозяину логина.
func TestBaseStrangerCannotLockSomeoneOut(t *testing.T) {
	s := newStand(t)
	s.user("alice")
	mail, right := "alice"+loginDomain, "correct horse alice"
	enter := func(from, password string) error { _, err := s.base.signIn(from, mail, password); return err }
	refused := func(err error) bool {
		var trouble *Trouble
		return errors.As(err, &trouble) && trouble.text == "too_fast"
	}
	// Удачные входы пределов не тратят.
	for range mostMistakes + 5 {
		if err := enter("home", right); err != nil {
			t.Fatal(err)
		}
	}
	for range mostMistakes {
		if err := enter("evil", "wrong password"); err != badLogin {
			t.Fatal(err)
		}
	}
	if !refused(enter("evil", right)) {
		t.Fatal("перебирать можно сколько угодно")
	}
	for _, from := range []string{"home", "new place"} {
		if err := enter(from, right); err != nil {
			t.Fatalf("%s: чужие ошибки закрыли вход: %v", from, err)
		}
	}
	// Отказы не копятся на общем счёте логина.
	for range 50 {
		_ = enter("evil", "wrong password")
	}
	if used := s.base.spent["/login:alice"].used; used != mostMistakes {
		t.Fatalf("на счёте логина %d", used)
	}
	// Перебор со многих адресов упирается в общий предел, а с знакомого адреса войти всё равно можно.
	s.base.spent["/login:alice"].used = mostEverywhere
	if !refused(enter("one more", right)) {
		t.Fatal("общего предела нет")
	}
	if err := enter("home", right); err != nil {
		t.Fatal(err)
	}
	// Предел источника действует на все логины вместе.
	s.base.spent["/mistakes@evil2"] = &spending{time.Now(), mostHourly}
	if !refused(enter("evil2", right)) {
		t.Fatal("источник перебирает разные логины")
	}
}

// Много попыток сразу не проскакивают мимо счёта.
func TestBaseCountsParallelTries(t *testing.T) {
	s := newStand(t)
	s.user("alice")
	results := make(chan error, 40)
	for range 40 {
		go func() { _, err := s.base.signIn("evil", "alice"+loginDomain, "wrong password"); results <- err }()
	}
	guesses := 0
	for range 40 {
		if <-results == badLogin {
			guesses++
		}
	}
	if guesses != mostMistakes {
		t.Fatalf("проверено паролей: %d", guesses)
	}
}

func TestBaseSignUpsAreSharedFairly(t *testing.T) {
	s := newStand(t)
	s.base.spent["/signup@evil"] = &spending{time.Now(), 30}
	if _, err := s.base.signUp("evil", "one"+loginDomain, "correct horse"); err == nil {
		t.Fatal("источник заводит аккаунты без предела")
	}
	if s.base.spent["/signup"] != nil {
		t.Fatal("отказ потратил общий счёт")
	}
	if _, err := s.base.signUp("friend", "one"+loginDomain, "correct horse"); err != nil {
		t.Fatal(err)
	}
}

func TestBaseSource(t *testing.T) {
	for from, want := range map[string]string{
		"192.0.2.7:5000": "192.0.2.7", "[::ffff:192.0.2.7]:1": "192.0.2.7",
		"[2001:db8:1:2::3]:9": "2001:db8:1::/48", "[2001:db8:1:ff::4]:9": "2001:db8:1::/48", "": "",
	} {
		if got := source(&http.Request{RemoteAddr: from}); got != want {
			t.Fatalf("%q: %q", from, got)
		}
	}
}

// Упавший обработчик не подвешивает базу и ничего не оставляет наполовину.
func TestBaseSurvivesPanic(t *testing.T) {
	s := newStand(t)
	id := s.user("alice")
	told := ""
	s.base.tell = func(what string) { told = what }
	procedures["boom"] = func(c *caller, _ json.RawMessage) (any, error) {
		c.me.Name = "половина"
		c.touchAccount(c.me)
		c.later(func() { t.Error("новость о том, чего не было") })
		panic("boom")
	}
	defer delete(procedures, "boom")
	if _, err := s.base.call("boom", s.pass["alice"], nil); err == nil {
		t.Fatal("сбой выдали за успех")
	}
	if !strings.Contains(told, "boom") {
		t.Fatal("о сбое никто не узнал")
	}
	answered := make(chan any, 1)
	go func() { answered <- s.do("alice", "me", nil) }()
	select {
	case me := <-answered:
		if one := me.(map[string]any); one["id"] != id || one["name"] != "alice" {
			t.Fatalf("после сбоя: %v", me)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("база больше не отвечает")
	}
	s.user("bob")
}
