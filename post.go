package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
	"go.etcd.io/bbolt"
)

// Почта групп без базы. Участники переписываются напрямую, а письмо тому, кого нет в сети, кладут сюда
// запечатанным. P2Call называет такие письма бутылками и умеет передавать их и сам, через людей; сервер
// для него — ещё один попутчик, только он всегда на связи.
//
// На бутылке нет ни отправителя, ни получателя: лишь случайная с виду метка, которую поймут двое. Внутри
// лежит ключ, а снаружи написан его отпечаток. Кто назвал ключ, тот письмо прочёл, и бутылку можно
// выбросить. У каждой ссылки почта своя. Описание — в PROTOCOL.md.

const (
	postMark     = 0xC7
	postProtocol = "p2call-post/1"

	postLives   = 7 * 24 * time.Hour
	postBottles = 40000     // у одной ссылки
	postBytes   = 128 << 20 // тоже
	postBottle  = 256 << 10 // письмо короче, а сводка о большой группе бывает и такой
	postHops    = 6
	postPart    = 200 << 10 // столько помещается в одно слово
	postNames   = 1000
	postSockets = 400
	postQueue   = 512
	// Столько бутылок один человек кладёт подряд и столько — в минуту потом.
	postBurst = 4000
	postRate  = 600
)

// bottle — запечатанное письмо. Порядок полей в номере важен: по нему видно, что её не подменили.
type bottle struct {
	Salt  string `json:"salt"`
	Tag   string `json:"tag"`
	End   string `json:"end"`
	Until int64  `json:"until"`
	Hops  int    `json:"hops"`
	Data  string `json:"data"`
}

func shortPrint(text string) string {
	sum := sha256.Sum256([]byte(text))
	return base64.StdEncoding.EncodeToString(sum[:16])
}

func (b *bottle) id() string {
	return shortPrint(fmt.Sprintf("p2call/mesh/1\n%s\n%s\n%s\n%d\n%s", b.Salt, b.Tag, b.End, b.Until, b.Data))
}

func endOf(key string) string { return shortPrint("p2call/mesh/end/1\n" + key) }

func (b *bottle) sound(now time.Time) bool {
	return len(b.Data) > 0 && len(b.Data) <= postBottle && len(b.Salt) == 24 && len(b.Tag) == 24 && len(b.End) == 24 &&
		b.Until > now.UnixMilli() && b.Until <= now.Add(postLives+time.Hour).UnixMilli() && b.Hops >= 0
}

// slot — то, что о бутылке помним, не читая диск.
type slot struct {
	Salt  string
	Tag   string
	End   string
	Until int64
	Size  int
}

type finish struct {
	key   string
	until int64
}

type shelf struct {
	bottles map[string]slot
	ended   map[string]finish // прочитанные, по отпечатку: кто не слышал, тому расскажем ключ
	size    int
	people  map[*mailer]bool
}

type mailer struct {
	socket *websocket.Conn
	out    chan []byte
	gone   func()
	purse  float64
	filled time.Time
}

// word — одно слово в обе стороны; поля те же, что у попутчиков P2Call.
type word struct {
	Kind  string            `json:"t"`
	Have  []string          `json:"have,omitempty"` // от человека: что у него есть
	List  [][3]string       `json:"list,omitempty"` // от сервера: номер, соль и метка. Своё человек узнает сам
	Want  []string          `json:"want,omitempty"`
	Ended []string          `json:"ended,omitempty"`
	Take  []json.RawMessage `json:"take,omitempty"`
	Kept  []string          `json:"kept,omitempty"` // от сервера: эти бутылки уже на диске
}

type Post struct {
	node   *Node
	disk   *bbolt.DB
	burrow *burrow
	stop   func()

	mu      sync.Mutex
	shelves map[string]*shelf
	sockets int
	certs   map[string]*tls.Certificate
}

