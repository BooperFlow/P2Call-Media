package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"
	"golang.org/x/crypto/argon2"
)

// База — то, что иначе жило бы в Supabase: аккаунты, серверы, каналы и сигналы, по которым устройства
// находят друг друга. Для P2Call она отвечает на те же просьбы и по тем же правилам, что и файл
// supabase/migrations в его репозитории. Сообщений здесь нет, а названия и списки знакомых закрыты
// ключами самих людей.
//
// Всё помещается в памяти, а на диск пишется только то, что изменилось.

const (
	mostAccounts = 1000
	mostDevices  = 10
	mostSessions = 20
)

// Trouble — отказ, который понимает P2Call.
type Trouble struct {
	status int
	code   string
	text   string
}

func (t *Trouble) Error() string { return t.text }

func denied(text string) error   { return &Trouble{403, "42501", text} }
func overdone(text string) error { return &Trouble{400, "54000", text} }
func wrong(text string) error    { return &Trouble{400, "22023", text} }

type Device struct {
	ID      string    `json:"id"`
	Key     string    `json:"key"`
	Created time.Time `json:"created"`
	Seen    time.Time `json:"seen"`
}

type Contact struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

// Entrance — вход на одном устройстве. Самих ключей обновления здесь нет, только отпечатки.
type Entrance struct {
	ID   string    `json:"id"`
	Key  string    `json:"key"`
	Was  string    `json:"was,omitempty"` // прежний ключ: ответ с новым мог и не дойти
	Seen time.Time `json:"seen"`
}

type Account struct {
	ID       string     `json:"id"`
	Login    string     `json:"login"`
	Name     string     `json:"name"`
	Salt     []byte     `json:"salt"`
	Password []byte     `json:"password"`
	Created  time.Time  `json:"created"`
	Devices  []Device   `json:"devices,omitempty"`
	Blocks   []string   `json:"blocks,omitempty"`
	Contacts []Contact  `json:"contacts,omitempty"`
	Sessions []Entrance `json:"sessions,omitempty"`
}

type Notebook struct {
	Version int64     `json:"version"`
	Sealed  string    `json:"sealed"`
	Changed time.Time `json:"changed"`
}

type Member struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

type Channel struct {
	ID   string    `json:"id"`
	Name string    `json:"name"`
	Kind string    `json:"kind"`
	At   time.Time `json:"at"`
}

type Grant struct {
	Device string `json:"device"`
	Epoch  int    `json:"epoch"`
	From   string `json:"from"`
	Box    string `json:"box"`
}

type Hall struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Owner    string            `json:"owner"`
	Invite   string            `json:"invite"`
	Created  time.Time         `json:"created"`
	Room     *string           `json:"room"`
	Epoch    int               `json:"epoch"`
	Face     *string           `json:"face"`
	Members  []Member          `json:"members"`
	Channels []Channel         `json:"channels"`
	Passes   map[string]string `json:"passes"`
	Grants   []Grant           `json:"grants,omitempty"`
}

type helper struct {
	token string
	key   string
	seen  time.Time
}

type spending struct {
	began time.Time
	used  int
}

// Base — вся база. Одна просьба за раз: каждая занимает доли миллисекунды.
type Base struct {
	mu   sync.Mutex
	disk *bbolt.DB
	hub  *hub
	Key  string // без него база не отвечает; он есть в коде подключения
	open func() bool
	tell func(string) // куда сообщить о сбое
	ice  func() []any // медиасервер для всей базы

	accounts  map[string]*Account
	logins    map[string]*Account
	devices   map[string]string // устройство → человек
	keys      map[string]string // открытый ключ → устройство
	books     map[string]*Notebook
	halls     map[string]*Hall
	helpers   map[string]*helper
	spent     map[string]*spending
	familiar  map[string]time.Time // «логин@откуда» → когда оттуда входили; на диск не попадает
	seal      []byte               // этим ключом подписаны пропуска
	hashing   chan struct{}
	dirty     map[string]any // «корзина/номер» → что записать; nil — удалить
	afterward []func()
}

type pass struct {
	user, session string
	until         time.Time
}

var buckets = []string{"accounts", "books", "halls", "about"}

