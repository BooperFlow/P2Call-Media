package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go.etcd.io/bbolt"
)

// Копия базы и возвращение из неё. В копии лежит и ссылка из кода подключения: базу переносят на
// другой компьютер или телефон, а друзьям ничего вставлять не нужно.

const maxCopy = 256 << 20

type baseCard struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Title    string `json:"title"`
	Closed   bool   `json:"closed"`
}

// noteCard кладёт в базу то, что о ней знают только настройки.
func (a *App) noteCard(base *Base) error {
	link, conf := a.baseLink(), a.store.get()
	if link == nil {
		return nil
	}
	data, err := json.Marshal(baseCard{link.User, link.Password, conf.BaseTitle, conf.BaseClosed})
	if err != nil {
		return err
	}
	return base.setAbout("card", data)
}

func (a *App) baseCopy(w http.ResponseWriter, _ *http.Request) {
	keeper, err := a.running()
	if err == nil {
		err = a.noteCard(keeper.base)
	}
	if err != nil {
		reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if err := keeper.base.writeTo(w); err != nil {
		a.log.add("failed", err.Error())
	}
}

// baseCopied запоминает, что копия дошла до владельца: панель напомнит, когда она устареет.
func (a *App) baseCopied() error {
	keeper, err := a.running()
	if err != nil {
		return err
	}
	return keeper.base.setAbout("copied", []byte(time.Now().UTC().Format(time.RFC3339)))
}

// checkCopy узнаёт, целая ли это копия базы: битый файл уронил бы программу.
func checkCopy(path string) (err error) {
	defer func() {
		if recover() != nil {
			err = Fault("copy_bad")
		}
	}()
	about, err := os.Stat(path)
	if err != nil {
		return err
	}
	disk, err := bbolt.Open(path, 0o600, &bbolt.Options{ReadOnly: true, Timeout: 2 * time.Second})
	if err != nil {
		return Fault("copy_bad")
	}
	defer disk.Close()
	return disk.View(func(tx *bbolt.Tx) error {
		if tx.Size() > about.Size() {
			return Fault("copy_bad")
		}
		// Проверяем всё до конца: иначе проверка осталась бы читать закрытый файл.
		broken := false
		for range tx.Check() {
			broken = true
		}
		inside := tx.Bucket([]byte("about"))
		if broken || inside == nil || inside.Get([]byte("cert_key")) == nil || tx.Bucket([]byte("accounts")) == nil {
			return Fault("copy_bad")
		}
		return nil
	})
}

func (a *App) baseRestore(w http.ResponseWriter, r *http.Request) {
	from, err := unseal(http.MaxBytesReader(w, r.Body, maxCopy), passwordOf(r))
	if err == nil {
		err = a.restoreBase(from)
	}
	reply(w, nil, err)
}

// restoreBase ставит копию на место базы. Прежняя остаётся рядом, в base.old.
func (a *App) restoreBase(from io.Reader) error {
	a.restoring.Lock()
	defer a.restoring.Unlock()
	fresh, err := os.MkdirTemp(a.dir, "base-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(fresh)
	file, err := os.OpenFile(filepath.Join(fresh, "base.db"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, from)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return Fault("copy_bad")
	}
	if err := checkCopy(file.Name()); err != nil {
		return err
	}
	// Открываем по-настоящему, пока прежняя база ещё работает.
	base, err := openBase(fresh)
	if err != nil {
		return Fault("copy_bad")
	}
	var card baseCard
	_ = json.Unmarshal(base.about("card"), &card)
	base.close()

	a.stopBase()
	place, old := filepath.Join(a.dir, "base.db"), filepath.Join(a.dir, "base.old")
	if err := os.Rename(place, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(err, a.startBase())
	}
	if err := os.Rename(file.Name(), place); err != nil {
		return errors.Join(err, os.Rename(old, place), a.startBase())
	}
	link := a.baseLink()
	if card.User != "" && card.Password != "" {
		if err := a.store.change(func(conf *Config) error {
			conf.BaseTitle, conf.BaseClosed = card.Title, card.Closed
			for i := range conf.Links {
				if conf.Links[i].Base {
					conf.Links[i].User, conf.Links[i].Password = card.User, card.Password
					return nil
				}
			}
			fresh, err := newLink("")
			fresh.User, fresh.Password, fresh.Base = card.User, card.Password, true
			conf.Links = append(conf.Links, fresh)
			return err
		}); err != nil {
			return err
		}
	}
	if link != nil {
		a.node.drop(link.ID)
	}
	return a.basePower(true)
}
