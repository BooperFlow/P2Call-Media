package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultPort = 3478
	defaultMin  = 49160
	defaultMax  = 49400
	// Через роутер по одному открывать сотни портов слишком долго, а дома столько и не нужно.
	routerPorts = 40
	seatQuiet   = 40 * time.Second // столько молчит порт, который можно отдать другому
	maxLinks    = 200
)

// Link — ссылка для одного человека или одной базы. Отозвать её можно, не трогая остальных.
type Link struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	User     string    `json:"user"`
	Password string    `json:"password"`
	Created  time.Time `json:"created"`
	Used     time.Time `json:"used"`
	// Байты за этот месяц: и принятые, и отданные, как их считают хостинги.
	Month uint64 `json:"month"`
	// Это не сама ссылка, а временный пропуск по ней.
	Guest bool `json:"-"`
	// Ссылка из кода подключения к базе: по ней ходят и в базу, и за звонками.
	Base bool `json:"base,omitempty"`
}

// Config лежит на диске целиком. В нём пароли, поэтому читать файл может только его владелец.
type Config struct {
	// Address — имя или адрес для ссылок; пусто — узнаём сами.
	Address string `json:"address"`
	Port    int    `json:"port"`
	Min     int    `json:"min"`
	Max     int    `json:"max"`
	// Router — просить роутер открыть порты.
	Router bool `json:"router"`
	// LimitGB — сколько трафика можно за месяц; 0 — сколько угодно.
	LimitGB int    `json:"limit_gb"`
	Month   string `json:"month_of"`
	// Имя на duckdns.org и ключ от него: для домашних адресов, которые меняются.
	DuckName  string `json:"duck_name"`
	DuckToken string `json:"duck_token"`
	// Silent — не оставлять записок с новым адресом, см. beacon.go.
	Silent bool   `json:"silent"`
	Links  []Link `json:"links"`
	// Off — сервер выключили переключателем. Панель при этом работает.
	Off bool `json:"off"`
	// Local — сервер нужен и на этом компьютере, а не только на других. Имеет смысл в программе
	// с окном; в контейнере сервер работает всегда.
	Local bool `json:"local"`
	// База данных в этой же программе.
	Base       bool   `json:"base"`
	BaseClosed bool   `json:"base_closed"` // новых аккаунтов не заводить
	BaseTitle  string `json:"base_title"`
	// Копия базы каждый день, см. base_auto.go.
	Auto *AutoCopy `json:"auto_copy,omitempty"`
}

type Store struct {
	mu   sync.Mutex
	path string
	conf Config
	// Счётчики меняются на каждом пакете, и писать их на диск сразу незачем.
	dirty bool
	// Растёт, когда ссылки меняются.
	links int
}

// Fault — ошибка, которую можно показать человеку: ключ из texts.json.
type Fault string

func (f Fault) Error() string { return string(f) }

func openStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "config.json")}
	data, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.conf = Config{Port: defaultPort, Min: defaultMin, Max: defaultMax}
		first, err := newLink(os.Getenv("P2CALL_MEDIA_NAME"))
		if err != nil {
			return nil, err
		}
		// Прежний сервер из инструкции P2Call: ссылки на него должны работать и дальше.
		user, password, ok := strings.Cut(os.Getenv("P2CALL_MEDIA_LOGIN"), ":")
		if ok && plainLogin.MatchString(user) && plainLogin.MatchString(password) {
			first.User, first.Password = user, password
		}
		s.conf.Links = []Link{first}
		return s, s.save()
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(data, &s.conf); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	if err := s.conf.valid(); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return s, nil
}

var (
	plainLogin = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	hostName   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	duckName   = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
	duckToken  = regexp.MustCompile(`^[0-9a-f-]{30,40}$`)
)

func (c *Config) valid() error {
	switch {
	case c.Address != "" && !hostName.MatchString(c.Address):
		return Fault("bad_address")
	case c.Port < 1024 || c.Port > 65535 || c.Min < 1024 || c.Max > 65535 || c.Max < c.Min+9 || c.Max-c.Min > 5000:
		return Fault("bad_ports")
	case c.Port >= c.Min && c.Port <= c.Max:
		return Fault("bad_ports")
	case c.LimitGB < 0 || c.LimitGB > 1_000_000:
		return Fault("bad_limit")
	case (c.DuckName == "") != (c.DuckToken == ""):
		return Fault("bad_duck")
	case c.DuckName != "" && (!duckName.MatchString(c.DuckName) || !duckToken.MatchString(c.DuckToken)):
		return Fault("bad_duck")
	}
	return nil
}

func (s *Store) get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	conf := s.conf
	conf.Links = append([]Link(nil), conf.Links...)
	return conf
}

// change меняет настройки и сразу записывает. Если вышло негодное, остаётся прежнее.
func (s *Store) change(edit func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.conf
	was.Links = append([]Link(nil), s.conf.Links...)
	err := edit(&s.conf)
	if err == nil {
		err = s.conf.valid()
	}
	if err == nil {
		err = s.save()
	}
	if err != nil {
		s.conf = was
	} else {
		s.links++
	}
	return err
}

func (s *Store) linksVersion() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.links
}

// save пишет рядом и переименовывает: после сбоя питания остаётся либо старый файл, либо новый.
func (s *Store) save() error {
	data, err := json.MarshalIndent(&s.conf, "", "  ")
	if err != nil {
		return err
	}
	if err := writePrivate(s.path, data); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func writePrivate(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (s *Store) flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	return s.save()
}

func (s *Store) count(id string, bytes uint64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turnMonth(now)
	for i := range s.conf.Links {
		if s.conf.Links[i].ID == id {
			s.conf.Links[i].Month += bytes
			s.conf.Links[i].Used = now
			s.dirty = true
		}
	}
}

func (s *Store) turnMonth(now time.Time) {
	if month := now.Format("2006-01"); s.conf.Month != month {
		s.conf.Month = month
		for i := range s.conf.Links {
			s.conf.Links[i].Month = 0
		}
		s.dirty = true
	}
}

// spent — вышел ли трафик, отведённый на месяц.
func (s *Store) spent(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turnMonth(now)
	if s.conf.LimitGB == 0 {
		return false
	}
	var sum uint64
	for _, link := range s.conf.Links {
		sum += link.Month
	}
	return sum >= uint64(s.conf.LimitGB)*1_000_000_000
}

func (s *Store) login(user string) (Link, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, link := range s.conf.Links {
		if link.User == user {
			return link, true
		}
	}
	// Временный пропуск: «логин~день».
	name, day, ok := cutLast(user, "~")
	if !ok {
		return Link{}, false
	}
	for _, link := range s.conf.Links {
		if link.User != name {
			continue
		}
		for _, one := range guestDays(time.Now()) {
			if strconv.FormatInt(one, 10) == day {
				return guestOf(&link, one), true
			}
		}
	}
	return Link{}, false
}

func random(bytes int) (string, error) {
	data := make([]byte, bytes)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}

func newLink(name string) (Link, error) {
	name, err := cleanName(name)
	if err != nil {
		return Link{}, err
	}
	id, err := random(5)
	if err != nil {
		return Link{}, err
	}
	password, err := random(16)
	if err != nil {
		return Link{}, err
	}
	return Link{ID: id, Name: name, User: "p" + id, Password: password, Created: time.Now()}, nil
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if len([]rune(name)) > 40 || strings.ContainsFunc(name, unicode.IsControl) {
		return "", Fault("bad_name")
	}
	return name, nil
}