func openBase(dir string) (*Base, error) {
	path := filepath.Join(dir, "base.db")
	disk, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, err
	}
	b := &Base{
		disk: disk, helpers: map[string]*helper{}, spent: map[string]*spending{}, familiar: map[string]time.Time{},
		hashing: make(chan struct{}, 2), dirty: map[string]any{},
		open: func() bool { return true }, tell: func(string) {}, ice: func() []any { return []any{} },
	}
	b.hub = newHub(b)
	err = disk.Update(func(tx *bbolt.Tx) error {
		for _, name := range buckets {
			if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
				return err
			}
		}
		about := tx.Bucket([]byte("about"))
		if key := about.Get([]byte("key")); key != nil {
			b.Key = string(key)
		} else {
			key, err := random(16)
			if err != nil {
				return err
			}
			b.Key = key
			if err := about.Put([]byte("key"), []byte(key)); err != nil {
				return err
			}
		}
		if b.seal = slices.Clone(about.Get([]byte("pass_key"))); b.seal == nil {
			b.seal = make([]byte, 32)
			if _, err := rand.Read(b.seal); err != nil {
				return err
			}
			if err := about.Put([]byte("pass_key"), b.seal); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		err = b.load()
	}
	if err != nil {
		disk.Close()
		return nil, err
	}
	return b, nil
}

// load читает с диска всё, что база держит в памяти.
func (b *Base) load() error {
	b.accounts, b.logins, b.devices = map[string]*Account{}, map[string]*Account{}, map[string]string{}
	b.keys, b.books, b.halls = map[string]string{}, map[string]*Notebook{}, map[string]*Hall{}
	return b.disk.View(func(tx *bbolt.Tx) error {
		if err := tx.Bucket([]byte("accounts")).ForEach(func(_, data []byte) error {
			one := &Account{}
			if err := json.Unmarshal(data, one); err != nil {
				return err
			}
			b.accounts[one.ID], b.logins[one.Login] = one, one
			for _, device := range one.Devices {
				b.devices[device.ID], b.keys[device.Key] = one.ID, device.ID
			}
			return nil
		}); err != nil {
			return err
		}
		if err := tx.Bucket([]byte("books")).ForEach(func(id, data []byte) error {
			one := &Notebook{}
			b.books[string(id)] = one
			return json.Unmarshal(data, one)
		}); err != nil {
			return err
		}
		return tx.Bucket([]byte("halls")).ForEach(func(id, data []byte) error {
			one := &Hall{}
			b.halls[string(id)] = one
			return json.Unmarshal(data, one)
		})
	})
}

// about хранит то, что нужно самой базе: сертификат, название.
func (b *Base) about(name string) []byte {
	var value []byte
	_ = b.disk.View(func(tx *bbolt.Tx) error {
		value = slices.Clone(tx.Bucket([]byte("about")).Get([]byte(name)))
		return nil
	})
	return value
}

func (b *Base) setAbout(name string, value []byte) error {
	return b.disk.Update(func(tx *bbolt.Tx) error { return tx.Bucket([]byte("about")).Put([]byte(name), value) })
}

func (b *Base) close() {
	b.hub.close()
	b.mu.Lock()
	defer b.mu.Unlock()
	_ = b.disk.Close()
}

// writeTo отдаёт целую копию, не останавливая работу.
func (b *Base) writeTo(w io.Writer) error {
	return b.disk.View(func(tx *bbolt.Tx) error { _, err := tx.WriteTo(w); return err })
}

func (b *Base) touchAccount(one *Account) { b.dirty["accounts/"+one.ID] = one }
func (b *Base) touchHall(one *Hall)       { b.dirty["halls/"+one.ID] = one }

// later — что сказать людям, когда перемены уже на диске.
func (b *Base) later(do func()) { b.afterward = append(b.afterward, do) }

func (b *Base) tellUser(user, event string, payload any) {
	b.later(func() { b.hub.send("user:"+user, event, payload) })
}

func (b *Base) tellHall(one *Hall) {
	topic := topicOf(one)
	b.later(func() { b.hub.send(topic, "changed", struct{}{}) })
}

func topicOf(one *Hall) string {
	topic := "server:" + one.ID
	if one.Room != nil {
		topic += ":" + *one.Room
	}
	return topic
}

