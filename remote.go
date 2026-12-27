package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

// Remote — просьба зайти на другой компьютер. Пароль живёт только до конца этого захода.
type Remote struct {
	Do         string `json:"do"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Password   string `json:"password"`
	Key        string `json:"key"`
	Passphrase string `json:"passphrase"`
	// Trust — отпечаток незнакомого компьютера, с которым человек согласился.
	Trust string `json:"trust"`
	Lang  string `json:"lang"`
}

var remoteUser = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@\\-]{0,63}$`)

func (d *Desk) remote(ask Remote) error {
	ask.Host = strings.TrimSpace(ask.Host)
	ask.User = strings.TrimSpace(ask.User)
	if ask.Port == 0 {
		ask.Port = 22
	}
	if net.ParseIP(ask.Host) == nil && !hostName.MatchString(ask.Host) {
		return Fault("bad_address")
	}
	if ask.Port < 1 || ask.Port > 65535 || !remoteUser.MatchString(ask.User) || ask.Password == "" && ask.Key == "" {
		return Fault("bad_login")
	}
	if ask.Do != "open" && ask.Do != "update" && ask.Do != "remove" {
		return Fault("bad_login")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.job != nil && d.job.Busy {
		return Fault("busy")
	}
	d.job = &Job{Do: ask.Do, Host: ask.Host, Busy: true, Lines: []string{}}
	go func() {
		open, err := d.visit(&ask)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.job.Busy, d.job.Open = false, open
		var stranger strangerFault
		var fault Fault
		switch {
		case err == nil:
		case errors.As(err, &stranger):
			d.job.Key = stranger.key
		case errors.As(err, &fault):
			d.job.Fault = string(fault)
		default:
			d.job.Fault, d.job.More = "failed", err.Error()
		}
	}()
	return nil
}

// strangerFault — на этом компьютере мы впервые.
type strangerFault struct{ key string }

func (s strangerFault) Error() string { return "unknown host key " + s.key }

func (d *Desk) enter(ask *Remote) (*ssh.Client, error) {
	var ways []ssh.AuthMethod
	if ask.Key != "" {
		var signer ssh.Signer
		var err error
		if ask.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(ask.Key), []byte(ask.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(ask.Key))
		}
		if err != nil {
			return nil, Fault("bad_key")
		}
		ways = append(ways, ssh.PublicKeys(signer))
	}
	if ask.Password != "" {
		ways = append(ways, ssh.Password(ask.Password), ssh.KeyboardInteractive(
			func(_, _ string, questions []string, _ []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range answers {
					answers[i] = ask.Password
				}
				return answers, nil
			}))
	}
	key := ""
	var refused error
	client, err := ssh.Dial("tcp", net.JoinHostPort(ask.Host, itoa(ask.Port)), &ssh.ClientConfig{
		User: ask.User, Auth: ways, Timeout: 15 * time.Second,
		// Пароль уходит только после этой проверки.
		HostKeyCallback: func(_ string, _ net.Addr, public ssh.PublicKey) error {
			key = ssh.FingerprintSHA256(public)
			switch known := d.known(ask.Host); {
			case known == key || known == "" && ask.Trust == key:
				return nil
			case known != "":
				refused = Fault("other_host")
			default:
				refused = strangerFault{key}
			}
			return refused
		},
	})
	switch {
	case refused != nil:
		return nil, refused
	case err != nil && strings.Contains(err.Error(), "unable to authenticate"):
		return nil, Fault("wrong_login")
	case err != nil:
		return nil, Fault("no_ssh")
	}
	return client, d.remember(Server{Host: ask.Host, Port: ask.Port, User: ask.User, Key: key})
}

func (d *Desk) visit(ask *Remote) (string, error) {
	d.tell(say(ask.Lang, "step_enter"))
	client, err := d.enter(ask)
	if err != nil {
		return "", err
	}
	kept := false
	defer func() {
		if !kept {
			client.Close()
		}
	}()
	guest := &guest{client: client, password: ask.Password}
	if err := guest.rise(); err != nil {
		return "", err
	}
	if ask.Do == "remove" {
		if _, err := guest.root("p2call-media remove --yes", "", d.tell); err != nil {
			return "", err
		}
		return "", d.forget(ask.Host)
	}
	_, missing := guest.root("command -v p2call-media", "", nil)
	if missing != nil || ask.Do == "update" {
		if err := d.install(guest, ask.Lang); err != nil {
			return "", err
		}
	}
	d.tell(say(ask.Lang, "step_panel"))
	said, err := guest.root("p2call-media panel", "", nil)
	if err != nil {
		return "", err
	}
	var door Door
	if err := json.Unmarshal([]byte(said), &door); err != nil || !strings.HasPrefix(door.Address, "127.0.0.1:") {
		return "", Fault("no_panel")
	}
	way, err := openRoad(client, door.Address)
	if err != nil {
		return "", err
	}
	kept = true
	d.mu.Lock()
	if was := d.roads[ask.Host]; was != nil {
		was.close()
	}
	d.roads[ask.Host] = way
	d.mu.Unlock()
	return Door{way.listener.Addr().String(), door.Token}.page(), nil
}

