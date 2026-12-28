package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// Временный пропуск. Ссылка на сервер может быть только у одного из двоих, а второй стучится из сети,
// откуда до закрытого роутера не достать. Тогда P2Call первого выписывает второму пропуск: логин и
// пароль на несколько дней, выведенные из ссылки. Саму ссылку по ним не узнать, а удалят её или
// сменят пароль — кончатся и пропуска. Описание — в PROTOCOL.md.

// guestDays — какие пропуска годятся сейчас: часы у людей идут по-разному.
func guestDays(now time.Time) [3]int64 {
	day := now.Unix() / 86400
	return [3]int64{day - 1, day, day + 1}
}

func guestOf(link *Link, day int64) Link {
	user := link.User + "~" + strconv.FormatInt(day, 10)
	mac := hmac.New(sha256.New, []byte(link.Password))
	mac.Write([]byte("p2call guest" + user))
	return Link{ID: link.ID, Name: link.Name, User: user, Password: hex.EncodeToString(mac.Sum(nil)[:16]), Guest: true, Base: link.Base}
}

func cutLast(text, mark string) (before, after string, ok bool) {
	at := strings.LastIndex(text, mark)
	if at < 0 {
		return text, "", false
	}
	return text[:at], text[at+len(mark):], true
}