// do выполняет одну просьбу. Записывает все перемены разом: после сбоя питания не бывает половины.
func (b *Base) do(work func() (any, error)) (any, error) {
	value, after, err := b.alone(work)
	for _, one := range after {
		one()
	}
	return value, err
}

// alone — работа под замком. Если она упадёт, база продолжит отвечать: замок снимается, а начатое
// пропадает, потому что всё перечитывается с диска.
func (b *Base) alone(work func() (any, error)) (value any, after []func(), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer func() {
		fell := recover()
		if fell == nil {
			return
		}
		b.tell(fmt.Sprintf("%v\n%s", fell, debug.Stack()))
		clear(b.dirty)
		b.afterward = nil
		value, after, err = nil, nil, errors.Join(errors.New("panic"), b.load())
	}()
	value, err = work()
	if saved := b.save(); saved != nil && err == nil {
		err = saved
	}
	after, b.afterward = b.afterward, nil
	return value, after, err
}

func (b *Base) save() error {
	if len(b.dirty) == 0 {
		return nil
	}
	err := b.disk.Update(func(tx *bbolt.Tx) error {
		for place, value := range b.dirty {
			name, id, _ := strings.Cut(place, "/")
			bucket := tx.Bucket([]byte(name))
			if value == nil {
				if err := bucket.Delete([]byte(id)); err != nil {
					return err
				}
				continue
			}
			data, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if err := bucket.Put([]byte(id), data); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		clear(b.dirty)
	}
	// Не вышло — попробуем со следующей просьбой: в памяти всё верно.
	return err
}

// ------------------------------------------------------------------ вход

func newID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	id[6], id[8] = id[6]&0x0F|0x40, id[8]&0x3F|0x80
	text := hex.EncodeToString(id[:])
	return text[:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:]
}

func print256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// stretch считается вне общей очереди и не больше двух сразу: память у телефона не бесконечная.
func (b *Base) stretch(password string, salt []byte) []byte {
	b.hashing <- struct{}{}
	defer func() { <-b.hashing }()
	return argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32)
}

var (
	loginText = regexp.MustCompile(`^[a-z0-9_.]{3,24}$`)
	keyText   = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)
	idText    = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	sealText  = regexp.MustCompile(`^p2c1\.[A-Za-z0-9+/=]+$`)
	passText  = regexp.MustCompile(`^[A-Za-z0-9+/]{22}==$`)
	faceText  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	bookText  = regexp.MustCompile(`^[A-Za-z0-9+/_=-]+$`)
)

const loginDomain = "@p2call.invalid"

type granted struct {
	Access  string         `json:"access_token"`
	Refresh string         `json:"refresh_token"`
	Expires int            `json:"expires_in"`
	Kind    string         `json:"token_type"`
	User    map[string]any `json:"user"`
}

const passLives = time.Hour

func (b *Base) grant(one *Account, session *Entrance) (*granted, error) {
	refresh, err := random(24)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	session.Was, session.Key, session.Seen = session.Key, print256(refresh), now
	access := b.write(pass{one.ID, session.ID, now.Add(passLives)})
	b.touchAccount(one)
	return &granted{access, refresh, int(passLives.Seconds()), "bearer", map[string]any{"id": one.ID}}, nil
}

func (b *Base) newSession(one *Account) (*granted, error) {
	one.Sessions = append(one.Sessions, Entrance{ID: newID()})
	if extra := len(one.Sessions) - mostSessions; extra > 0 {
		for _, old := range one.Sessions[:extra] {
			b.revoke(old.ID)
		}
		one.Sessions = slices.Clone(one.Sessions[extra:])
	}
	return b.grant(one, &one.Sessions[len(one.Sessions)-1])
}

func (b *Base) revoke(session string) {
	b.later(func() { b.hub.drop(session) })
}

func plainLoginOf(email string) (string, error) {
	login, ok := strings.CutSuffix(strings.ToLower(email), loginDomain)
	if !ok || !loginText.MatchString(login) {
		return "", &Trouble{422, "validation_failed", "p2call: only logins are allowed"}
	}
	return login, nil
}

func checkSecret(password string) error {
	if len(password) < 8 || len(password) > 200 {
		return &Trouble{422, "weak_password", "weak_password"}
	}
	return nil
}