func openPost(dir string, node *Node) (*Post, error) {
	disk, err := bbolt.Open(filepath.Join(dir, "post.db"), 0o600, &bbolt.Options{Timeout: 2 * time.Second, NoFreelistSync: true})
	if err != nil {
		return nil, err
	}
	p := &Post{node: node, disk: disk, burrow: newBurrow(postMark), shelves: map[string]*shelf{}, certs: map[string]*tls.Certificate{}}
	if err = p.load(); err == nil {
		api := http.NewServeMux()
		api.HandleFunc("GET /post/v1", p.serve)
		p.stop, err = p.burrow.open(&tls.Config{GetCertificate: p.certificate, NextProtos: []string{postProtocol}, MinVersion: tls.VersionTLS13}, nil, api)
	}
	if err != nil {
		disk.Close()
		return nil, err
	}
	node.attach(&node.post, p.burrow)
	return p, nil
}

func (p *Post) close() {
	p.node.attach(&p.node.post, nil)
	p.stop()
	p.mu.Lock()
	for _, shelf := range p.shelves {
		for one := range shelf.people {
			one.gone()
		}
	}
	p.mu.Unlock()
	_ = p.disk.Close()
}

// certificate — ключ сервера, выведенный из ссылки: P2Call знает его заранее и чужому не поверит.
func (p *Post) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	link, ok := p.linkOf(hello.Conn.RemoteAddr())
	if !ok {
		return nil, fmt.Errorf("нет такой ссылки")
	}
	seed := derive(link, "post")
	p.mu.Lock()
	defer p.mu.Unlock()
	if known := p.certs[string(seed)]; known != nil {
		return known, nil
	}
	private := ed25519.NewKeyFromSeed(seed)
	about := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "P2Call"}, DNSNames: []string{"p2call.invalid"},
		NotBefore: time.Unix(1_700_000_000, 0), NotAfter: time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	cert, err := x509.CreateCertificate(rand.Reader, about, about, private.Public(), private)
	if err != nil {
		return nil, err
	}
	made := &tls.Certificate{Certificate: [][]byte{cert}, PrivateKey: private}
	p.certs[string(seed)] = made
	return made, nil
}

// linkOf — по какой ссылке пришёл тот, кто сидит на дороге.
func (p *Post) linkOf(at net.Addr) (*Link, bool) {
	place, ok := at.(*net.UDPAddr)
	roads := p.burrow.roads.Load()
	if !ok || roads == nil {
		return nil, false
	}
	id := roads.linkAt(place.AddrPort().Addr().Unmap())
	conf := p.node.store.get()
	for i := range conf.Links {
		if conf.Links[i].ID == id && id != "" {
			return &conf.Links[i], true
		}
	}
	return nil, false
}

// ------------------------------------------------------------------ диск

