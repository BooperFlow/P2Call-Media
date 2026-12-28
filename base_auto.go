package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"filippo.io/age"
)

// Копия базы каждый день, без участия человека. Папку выбирает он сам: другой диск, карту памяти или
// ту, что синхронизирует облако. Поэтому копия закрыта паролем.
//
// Шифрует age (https://age-encryption.org). Пароль сервер не хранит: им закрыт ключ, который открывает
// копии, а у сервера остаётся только открытая половина. Закрытый паролем ключ едет в самой копии,
// чтобы на новом устройстве хватило файла и пароля.

const (
	copyMark  = "p2call copy 1\n"
	copyEvery = 23 * time.Hour // чтобы день не пропускался из-за нескольких минут
	copyKeeps = 7
	// Память на проверку пароля: 64 МБ. Больше старый телефон может и не дать.
	copyWork = 16
	// На телефоне писать в чужую папку может только само приложение.
	phonePlace = "phone:"
)

// AutoCopy — куда и каким ключом.
type AutoCopy struct {
	Place string `json:"place"`
	To    string `json:"to"`   // открытый ключ
	Lock  []byte `json:"lock"` // ключ к нему, закрытый паролем
}

type AutoView struct {
	Place string `json:"place"`
	Phone bool   `json:"phone"`
	Fault string `json:"fault,omitempty"`
}

func newAutoCopy(place, password string) (*AutoCopy, error) {
	if utf8.RuneCountInString(password) < 8 || len(password) > 200 {
		return nil, Fault("copy_password_short")
	}
	key, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, err
	}
	lock, err := age.NewScryptRecipient(password)
	if err != nil {
		return nil, err
	}
	lock.SetWorkFactor(copyWork)
	var closed bytes.Buffer
	to, err := age.Encrypt(&closed, lock)
	if err == nil {
		_, err = io.WriteString(to, key.String())
	}
	if err == nil {
		err = to.Close()
	}
	return &AutoCopy{place, key.Recipient().String(), closed.Bytes()}, err
}

// seal пишет закрытую копию.
func (c *AutoCopy) seal(w io.Writer, write func(io.Writer) error) error {
	to, err := age.ParseX25519Recipient(c.To)
	if err != nil {
		return err
	}
	head := binary.BigEndian.AppendUint16([]byte(copyMark), uint16(len(c.Lock)))
	if _, err := w.Write(append(head, c.Lock...)); err != nil {
		return err
	}
	body, err := age.Encrypt(w, to)
	if err == nil {
		err = write(body)
	}
	if err == nil {
		err = body.Close()
	}
	return err
}

// unseal открывает закрытую копию, а обычную отдаёт как есть.
func unseal(from io.Reader, password string) (io.Reader, error) {
	file := bufio.NewReader(from)
	if head, _ := file.Peek(len(copyMark)); string(head) != copyMark {
		return file, nil
	}
	if password == "" {
		return nil, Fault("copy_password")
	}
	_, _ = file.Discard(len(copyMark))
	var size uint16
	if binary.Read(file, binary.BigEndian, &size) != nil {
		return nil, Fault("copy_bad")
	}
	lock := make([]byte, size)
	if _, err := io.ReadFull(file, lock); err != nil {
		return nil, Fault("copy_bad")
	}
	with, err := age.NewScryptIdentity(password)
	if err != nil {
		return nil, err
	}
	// Чужой файл не должен заставить нас занять всю память.
	with.SetMaxWorkFactor(copyWork)
	var wrong *age.NoIdentityMatchError
	open, err := age.Decrypt(bytes.NewReader(lock), with)
	if errors.As(err, &wrong) {
		return nil, Fault("copy_password_wrong")
	}
	if err != nil {
		return nil, Fault("copy_bad")
	}
	text, err := io.ReadAll(io.LimitReader(open, 1000))
	if err != nil {
		return nil, Fault("copy_bad")
	}
	key, err := age.ParseX25519Identity(string(text))
	if err != nil {
		return nil, Fault("copy_bad")
	}
	body, err := age.Decrypt(file, key)
	if err != nil {
		return nil, Fault("copy_bad")
	}
	return body, nil
}

// Имя копии начинается с отпечатка базы: в одной папке могут лежать копии разных баз.
var copyName = regexp.MustCompile(`^p2call-base-[0-9a-f]{8}-\d{4}-\d\d-\d\d\.p2c$`)

func copyPrefix(keeper *Keeper) string { return "p2call-base-" + print256(keeper.print)[:8] + "-" }

func nameOfCopy(keeper *Keeper, now time.Time) string {
	return copyPrefix(keeper) + now.Format("2006-01-02") + ".p2c"
}

// writeCopy кладёт копию в папку и убирает лишние старые. Чужие файлы там не трогает.
func (a *App) writeCopy(keeper *Keeper, auto *AutoCopy, now time.Time) error {
	if err := a.noteCard(keeper.base); err != nil {
		return err
	}
	// Папку не создаём: если диск вынули, копия легла бы не туда.
	if about, err := os.Stat(auto.Place); err != nil || !about.IsDir() {
		return Fault("copy_folder")
	}
	file, err := os.CreateTemp(auto.Place, ".p2call-*")
	if err != nil {
		return Fault("copy_folder")
	}
	defer os.Remove(file.Name())
	err = auto.seal(file, keeper.base.writeTo)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return Fault("copy_folder")
	}
	if err := os.Rename(file.Name(), filepath.Join(auto.Place, nameOfCopy(keeper, now))); err != nil {
		return Fault("copy_folder")
	}
	all, err := os.ReadDir(auto.Place)
	if err != nil {
		return nil
	}
	var ours []string
	for _, one := range all {
		if one.Type().IsRegular() && copyName.MatchString(one.Name()) && strings.HasPrefix(one.Name(), copyPrefix(keeper)) {
			ours = append(ours, one.Name())
		}
	}
	slices.Sort(ours)
	for len(ours) > copyKeeps {
		_ = os.Remove(filepath.Join(auto.Place, ours[0]))
		ours = ours[1:]
	}
	return nil
}