func (b *Base) signUp(from, email, password string) (any, error) {
	login, err := plainLoginOf(email)
	if err != nil {
		return nil, err
	}
	if err := checkSecret(password); err != nil {
		return nil, err
	}
	if !b.open() {
		return nil, &Trouble{422, "signup_disabled", "signup_disabled"}
	}
	if _, err := b.do(func() (any, error) {
		if err := b.spend("", "tries@"+from, 1, 120, time.Minute); err != nil {
			return nil, err
		}
		if b.logins[login] != nil {
			return nil, &Trouble{422, "user_already_exists", "user_already_exists"}
		}
		// Сначала предел на источник: иначе один человек занял бы места всех.
		if err := b.spend("", "signup@"+from, 1, 30, time.Hour); err != nil {
			return nil, err
		}
		return nil, b.spend("", "signup", 1, 60, time.Hour)
	}); err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	hash := b.stretch(password, salt)
	return b.do(func() (any, error) {
		if b.logins[login] != nil {
			return nil, &Trouble{422, "user_already_exists", "user_already_exists"}
		}
		if len(b.accounts) >= mostAccounts {
			return nil, overdone("too_many")
		}
		one := &Account{ID: newID(), Login: login, Name: login, Salt: salt, Password: hash, Created: time.Now()}
		b.accounts[one.ID], b.logins[login] = one, one
		return b.newSession(one)
	})
}

var badLogin = &Trouble{400, "invalid_credentials", "invalid_credentials"}

// Пределы входа. Считаются только неудачи, и сначала — по источнику: тот, кто нарочно вводит неверный
// пароль, закрывает вход себе, а не хозяину логина. Общий предел на логин сдерживает перебор со многих
// адресов сразу, и тех, кто с этого адреса уже входил, он не касается.
const (
	mostMistakes    = 10  // в минуту: один источник, один логин
	mostHourly      = 60  // в час: один источник, все логины
	mostEverywhere  = 600 // в час: один логин, все незнакомые источники
	familiarLives   = 30 * 24 * time.Hour
	mostFamiliar    = 20000
	mostTriesMinute = 120 // в минуту: один источник, вместе с удачными
)

// mistake заранее записывает попытку в неудачные. Если пароль подойдёт, её вычеркнет forgive: так
// много попыток сразу не проскочат мимо счёта.
func (b *Base) mistake(from, login string) (forgive func(), err error) {
	if err := b.spend("", "tries@"+from, 1, mostTriesMinute, time.Minute); err != nil {
		return nil, err
	}
	var paid []*spending
	forgive = func() {
		for _, one := range paid {
			one.used--
		}
	}
	pay := func(bucket string, limit int, span time.Duration) error {
		one := b.purse("", bucket, span)
		if one.used >= limit {
			// Отказ ничего не стоит остальным счетам.
			forgive()
			return overdone("too_fast")
		}
		one.used++
		paid = append(paid, one)
		return nil
	}
	if err := pay("mistakes@"+from, mostHourly, time.Hour); err != nil {
		return nil, err
	}
	if err := pay("login:"+login+"@"+from, mostMistakes, time.Minute); err != nil {
		return nil, err
	}
	if time.Since(b.familiar[login+"@"+from]) > familiarLives {
		if err := pay("login:"+login, mostEverywhere, time.Hour); err != nil {
			return nil, err
		}
	}
	return forgive, nil
}

// know запоминает, откуда человек входит. Только в памяти: журнала адресов база не ведёт.
func (b *Base) know(from, login string) {
	if len(b.familiar) >= mostFamiliar {
		for place, seen := range b.familiar {
			if time.Since(seen) > familiarLives || len(b.familiar) >= mostFamiliar {
				delete(b.familiar, place)
			}
		}
	}
	b.familiar[login+"@"+from] = time.Now()
}

func (b *Base) signIn(from, email, password string) (any, error) {
	login, err := plainLoginOf(email)
	if err != nil || len(password) > 200 {
		return nil, badLogin
	}
	var salt, hash []byte
	var forgive func()
	if _, err := b.do(func() (_ any, err error) {
		if forgive, err = b.mistake(from, login); err != nil {
			return nil, err
		}
		if one := b.logins[login]; one != nil {
			salt, hash = one.Salt, one.Password
		}
		return nil, nil
	}); err != nil {
		return nil, err
	}
	// Есть ли такой логин, по времени ответа не понять.
	given := b.stretch(password, append([]byte(nil), salt...))
	if hash == nil || !hmac.Equal(given, hash) {
		return nil, badLogin
	}
	return b.do(func() (any, error) {
		one := b.logins[login]
		if one == nil || !hmac.Equal(one.Password, hash) {
			return nil, badLogin
		}
		forgive()
		b.know(from, login)
		return b.newSession(one)
	})
}

