// Гоняет через сервер поток, похожий на стрим, и считает потери:
// go run ./tests/load -to 192.168.1.5:3478 -login user:password -mbit 10 -viewers 3
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"
)

func main() {
	to := flag.String("to", "127.0.0.1:3478", "сервер")
	login := flag.String("login", "", "логин:пароль")
	mbit := flag.Float64("mbit", 10, "скорость одного стрима")
	viewers := flag.Int("viewers", 1, "сколько зрителей")
	long := flag.Duration("for", 15*time.Second, "сколько времени")
	flag.Parse()
	user, password, _ := strings.Cut(*login, ":")
	var group sync.WaitGroup
	for i := range *viewers {
		group.Go(func() { stream(i, *to, user, password, *mbit, *long) })
	}
	group.Wait()
}

func enter(to, user, password string) (net.PacketConn, func()) {
	conn, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		log.Fatal(err)
	}
	quiet := logging.NewDefaultLoggerFactory()
	quiet.DefaultLogLevel = logging.LogLevelDisabled
	client, err := turn.NewClient(&turn.ClientConfig{
		TURNServerAddr: to, STUNServerAddr: to, Conn: conn, Username: user, Password: password,
		Realm: "p2call", LoggerFactory: quiet,
	})
	if err == nil {
		err = client.Listen()
	}
	if err != nil {
		log.Fatal(err)
	}
	relay, err := client.Allocate()
	if err != nil {
		log.Fatal("место на сервере: ", err)
	}
	return relay, func() { relay.Close(); client.Close(); conn.Close() }
}

// stream: и стример, и зритель подключены к серверу, поэтому каждый пакет проходит через него дважды.
func stream(number int, to, user, password string, mbit float64, long time.Duration) {
	from, closeFrom := enter(to, user, password)
	defer closeFrom()
	viewer, closeViewer := enter(to, user, password)
	defer closeViewer()
	_, _ = viewer.WriteTo([]byte("hello"), from.LocalAddr())
	_, _ = from.WriteTo([]byte("hello"), viewer.LocalAddr())
	time.Sleep(500 * time.Millisecond)

	const size = 1200
	count := int(mbit * 1e6 / 8 / size * long.Seconds())
	delays := make([]time.Duration, 0, count)
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		data := make([]byte, 1600)
		_ = viewer.SetReadDeadline(time.Now().Add(long + 3*time.Second))
		for len(delays) < count {
			got, _, err := viewer.ReadFrom(data)
			if err != nil {
				return
			}
			if got == size {
				delays = append(delays, time.Since(start)-time.Duration(binary.BigEndian.Uint64(data)))
			}
		}
	}()
	packet := make([]byte, size)
	for i := range count {
		at := time.Duration(float64(long) * float64(i) / float64(count))
		if wait := at - time.Since(start); wait > time.Millisecond {
			time.Sleep(wait)
		}
		binary.BigEndian.PutUint64(packet, uint64(time.Since(start)))
		if _, err := from.WriteTo(packet, viewer.LocalAddr()); err != nil {
			log.Fatal(err)
		}
	}
	<-done
	sort.Slice(delays, func(i, j int) bool { return delays[i] < delays[j] })
	if len(delays) == 0 {
		fmt.Printf("зритель %d: ничего не дошло\n", number+1)
		return
	}
	fmt.Printf("зритель %d: %.0f Мбит/с, потеряно %.2f%%, задержка %v, худшая из сотни %v\n", number+1, mbit,
		100*float64(count-len(delays))/float64(count), delays[len(delays)/2].Round(100*time.Microsecond),
		delays[len(delays)*99/100].Round(100*time.Microsecond))
}
