package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func postAt(t *testing.T, dir string) (*Post, string) {
	store, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	post, err := openPost(dir, newNode(store, &Log{}))
	if err != nil {
		t.Fatal(err)
	}
	return post, store.get().Links[0].ID
}

func sit(post *Post, link string) *mailer {
	me := &mailer{out: make(chan []byte, postQueue), gone: func() {}, purse: postBurst, filled: time.Now()}
	post.meet(link, me)
	return me
}

// heard — всё, что человеку успели сказать.
func (me *mailer) heard(t *testing.T) (all word) {
	for {
		select {
		case text := <-me.out:
			var one word
			if err := json.Unmarshal(text, &one); err != nil || one.Kind != "mesh" {
				t.Fatalf("непонятное слово: %s", text)
			}
			all.List, all.Want = append(all.List, one.List...), append(all.Want, one.Want...)
			all.Ended, all.Take = append(all.Ended, one.Ended...), append(all.Take, one.Take...)
			all.Kept = append(all.Kept, one.Kept...)
		default:
			return
		}
	}
}

func letter(key, data string, lives time.Duration) (bottle, json.RawMessage) {
	text, _ := random(8)
	one := bottle{shortPrint(text), shortPrint("метка"), endOf(key), time.Now().Add(lives).UnixMilli(), 5, data}
	raw, _ := json.Marshal(one)
	return one, raw
}

func TestPostKeepsLettersUntilTheyAreRead(t *testing.T) {
	dir := t.TempDir()
	post, link := postAt(t, dir)
	anna, boris := sit(post, link), sit(post, link)
	one, raw := letter("ключ", strings.Repeat("a", 5000), time.Hour)
	if err := post.hear(link, anna, &word{Have: []string{one.id()}}); err != nil {
		t.Fatal(err)
	}
	if got := anna.heard(t).Want; !slices.Equal(got, []string{one.id()}) {
		t.Fatalf("незнакомую бутылку просим: %v", got)
	}
	_ = post.hear(link, anna, &word{Take: []json.RawMessage{raw}})
	if got := anna.heard(t).Kept; !slices.Equal(got, []string{one.id()}) {
		t.Fatalf("не сказали, что приняли: %v", got)
	}
	if got := boris.heard(t).List; !slices.Equal(got, [][3]string{{one.id(), one.Salt, one.Tag}}) {
		t.Fatalf("соседи о ней не узнали: %v", got)
	}
	post.close()

	// Сервер перезапустили, а письмо на месте.
	post, link = postAt(t, dir)
	vera := sit(post, link)
	if got := vera.heard(t).List; !slices.Equal(got, [][3]string{{one.id(), one.Salt, one.Tag}}) {
		t.Fatalf("после перезапуска лежит %v", got)
	}
	_ = post.hear(link, vera, &word{Want: []string{one.id(), "чужое"}})
	var back bottle
	if got := vera.heard(t).Take; len(got) != 1 || json.Unmarshal(got[0], &back) != nil || back != one {
		t.Fatal("отдали не то")
	}
	anna = sit(post, link)
	anna.heard(t)
	// Чужим ключом бутылку не выбросить, а о незнакомом не рассказывают.
	_ = post.hear(link, vera, &word{Ended: []string{"не тот"}})
	if len(anna.heard(t).Ended) != 0 || len(post.shelf(link).bottles) != 1 {
		t.Fatal("поверили чужому ключу")
	}
	_ = post.hear(link, vera, &word{Ended: []string{"ключ"}})
	if got := anna.heard(t).Ended; !slices.Equal(got, []string{"ключ"}) {
		t.Fatalf("отправитель не узнал, что письмо дошло: %v", got)
	}
	if shelf := post.shelf(link); len(shelf.bottles) != 0 || shelf.size != 0 {
		t.Fatal("прочитанное письмо осталось")
	}
	// Вернуть прочитанное нельзя, а опоздавший узнаёт о нём при входе.
	_ = post.hear(link, anna, &word{Take: []json.RawMessage{raw}})
	if len(post.shelf(link).bottles) != 0 {
		t.Fatal("прочитанное вернулось")
	}
	if got := sit(post, link).heard(t).Ended; !slices.Equal(got, []string{"ключ"}) {
		t.Fatal("опоздавшему не сказали")
	}
	post.close()
}

func TestPostRefusesOddLettersAndKeepsLinksApart(t *testing.T) {
	dir := t.TempDir()
	post, link := postAt(t, dir)
	defer post.close()
	me := sit(post, link)
	long, longRaw := letter("а", strings.Repeat("a", postBottle+1), time.Hour)
	_, old := letter("б", "a", -time.Hour)
	_, far := letter("в", "a", postLives+2*time.Hour)
	_, empty := letter("г", "", time.Hour)
	_ = post.hear(link, me, &word{Take: []json.RawMessage{longRaw, old, far, empty, json.RawMessage(`{"salt":1}`)}})
	if len(post.shelf(link).bottles) != 0 {
		t.Fatalf("приняли негодное: %s", long.id())
	}
	_, fine := letter("д", "a", time.Hour)
	_ = post.hear(link, me, &word{Take: []json.RawMessage{fine}})
	if got := sit(post, "другая").heard(t); len(got.List) != 0 {
		t.Fatal("почта одной ссылки видна по другой")
	}
	// Одному человеку не завалить почту.
	me.purse = 3
	var flood []json.RawMessage
	for range 50 {
		_, raw := letter("е", "a", time.Hour)
		flood = append(flood, raw)
	}
	_ = post.hear(link, me, &word{Take: flood})
	if got := len(post.shelf(link).bottles); got != 4 || len(me.heard(t).Kept) != 4 {
		t.Fatalf("лежит %d", got)
	}
}

func TestPostMakesRoomByDroppingTheOldest(t *testing.T) {
	shelf := &shelf{bottles: map[string]slot{}, ended: map[string]finish{"а": {"а", 5}}}
	for i := range postBottles + 1 {
		shelf.bottles[itoa(i)] = slot{"", "", "", int64(100 + i), 10}
		shelf.size += 10
	}
	drop := shelf.sweep(10)
	if len(shelf.bottles) != postBottles*9/10 || shelf.size != 10*len(shelf.bottles) || len(shelf.ended) != 0 {
		t.Fatalf("осталось %d", len(shelf.bottles))
	}
	if _, last := shelf.bottles[itoa(postBottles)]; !last || !slices.Contains(drop, "0") {
		t.Fatal("выбросили не самые старые")
	}
}

// Номер и отпечаток считает и P2Call: разойдутся — письма перестанут доходить.
func TestPostNamesMatchTheApp(t *testing.T) {
	one := bottle{"AAAAAAAAAAAAAAAAAAAAAA==", "AQEBAQEBAQEBAQEBAQEBAQ==", endOf("key"), 1800000000000, 3, "data"}
	if one.id() != "Hce9H6ktj782QUW4NsHV5w==" || one.End != "4xB/7VUvrKMFO6JQmQSgXA==" {
		t.Fatal("номер не тот")
	}
}