func (b *Base) refresh(from, key string) (any, error) {
	print := print256(key)
	return b.do(func() (any, error) {
		for _, one := range b.accounts {
			for i := range one.Sessions {
				if session := &one.Sessions[i]; session.Key == print || session.Was == print {
					if session.Was == print {
						// Ответ с новым ключом не дошёл: действует снова этот.
						session.Key = print
					}
					b.know(from, one.Login)
					return b.grant(one, session)
				}
			}
		}
		return nil, &Trouble{400, "refresh_token_not_found", "refresh_token_not_found"}
	})
}

// Пропуск ничего не хранит в памяти: он подписан и годится и после перезапуска. А выход из аккаунта
// его отменяет, потому что вместе с ним исчезает и сам вход.
func (b *Base) write(one pass) string {
	text := one.user + "." + one.session + "." + strconv.FormatInt(one.until.Unix(), 10)
	return text + "." + hex.EncodeToString(b.sign(text))
}

func (b *Base) sign(text string) []byte {
	mac := hmac.New(sha256.New, b.seal)
	mac.Write([]byte("p2call pass " + text))
	return mac.Sum(nil)
}

func (b *Base) read(token string) (pass, bool) {
	at := strings.LastIndexByte(token, '.')
	if at < 0 {
		return pass{}, false
	}
	given, err := hex.DecodeString(token[at+1:])
	parts := strings.Split(token[:at], ".")
	if err != nil || len(parts) != 3 || !hmac.Equal(given, b.sign(token[:at])) {
		return pass{}, false
	}
	until, err := strconv.ParseInt(parts[2], 10, 64)
	one := pass{parts[0], parts[1], time.Unix(until, 0)}
	return one, err == nil && time.Now().Before(one.until)
}

// who узнаёт человека по пропуску. Зовут под замком.
func (b *Base) who(token string) (*Account, string, error) {
	one, ok := b.read(token)
	account := b.accounts[one.user]
	if ok && account != nil && slices.ContainsFunc(account.Sessions, func(s Entrance) bool { return s.ID == one.session }) {
		return account, one.session, nil
	}
	return nil, "", &Trouble{401, "bad_jwt", "unauthorized"}
}

func (b *Base) signOut(token string) error {
	_, err := b.do(func() (any, error) {
		one, session, err := b.who(token)
		if err != nil {
			return nil, err
		}
		b.endSessions(one, func(id string) bool { return id == session })
		return nil, nil
	})
	return err
}

func (b *Base) endSessions(one *Account, which func(string) bool) {
	one.Sessions = slices.DeleteFunc(one.Sessions, func(session Entrance) bool {
		if which(session.ID) {
			b.revoke(session.ID)
			return true
		}
		return false
	})
	b.touchAccount(one)
}

func (b *Base) setPassword(token, password string) (any, error) {
	if err := checkSecret(password); err != nil {
		return nil, err
	}
	var salt, was []byte
	if _, err := b.do(func() (any, error) {
		one, _, err := b.who(token)
		if err != nil {
			return nil, err
		}
		salt, was = one.Salt, one.Password
		return nil, b.spend(one.ID, "password", 1, 10, time.Hour)
	}); err != nil {
		return nil, err
	}
	if hmac.Equal(b.stretch(password, salt), was) {
		return nil, &Trouble{422, "same_password", "same_password"}
	}
	fresh := make([]byte, 16)
	if _, err := rand.Read(fresh); err != nil {
		return nil, err
	}
	hash := b.stretch(password, fresh)
	return b.do(func() (any, error) {
		one, session, err := b.who(token)
		if err != nil {
			return nil, err
		}
		one.Salt, one.Password = fresh, hash
		b.endSessions(one, func(id string) bool { return id != session })
		return map[string]any{"id": one.ID}, nil
	})
}

