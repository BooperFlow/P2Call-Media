package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// farComputer — поддельный сервер SSH: понимает ровно те команды, которые ему шлёт программа.
type farComputer struct {
	mu        sync.Mutex
	signer    ssh.Signer
	installed bool
	script    string
	door      Door
	commands  []string
}

func newKey(t *testing.T) ssh.Signer {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func (f *farComputer) listen(t *testing.T) int {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conf := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
				if meta.User() == "user" && string(password) == "secret" {
					return nil, nil
				}
				return nil, errors.New("нет")
			}}
			f.mu.Lock()
			conf.AddHostKey(f.signer)
			f.mu.Unlock()
			go f.serve(conn, conf)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

func (f *farComputer) serve(conn net.Conn, conf *ssh.ServerConfig) {
	_, channels, asks, err := ssh.NewServerConn(conn, conf)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(asks)
	for one := range channels {
		if one.ChannelType() == "direct-tcpip" {
			channel, asks, _ := one.Accept()
			go ssh.DiscardRequests(asks)
			go func() {
				defer channel.Close()
				panel, err := net.Dial("tcp", f.door.Address)
				if err != nil {
					return
				}
				defer panel.Close()
				go io.Copy(panel, channel)
				_, _ = io.Copy(channel, panel)
			}()
			continue
		}
		channel, asks, _ := one.Accept()
		go func() {
			for ask := range asks {
				if ask.Type != "exec" {
					continue
				}
				_ = ask.Reply(true, nil)
				var command struct{ Text string }
				_ = ssh.Unmarshal(ask.Payload, &command)
				said, code := f.run(command.Text, channel)
				_, _ = io.WriteString(channel, said)
				_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
				channel.Close()
			}
		}()
	}
}

func (f *farComputer) run(command string, stdin io.Reader) (string, uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, command)
	switch {
	case command == "id -u":
		return "1000\n", 0
	case command == "sudo -n true":
		return "", 1
	case strings.HasPrefix(command, "sudo -S -p '' "):
		password := make([]byte, len("secret\n"))
		if _, err := io.ReadFull(stdin, password); err != nil || string(password) != "secret\n" {
			return "", 1
		}
	case strings.Contains(command, "mktemp"):
		script, _ := io.ReadAll(stdin)
		f.script = string(script)
		return "/tmp/tmp.abc\n", 0
	case command == "rm -f /tmp/tmp.abc":
		return "", 0
	default:
		return "", 127
	}
	switch {
	case strings.Contains(command, "command -v p2call-media"):
		if !f.installed {
			return "", 1
		}
	case strings.Contains(command, "sh /tmp/tmp.abc ru --quiet"):
		f.installed = true
		return "Ставим\nГотово\n", 0
	case strings.Contains(command, "p2call-media panel"):
		door, _ := json.Marshal(f.door)
		return string(door), 0
	}
	return "", 0
}

func TestServerIsInstalledOverSSH(t *testing.T) {
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "панель") }))
	defer panel.Close()
	far := &farComputer{signer: newKey(t), door: Door{strings.TrimPrefix(panel.URL, "http://"), "key"}}
	port := far.listen(t)
	script := filepath.Join(t.TempDir(), "install.sh")
	_ = os.WriteFile(script, []byte("установщик"), 0o600)
	t.Setenv("P2CALL_MEDIA_INSTALLER", script)
	app := &App{dir: t.TempDir()}
	desk := newDesk(app)
	ask := Remote{Do: "open", Host: "127.0.0.1", Port: port, User: "user", Password: "secret", Lang: "ru"}

	_, err := desk.visit(&ask)
	var stranger strangerFault
	if !errors.As(err, &stranger) || stranger.key != ssh.FingerprintSHA256(far.signer.PublicKey()) {
		t.Fatal("незнакомому компьютеру поверили без спроса:", err)
	}
	if len(far.commands) != 0 {
		t.Fatal("что-то выполнили до согласия:", far.commands)
	}
	ask.Trust = stranger.key
	ask.Password = "wrong"
	if _, err := desk.visit(&ask); err != Fault("wrong_login") {
		t.Fatal(err)
	}
	ask.Password = "secret"
	page, err := desk.visit(&ask)
	if err != nil {
		t.Fatal(err)
	}
	if far.script != "установщик" || !far.installed {
		t.Fatal("установщик не запустили")
	}
	got, err := http.Get(strings.TrimSuffix(page, "#key"))
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	if said, _ := io.ReadAll(got.Body); string(said) != "панель" {
		t.Fatal("панель через SSH не видна:", string(said))
	}
	saved, _ := os.ReadFile(desk.file())
	if !strings.Contains(string(saved), stranger.key) || strings.Contains(string(saved), "secret") {
		t.Fatal("записано не то:", string(saved))
	}
	for _, command := range far.commands {
		if strings.Contains(command, "secret") {
			t.Fatal("пароль виден в списке программ:", command)
		}
	}

	// Во второй раз не спрашиваем и не ставим заново, но подмену замечаем.
	ask.Trust = ""
	far.script = ""
	if _, err := desk.visit(&ask); err != nil || far.script != "" {
		t.Fatal(err, far.script)
	}
	far.mu.Lock()
	far.signer = newKey(t)
	far.mu.Unlock()
	if _, err := desk.visit(&ask); err != Fault("other_host") {
		t.Fatal("подмену не заметили:", err)
	}
	if err := desk.forget("127.0.0.1"); err != nil || len(desk.list) != 0 || len(desk.roads) != 0 {
		t.Fatal(err)
	}
}