func (p *Post) load() error {
	now := time.Now().UnixMilli()
	links := map[string]bool{}
	for _, link := range p.node.store.get().Links {
		links[link.ID] = true
	}
	return p.disk.Update(func(tx *bbolt.Tx) error {
		var old [][]byte
		if err := tx.ForEach(func(name []byte, _ *bbolt.Bucket) error {
			if !links[string(name)] {
				old = append(old, slices.Clone(name))
			}
			return nil
		}); err != nil {
			return err
		}
		// Ссылку удалили — и письма по ней больше никто не заберёт.
		for _, name := range old {
			if err := tx.DeleteBucket(name); err != nil {
				return err
			}
		}
		for id := range links {
			bucket := tx.Bucket([]byte(id))
			if bucket == nil {
				continue
			}
			shelf := p.shelf(id)
			var spoiled [][]byte
			if err := bucket.ForEach(func(name, data []byte) error {
				var one bottle
				if json.Unmarshal(data, &one) != nil || one.Until <= now {
					spoiled = append(spoiled, slices.Clone(name))
					return nil
				}
				shelf.bottles[string(name)] = slot{one.Salt, one.Tag, one.End, one.Until, len(data)}
				shelf.size += len(data)
				return nil
			}); err != nil {
				return err
			}
			for _, name := range spoiled {
				if err := bucket.Delete(name); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (p *Post) shelf(link string) *shelf {
	one := p.shelves[link]
	if one == nil {
		one = &shelf{bottles: map[string]slot{}, ended: map[string]finish{}, people: map[*mailer]bool{}}
		p.shelves[link] = one
	}
	return one
}

// write кладёт новые бутылки и выбрасывает лишние одной записью.
func (p *Post) write(link string, put map[string][]byte, drop []string) error {
	if len(put) == 0 && len(drop) == 0 {
		return nil
	}
	return p.disk.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(link))
		for id, data := range put {
			if err == nil {
				err = bucket.Put([]byte(id), data)
			}
		}
		for _, id := range drop {
			if err == nil {
				err = bucket.Delete([]byte(id))
			}
		}
		return err
	})
}

// sweep забывает просроченное. Место кончилось — уступают те, кому и так осталось меньше всех.
func (s *shelf) sweep(now int64) (drop []string) {
	forget := func(id string) {
		s.size -= s.bottles[id].Size
		delete(s.bottles, id)
		drop = append(drop, id)
	}
	for id, one := range s.bottles {
		if one.Until <= now {
			forget(id)
		}
	}
	for end, one := range s.ended {
		if one.until <= now {
			delete(s.ended, end)
		}
	}
	if len(s.bottles) > postBottles || s.size > postBytes {
		ids := make([]string, 0, len(s.bottles))
		for id := range s.bottles {
			ids = append(ids, id)
		}
		slices.SortFunc(ids, func(a, b string) int { return cmp.Compare(s.bottles[a].Until, s.bottles[b].Until) })
		// С запасом, чтобы не перебирать всё на каждой новой.
		for _, id := range ids {
			if len(s.bottles) <= postBottles*9/10 && s.size <= postBytes*9/10 {
				break
			}
			forget(id)
		}
	}
	return drop
}

// ------------------------------------------------------------------ разговор

func (p *Post) serve(w http.ResponseWriter, r *http.Request) {
	conn, _ := r.Context().Value(streamKey{}).(*stream)
	if conn == nil {
		respond(w, nil, denied("road"))
		return
	}
	link, ok := p.linkOf(conn.conn.RemoteAddr())
	if !ok {
		respond(w, nil, denied("link"))
		return
	}
	p.mu.Lock()
	full := p.sockets >= postSockets
	if !full {
		p.sockets++
	}
	p.mu.Unlock()
	if full {
		respond(w, nil, &Trouble{503, "full", "full"})
		return
	}
	defer func() { p.mu.Lock(); p.sockets--; p.mu.Unlock() }()
	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	socket.SetReadLimit(512 << 10)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	me := &mailer{socket: socket, out: make(chan []byte, postQueue), gone: stop, purse: postBurst, filled: time.Now()}
	p.meet(link.ID, me)
	defer p.leave(link.ID, me)
	go func() {
		defer stop()
		for {
			select {
			case text := <-me.out:
				wait, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := socket.Write(wait, websocket.MessageText, text)
				cancel()
				if err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		wait, cancel := context.WithTimeout(ctx, 90*time.Second)
		_, data, err := socket.Read(wait)
		cancel()
		if err != nil {
			return
		}
		// Ссылку могли удалить, пока человек на связи.
		if now, ok := p.linkOf(conn.conn.RemoteAddr()); !ok || now.ID != link.ID {
			return
		}
		var said word
		if json.Unmarshal(data, &said) != nil || p.hear(link.ID, me, &said) != nil {
			return
		}
	}
}

func (me *mailer) tell(said word) {
	said.Kind = "mesh"
	text, err := json.Marshal(said)
	if err != nil {
		return
	}
	select {
	case me.out <- text:
	default: // не успевает: переподключится и сверится заново
		me.gone()
	}
}

func (s *shelf) line(id string) [3]string {
	return [3]string{id, s.bottles[id].Salt, s.bottles[id].Tag}
}

func chunks[T any](names []T, say func([]T)) {
	for part := range slices.Chunk(names, postNames) {
		say(part)
	}
}

// meet: вошедшему говорим, что дошло и что лежит.
func (p *Post) meet(link string, me *mailer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	shelf := p.shelf(link)
	drop := shelf.sweep(time.Now().UnixMilli())
	_ = p.write(link, nil, drop)
	shelf.people[me] = true
	ended, have := make([]string, 0, len(shelf.ended)), make([][3]string, 0, len(shelf.bottles))
	for _, one := range shelf.ended {
		ended = append(ended, one.key)
	}
	for id := range shelf.bottles {
		have = append(have, shelf.line(id))
	}
	chunks(ended, func(part []string) { me.tell(word{Ended: part}) })
	chunks(have, func(part [][3]string) { me.tell(word{List: part}) })
}

func (p *Post) leave(link string, me *mailer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.shelf(link).people, me)
}

func (me *mailer) pay(now time.Time) bool {
	me.purse = min(postBurst, me.purse+now.Sub(me.filled).Minutes()*postRate)
	me.filled = now
	if me.purse < 1 {
		return false
	}
	me.purse--
	return true
}

func (p *Post) hear(link string, me *mailer, said *word) error {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	shelf := p.shelf(link)
	others := func(news word) {
		for one := range shelf.people {
			if one != me {
				one.tell(news)
			}
		}
	}
	put, drop := map[string][]byte{}, []string{}
	var fresh [][3]string
	var ended, taken []string
	for _, raw := range said.Take {
		var one bottle
		if json.Unmarshal(raw, &one) != nil || !one.sound(now) {
			continue
		}
		one.Hops = min(one.Hops, postHops)
		id := one.id()
		if _, known := shelf.bottles[id]; known {
			taken = append(taken, id)
			continue
		}
		if _, read := shelf.ended[one.End]; read {
			continue
		}
		// Кто кладёт слишком много сразу, тому не отвечаем «принято», и он предложит снова.
		if !me.pay(now) {
			break
		}
		data, err := json.Marshal(one)
		if err != nil {
			return err
		}
		put[id] = data
		taken = append(taken, id)
		shelf.bottles[id] = slot{one.Salt, one.Tag, one.End, one.Until, len(data)}
		shelf.size += len(data)
		if one.Hops > 0 {
			fresh = append(fresh, shelf.line(id))
		}
	}
	// Ключ незнакомой бутылки не запоминаем: иначе сюда писали бы что угодно.
	keys := map[string]string{}
	for _, key := range said.Ended {
		if len(key) < 64 {
			keys[endOf(key)] = key
		}
	}
	if len(keys) > 0 {
		for id, one := range shelf.bottles {
			key, ok := keys[one.End]
			if !ok {
				continue
			}
			if _, just := put[id]; just {
				delete(put, id)
			} else {
				drop = append(drop, id)
			}
			shelf.size -= one.Size
			delete(shelf.bottles, id)
			shelf.ended[one.End] = finish{key, one.Until}
			ended = append(ended, key)
		}
	}
	for _, id := range shelf.sweep(now.UnixMilli()) {
		delete(put, id)
		drop = append(drop, id)
	}
	if err := p.write(link, put, drop); err != nil {
		p.node.log.add("failed", err.Error())
		return err
	}
	chunks(taken, func(part []string) { me.tell(word{Kept: part}) })
	chunks(ended, func(part []string) { others(word{Ended: part}) })
	chunks(fresh, func(part [][3]string) { others(word{List: part}) })

	var want []string
	for _, id := range said.Have {
		if _, known := shelf.bottles[id]; !known && len(id) == 24 {
			want = append(want, id)
		}
	}
	chunks(want, func(part []string) { me.tell(word{Want: part}) })
	return p.give(link, shelf, me, said.Want)
}

// give отдаёт то, что просят, словами посильной длины.
func (p *Post) give(link string, shelf *shelf, me *mailer, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return p.disk.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(link))
		if bucket == nil {
			return nil
		}
		var part []json.RawMessage
		size := 0
		send := func() {
			if len(part) > 0 {
				me.tell(word{Take: part})
			}
			part, size = nil, 0
		}
		for _, id := range ids {
			if _, known := shelf.bottles[id]; !known {
				continue
			}
			data := slices.Clone(bucket.Get([]byte(id)))
			if size+len(data) > postPart {
				send()
			}
			part, size = append(part, data), size+len(data)
		}
		send()
		return nil
	})
}