// remove удаляет человека со всем, что ему принадлежало.
func (b *Base) remove(one *Account) {
	b.endSessions(one, func(string) bool { return true })
	for _, device := range one.Devices {
		b.dropDevice(one, device.ID)
	}
	for _, hall := range b.halls {
		if hall.Owner == one.ID {
			b.dropHall(hall)
		} else if member(hall, one.ID) {
			hall.Members = slices.DeleteFunc(hall.Members, func(m Member) bool { return m.ID == one.ID })
			b.touchHall(hall)
			b.tellHall(hall)
		}
	}
	for _, other := range b.accounts {
		if slices.ContainsFunc(other.Contacts, func(c Contact) bool { return c.ID == one.ID }) || slices.Contains(other.Blocks, one.ID) {
			other.Contacts = slices.DeleteFunc(other.Contacts, func(c Contact) bool { return c.ID == one.ID })
			other.Blocks = slices.DeleteFunc(other.Blocks, func(id string) bool { return id == one.ID })
			b.touchAccount(other)
		}
	}
	delete(b.accounts, one.ID)
	delete(b.logins, one.Login)
	delete(b.books, one.ID)
	b.dirty["accounts/"+one.ID], b.dirty["books/"+one.ID] = nil, nil
}

// ------------------------------------------------------------------ для владельца базы

type AccountView struct {
	ID      string    `json:"id"`
	Login   string    `json:"login"`
	Created time.Time `json:"created"`
	Seen    time.Time `json:"seen"`
	Online  bool      `json:"online"`
}

func (b *Base) people() []AccountView {
	online := b.hub.online()
	b.mu.Lock()
	defer b.mu.Unlock()
	list := make([]AccountView, 0, len(b.accounts))
	for _, one := range b.accounts {
		view := AccountView{ID: one.ID, Login: one.Login, Created: one.Created, Seen: one.Created, Online: online[one.ID]}
		for _, session := range one.Sessions {
			if session.Seen.After(view.Seen) {
				view.Seen = session.Seen
			}
		}
		list = append(list, view)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Login < list[j].Login })
	return list
}

func (b *Base) removePerson(id string) error {
	_, err := b.do(func() (any, error) {
		one := b.accounts[id]
		if one == nil {
			return nil, Fault("no_account")
		}
		b.remove(one)
		return nil, nil
	})
	return err
}

// secretOf считает то, что вместо пароля присылает P2Call: password_keys в crates/crypto.
func secretOf(password, place, login string) string {
	root := argon2.IDKey([]byte(password), []byte("p2call/password/1\n"+place+"\n"+login), 3, 64*1024, 1, 32)
	mac := hmac.New(sha256.New, root)
	purpose := "p2call/login/1"
	mac.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(purpose))))
	mac.Write([]byte(purpose))
	return "P2c-1." + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// resetPassword нужен тому, кто свой забыл: владелец передаёт ему временный.
func (b *Base) resetPassword(id, place string) (string, error) {
	fresh, err := random(6)
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	one := b.accounts[id]
	b.mu.Unlock()
	if one == nil {
		return "", Fault("no_account")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hash := b.stretch(secretOf(fresh, place, one.Login), salt)
	_, err = b.do(func() (any, error) {
		if b.accounts[id] != one {
			return nil, Fault("no_account")
		}
		one.Salt, one.Password = salt, hash
		b.endSessions(one, func(string) bool { return true })
		return nil, nil
	})
	return fresh, err
}

// spend — не больше limit действий за срок: один человек не должен мешать остальным.
func (b *Base) spend(user, bucket string, cost, limit int, span time.Duration) error {
	one := b.purse(user, bucket, span)
	one.used += cost
	if one.used > limit {
		return overdone("too_fast")
	}
	return nil
}

// purse — счёт за текущий срок.
func (b *Base) purse(user, bucket string, span time.Duration) *spending {
	now := time.Now()
	key := user + "/" + bucket
	one := b.spent[key]
	if one == nil || now.Sub(one.began) > span {
		if one == nil && len(b.spent) > 20000 {
			for old, spent := range b.spent {
				if now.Sub(spent.began) > 24*time.Hour || strings.HasPrefix(old, "/") && now.Sub(spent.began) > time.Hour {
					delete(b.spent, old)
				}
			}
		}
		one = &spending{began: now}
		b.spent[key] = one
	}
	return one
}

func baseExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "base.db"))
	return err == nil
}