// install берёт установщик этого же выпуска и запускает его на том компьютере.
func (d *Desk) install(guest *guest, lang string) error {
	d.tell(say(lang, "step_fetch"))
	script, err := installer()
	if err != nil {
		return err
	}
	place, err := guest.run("umask 077; f=$(mktemp) && cat > \"$f\" && echo \"$f\"", string(script), nil)
	place = strings.TrimSpace(place)
	if err != nil || !regexp.MustCompile(`^/[A-Za-z0-9/._-]+$`).MatchString(place) {
		return fmt.Errorf("could not copy the installer: %v", err)
	}
	defer guest.run("rm -f "+place, "", nil)
	d.tell(say(lang, "step_install"))
	if lang != "ru" {
		lang = "en"
	}
	_, err = guest.root("sh "+place+" "+lang+" --quiet", "", d.tell)
	return err
}

func installer() ([]byte, error) {
	if path := os.Getenv("P2CALL_MEDIA_INSTALLER"); path != "" {
		return os.ReadFile(path)
	}
	got, err := (&http.Client{Timeout: time.Minute}).Get("https://github.com/" + project + "/releases/latest/download/install.sh")
	if err != nil {
		return nil, Fault("no_download")
	}
	defer got.Body.Close()
	if got.StatusCode != http.StatusOK {
		return nil, Fault("no_download")
	}
	return io.ReadAll(io.LimitReader(got.Body, 1<<20))
}

// guest — мы на чужом компьютере.
type guest struct {
	client   *ssh.Client
	password string
	// Как выполнить что-то от имени администратора.
	prefix string
	input  string
}

// rise узнаёт, как стать администратором.
func (g *guest) rise() error {
	who, err := g.run("id -u", "", nil)
	if err != nil {
		return Fault("not_linux")
	}
	if strings.TrimSpace(who) == "0" {
		return nil
	}
	if _, err := g.run("sudo -n true", "", nil); err == nil {
		g.prefix = "sudo -n "
		return nil
	}
	if g.password != "" {
		if _, err := g.run("sudo -S -p '' true", g.password+"\n", nil); err == nil {
			g.prefix, g.input = "sudo -S -p '' ", g.password+"\n"
			return nil
		}
	}
	return Fault("no_sudo")
}

func (g *guest) root(command, stdin string, line func(string)) (string, error) {
	return g.run(g.prefix+"env PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin sh -c '"+command+"'", g.input+stdin, line)
}

// run выполняет команду и отдаёт то, что она сказала; line получает каждую строку сразу.
func (g *guest) run(command, stdin string, line func(string)) (string, error) {
	session, err := g.client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	session.Stdin = strings.NewReader(stdin)
	out, in := io.Pipe()
	session.Stdout = in
	var complaint strings.Builder
	session.Stderr = &limited{to: &complaint}
	var said strings.Builder
	read := make(chan struct{})
	go func() {
		defer close(read)
		lines := bufio.NewReader(io.LimitReader(out, 1<<20))
		for {
			text, err := lines.ReadString('\n')
			said.WriteString(text)
			if text = strings.TrimSpace(text); line != nil && text != "" {
				line(text)
			}
			if err != nil {
				_, _ = io.Copy(io.Discard, out)
				return
			}
		}
	}()
	err = session.Run(command)
	in.Close()
	<-read
	if err != nil {
		words := strings.TrimSpace(complaint.String())
		if words == "" {
			words = err.Error()
		}
		return said.String(), errors.New(words)
	}
	return said.String(), nil
}

type limited struct{ to *strings.Builder }

func (l *limited) Write(data []byte) (int, error) {
	if l.to.Len() < 4000 {
		l.to.Write(data)
	}
	return len(data), nil
}

// road — панель другого компьютера, доступная здесь через SSH. Там её по-прежнему не видно из сети.
type road struct {
	listener net.Listener
	client   *ssh.Client
}

func openRoad(client *ssh.Client, to string) (*road, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			near, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer near.Close()
				far, err := client.Dial("tcp", to)
				if err != nil {
					return
				}
				defer far.Close()
				go func() {
					_, _ = io.Copy(far, near)
					far.Close()
				}()
				_, _ = io.Copy(near, far)
			}()
		}
	}()
	go func() {
		_ = client.Wait()
		listener.Close()
	}()
	// Без напоминаний роутер по дороге забыл бы о молчащем соединении.
	go func() {
		for {
			time.Sleep(30 * time.Second)
			if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				return
			}
		}
	}()
	return &road{listener, client}, nil
}

func (r *road) close() {
	r.listener.Close()
	r.client.Close()
}
