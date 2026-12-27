package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func testApp(t *testing.T) *App {
	t.Helper()
	node := testNode(t)
	return &App{dir: t.TempDir(), store: node.store, log: node.log, node: node, token: "верный-ключ"}
}

func request(app *App, method, path, host, token, body string) *httptest.ResponseRecorder {
	ask := httptest.NewRequest(method, path, strings.NewReader(body))
	ask.Host = host
	if token != "" {
		ask.Header.Set("Authorization", "Bearer "+token)
	}
	got := httptest.NewRecorder()
	app.handler().ServeHTTP(got, ask)
	return got
}

func TestPanelLetsInOnlyTheOwner(t *testing.T) {
	app := testApp(t)
	const here = "127.0.0.1:47800"
	for _, one := range []struct {
		host, token string
		want        int
	}{
		{here, app.token, http.StatusOK},
		{"localhost:47800", app.token, http.StatusOK},
		{here, "", http.StatusUnauthorized},
		{here, "чужой", http.StatusUnauthorized},
		// Чужая страница, чьё имя вдруг стало вести на этот компьютер.
		{"evil.example:47800", app.token, http.StatusForbidden},
		{"192.168.1.5:47800", app.token, http.StatusForbidden},
	} {
		if got := request(app, "GET", "/api/state", one.host, one.token, ""); got.Code != one.want {
			t.Errorf("%s «%s»: %d вместо %d", one.host, one.token, got.Code, one.want)
		}
	}
	page := request(app, "GET", "/", here, "", "")
	if page.Code != http.StatusOK || !strings.Contains(page.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatal("страница без защиты:", page.Code, page.Header())
	}
	if link := app.store.get().Links[0]; strings.Contains(page.Body.String(), link.Password) {
		t.Fatal("пароль виден без входа")
	}
	if got := request(app, "GET", "/api/link/drop", here, app.token, ""); got.Code == http.StatusOK {
		t.Fatal("действие выполнилось от простого перехода по адресу")
	}
}

func TestPanelToken(t *testing.T) {
	app := testApp(t)
	listener, err := app.openPanel()
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
	if !strings.HasPrefix(app.address, "127.0.0.1:") {
		t.Fatal("панель слышна из сети:", app.address)
	}
	door, err := readDoor(app.dir)
	if err != nil || door.Token != app.token || len(door.Token) != 48 {
		t.Fatal(door, err)
	}
}

func TestDuckKeyStaysInside(t *testing.T) {
	app := testApp(t)
	const key = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if err := app.store.change(func(c *Config) error { c.DuckName, c.DuckToken = "home", key; return nil }); err != nil {
		t.Fatal(err)
	}
	got := request(app, "GET", "/api/state", "localhost:1", app.token, "")
	if strings.Contains(got.Body.String(), key) {
		t.Fatal("ключ duckdns ушёл на страницу")
	}
}

func TestLinksInThePanel(t *testing.T) {
	app := testApp(t)
	post := func(path, body string) (int, map[string]any) {
		got := request(app, "POST", path, "localhost:1", app.token, body)
		var page map[string]any
		_ = json.NewDecoder(got.Body).Decode(&page)
		return got.Code, page
	}
	if code, page := post("/api/link/new", `{"name":"Мама"}`); code != 200 || len(page["links"].([]any)) != 2 {
		t.Fatal(code, page)
	}
	if code, page := post("/api/link/new", `{"name":"`+strings.Repeat("я", 41)+`"}`); code != 400 || page["fault"] != "bad_name" {
		t.Fatal(code, page)
	}
	id := app.store.get().Links[1].ID
	if code, _ := post("/api/link/drop", `{"id":"`+id+`"}`); code != 200 {
		t.Fatal(code)
	}
	if code, page := post("/api/link/drop", `{"id":"`+id+`"}`); code != 400 || page["fault"] != "no_link" {
		t.Fatal(code, page)
	}
	if code, _ := post("/api/settings", strings.Repeat("[", 1<<17)); code != 400 {
		t.Fatal(code)
	}
}

// Слово есть на обоих языках, а лишних и забытых нет.
func TestWords(t *testing.T) {
	code := ""
	files, _ := filepath.Glob("*.go")
	for _, name := range append(files, "web/app.js") {
		if !strings.HasSuffix(name, "_test.go") {
			data, _ := os.ReadFile(name)
			code += string(data)
		}
	}
	russian := regexp.MustCompile(`[а-яё]`)
	for key, both := range texts {
		if both["ru"] == "" || both["en"] == "" || russian.MatchString(both["en"]) {
			t.Errorf("%s: %v", key, both)
		}
		built := strings.HasPrefix(key, "verdict_") || strings.HasPrefix(key, "hint_")
		if !built && !strings.Contains(code, `"`+key+`"`) {
			t.Errorf("%s нигде не используется", key)
		}
	}
	for _, found := range regexp.MustCompile(`(?:\bt\(|Fault\(|say\([a-z.L]+, |log\.add\(|events\.add\()"([a-z_]+)"`).FindAllStringSubmatch(code, -1) {
		if texts[found[1]] == nil {
			t.Errorf("нет слов для %s", found[1])
		}
	}
	for _, name := range []string{"ok", "off", "wait", "offline", "unknown", "name", "host", "cloud", "router", "router_refused", "provider", "p2p"} {
		if texts["verdict_"+name] == nil {
			t.Errorf("нет слов для verdict_%s", name)
		}
	}
}

func TestVersions(t *testing.T) {
	if !newer("1.10.0", "1.9.9") || newer("1.2.3", "1.2.3") || newer("0.9.0", "1.0.0") {
		t.Fatal("версии сравниваются неверно")
	}
}