// noteCopy запоминает, чем кончилась очередная копия. В журнал неудача попадает один раз.
func (a *App) noteCopy(keeper *Keeper, fault string, now time.Time) error {
	was, _ := a.copyFault.Swap(fault).(string)
	if fault != "" {
		if was != fault {
			a.log.add("log_copy_failed", "")
		}
		return nil
	}
	stamp := []byte(now.UTC().Format(time.RFC3339))
	return errors.Join(keeper.base.setAbout("auto", stamp), keeper.base.setAbout("copied", stamp))
}

func copyDue(keeper *Keeper, now time.Time) bool {
	last, err := time.Parse(time.RFC3339, string(keeper.base.about("auto")))
	return err != nil || now.Sub(last) > copyEvery || last.After(now.Add(time.Hour))
}

// copyDaily делает копию, если пора. На телефоне этим занято приложение.
func (a *App) copyDaily(now time.Time) {
	keeper, err := a.running()
	auto := a.store.get().Auto
	if err != nil || auto == nil || strings.HasPrefix(auto.Place, phonePlace) || !copyDue(keeper, now) {
		return
	}
	a.restoring.Lock()
	defer a.restoring.Unlock()
	fault := ""
	if err := a.writeCopy(keeper, auto, now); err != nil {
		fault = "copy_folder"
	}
	_ = a.noteCopy(keeper, fault, now)
}

func (a *App) keepCopies(done <-chan struct{}) {
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		a.copyDaily(time.Now())
		select {
		case <-done:
			return
		case <-tick.C:
		}
	}
}

// setAuto включает копии. Первая делается сразу: если писать некуда, это видно тут же.
func (a *App) setAuto(ask struct{ Place, Password string }) error {
	if ask.Place == "" {
		a.copyFault.Store("")
		return a.store.change(func(conf *Config) error { conf.Auto = nil; return nil })
	}
	keeper, err := a.running()
	if err != nil {
		return err
	}
	phone := strings.HasPrefix(ask.Place, phonePlace)
	if !phone && !filepath.IsAbs(ask.Place) || len(ask.Place) > 1000 {
		return Fault("copy_place")
	}
	if inside, err := filepath.Rel(a.dir, ask.Place); err == nil && filepath.IsLocal(inside) && inside != "." {
		// Своя папка всегда под рукой, и создать её можно самим.
		if err := os.MkdirAll(ask.Place, 0o700); err != nil {
			return Fault("copy_folder")
		}
	}
	auto, err := newAutoCopy(ask.Place, ask.Password)
	if err != nil {
		return err
	}
	if !phone {
		now := time.Now()
		if err := a.writeCopy(keeper, auto, now); err != nil {
			return err
		}
		if err := a.noteCopy(keeper, "", now); err != nil {
			return err
		}
	}
	return a.store.change(func(conf *Config) error { conf.Auto = auto; return nil })
}

func (a *App) autoView(conf *Config) *AutoView {
	if conf.Auto == nil {
		return nil
	}
	fault, _ := a.copyFault.Load().(string)
	place, phone := strings.CutPrefix(conf.Auto.Place, phonePlace)
	return &AutoView{place, phone, fault}
}

func (a *App) autoRoutes(api *http.ServeMux) {
	api.HandleFunc("POST /api/base/auto", act(a, a.setAuto))
	// Дальше — для приложения Android: пора ли, как назвать, сама копия и что вышло.
	api.HandleFunc("GET /api/base/due", func(w http.ResponseWriter, _ *http.Request) {
		keeper, err := a.running()
		if auto := a.store.get().Auto; err != nil || auto == nil || !strings.HasPrefix(auto.Place, phonePlace) {
			reply(w, map[string]any{"on": false, "due": false}, nil)
			return
		}
		now := time.Now()
		reply(w, map[string]any{"on": true, "due": copyDue(keeper, now), "name": nameOfCopy(keeper, now), "prefix": copyPrefix(keeper), "keep": copyKeeps}, nil)
	})
	api.HandleFunc("GET /api/base/sealed", func(w http.ResponseWriter, _ *http.Request) {
		keeper, err := a.running()
		auto := a.store.get().Auto
		if err == nil && auto == nil {
			err = Fault("base_is_off")
		}
		if err == nil {
			err = a.noteCard(keeper.base)
		}
		if err != nil {
			reply(w, nil, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		if err := auto.seal(w, keeper.base.writeTo); err != nil {
			a.log.add("failed", err.Error())
			// Обрываем ответ: иначе приложение приняло бы кусок за целую копию.
			panic(http.ErrAbortHandler)
		}
	})
	api.HandleFunc("POST /api/base/auto/done", act(a, func(ask struct{ Failed bool }) error {
		keeper, err := a.running()
		if err != nil {
			return err
		}
		fault := ""
		if ask.Failed {
			fault = "copy_folder"
		}
		return a.noteCopy(keeper, fault, time.Now())
	}))
}

// passwordOf читает пароль копии: в заголовке не всякая буква помещается, поэтому он записан как в адресе.
func passwordOf(r *http.Request) string {
	password, _ := url.QueryUnescape(r.Header.Get("P2Call-Password"))
	return password
}
