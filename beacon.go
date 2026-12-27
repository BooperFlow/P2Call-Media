package main

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/coder/websocket"
	"golang.org/x/crypto/chacha20poly1305"
)

// Маяк: где сервер сейчас. Домашний адрес меняется, а ссылка остаётся прежней. Поэтому после каждой
// смены сервер оставляет записку с новым адресом на публичных узлах Nostr — тех же, через которые P2Call
// знакомит людей без аккаунтов. Записка зашифрована ключом из самой ссылки: прочитать её и даже узнать,
// чья она, может только тот, у кого есть ссылка. Описание — в PROTOCOL.md.

var beaconNodes = []string{
	"wss://nos.lol", "wss://relay.primal.net", "wss://relay.snort.social", "wss://nostr.mom", "wss://offchain.pub",
}

const (
	beaconKind  = 30078 // «данные приложения»: узел хранит последнюю запись
	beaconAgain = 24 * time.Hour
	beaconLives = 30 * 24 * time.Hour
)

type beaconKeys struct {
	sign *btcec.PrivateKey
	seal []byte
	name string
}

// derive выводит из ссылки отдельный ключ для каждого дела.
func derive(link *Link, what string) []byte {
	key, _ := hkdf.Key(sha256.New, []byte(link.User+":"+link.Password), []byte("p2call media address v1"), what, 32)
	return key
}

func keysOf(link *Link) (beaconKeys, error) {
	sign, _ := btcec.PrivKeyFromBytes(derive(link, "sign"))
	if sign.Key.IsZero() {
		return beaconKeys{}, errors.New("bad key")
	}
	return beaconKeys{sign, derive(link, "seal"), hex.EncodeToString(derive(link, "name")[:16])}, nil
}

// whereabouts — что внутри записки.
type whereabouts struct {
	External string `json:"external"`
	Local    string `json:"local,omitempty"`
	Six      string `json:"six,omitempty"`
	// Наша сеть меняет порт для каждого, кому мы пишем.
	Hard bool `json:"hard,omitempty"`
	// Сервер умеет прокладывать дороги.
	Road int   `json:"road,omitempty"`
	At   int64 `json:"at"`
}

// beaconEvent собирает подписанную запись по NIP-01.
func beaconEvent(link *Link, place whereabouts) ([]byte, string, error) {
	keys, err := keysOf(link)
	if err != nil {
		return nil, "", err
	}
	text, err := json.Marshal(place)
	if err != nil {
		return nil, "", err
	}
	box, err := chacha20poly1305.NewX(keys.seal)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, box.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", err
	}
	content := base64.StdEncoding.EncodeToString(box.Seal(nonce, nonce, text, []byte(keys.name)))
	public := hex.EncodeToString(schnorr.SerializePubKey(keys.sign.PubKey()))
	tags := [][]string{{"d", keys.name}, {"expiration", fmt.Sprint(place.At + int64(beaconLives.Seconds()))}}
	whole, err := json.Marshal([]any{0, public, place.At, beaconKind, tags, content})
	if err != nil {
		return nil, "", err
	}
	id := sha256.Sum256(whole)
	signature, err := schnorr.Sign(keys.sign, id[:])
	if err != nil {
		return nil, "", err
	}
	name := hex.EncodeToString(id[:])
	event, err := json.Marshal([]any{"EVENT", map[string]any{
		"id": name, "pubkey": public, "created_at": place.At, "kind": beaconKind, "tags": tags,
		"content": content, "sig": hex.EncodeToString(signature.Serialize()),
	}})
	return event, name, err
}

type announced struct {
	place string
	at    time.Time
}

// announce оставляет записки для ссылок, которым пора: адрес сменился или прошли сутки.
func (n *Node) announce(conf *Config, external netip.Addr) {
	local, ok := localIP()
	// У сервера с постоянным адресом или своим именем искать нечего.
	if !ok || local == external || conf.Silent || conf.Address != "" || conf.DuckName != "" || n.private {
		return
	}
	n.telling.Lock()
	defer n.telling.Unlock()
	port := itoa(conf.Port)
	place := whereabouts{External: net.JoinHostPort(external.String(), port), Hard: n.strict.Load(), Road: 1, At: time.Now().Unix()}
	if six, ok := n.sixAt(); ok {
		place.Six = six.String()
	}
	// Роутер мог выдать порту другой номер: снаружи виден именно он.
	if outside := n.outside.Load(); outside != nil && outside.Addr() == external && !conf.Router {
		place.External = outside.String()
	}
	if local.IsPrivate() {
		place.Local = net.JoinHostPort(local.String(), port)
	}
	now := fmt.Sprint(place.External, place.Local, place.Six, place.Hard)
	events, due := map[string][]byte{}, []string{}
	for i := range conf.Links {
		link := &conf.Links[i]
		who := link.User + ":" + link.Password
		if was := n.told[who]; was.place == now && time.Since(was.at) < beaconAgain {
			continue
		}
		event, id, err := beaconEvent(link, place)
		if err != nil {
			continue
		}
		events[id] = event
		due = append(due, who)
	}
	if len(events) == 0 {
		return
	}
	var group sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for _, node := range beaconNodes {
		group.Go(func() {
			if publish(node, events) == nil {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		})
	}
	group.Wait()
	// Хватило бы и одного узла, но они бывают недоступны. Не вышло ни с одним — повторим через пять минут.
	if taken == 0 {
		n.log.add("log_beacon_no", "")
		return
	}
	for _, who := range due {
		n.told[who] = announced{now, time.Now()}
	}
	n.log.add("log_beacon_yes", "")
}

// publish отдаёт записки одному узлу и ждёт, пока он примет все.
func publish(node string, events map[string][]byte) error {
	wait, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	socket, _, err := websocket.Dial(wait, node, nil)
	if err != nil {
		return err
	}
	defer socket.CloseNow()
	for _, event := range events {
		if err := socket.Write(wait, websocket.MessageText, event); err != nil {
			return err
		}
	}
	left := map[string]bool{}
	for id := range events {
		left[id] = true
	}
	for len(left) > 0 {
		_, data, err := socket.Read(wait)
		if err != nil {
			return err
		}
		var answer []any
		if json.Unmarshal(data, &answer) != nil || len(answer) < 3 || answer[0] != "OK" {
			continue
		}
		id, _ := answer[1].(string)
		if left[id] && answer[2] != true {
			return errors.New("refused")
		}
		delete(left, id)
	}
	_ = socket.Close(websocket.StatusNormalClosure, "")
	return nil
}
