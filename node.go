package main

import (
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"
)

const realm = "p2call"

// Node — сам медиасервер: TURN на одном порту и по порту на каждое соединение.
type Node struct {
	store *Store
	log   *Log

	mu     sync.Mutex
	server *turn.Server
	front  *front
	quiet  chan struct{}
	port   int
	relays map[int]*relay
	router *router
	base   atomic.Pointer[burrow] // вход в базу, если она включена
	post   atomic.Pointer[burrow] // и в почту групп

	external atomic.Pointer[netip.Addr]
	// Как порт сервера виден из интернета и одинаков ли он для всех: тогда к нам можно пробиться и без
	// открытых портов.
	outside  atomic.Pointer[netip.AddrPort]
	steady   atomic.Bool
	strict   atomic.Bool // порт для каждого свой: так бывает в мобильных сетях
	refused  atomic.Uint64
	checking sync.Mutex
	last     atomic.Pointer[Check]
	burnt    map[string]time.Time
	telling  sync.Mutex
	told     map[string]announced

	// Только для проверок: пускать к домашним адресам, ведь там все участники на одном компьютере.
	private bool
}

func newNode(store *Store, log *Log) *Node {
	return &Node{store: store, log: log, relays: map[int]*relay{}, burnt: map[string]time.Time{}, told: map[string]announced{}}
}

func (n *Node) running() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.server != nil
}

// start открывает порт и начинает отвечать. Внешний адрес ещё может быть неизвестен.
func (n *Node) start() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.server != nil {
		return nil
	}
	conf := n.store.get()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: conf.Port})
	if err != nil {
		return Fault("port_busy")
	}
	// Стрим приходит рывками, и маленький буфер терял бы кадры.
	_ = conn.SetReadBuffer(4 << 20)
	_ = conn.SetWriteBuffer(4 << 20)
	listener := newFront(conn)
	listener.roads = newRoads(n, conn)
	listener.air = newAir(n, func(data []byte, to netip.AddrPort) {
		if !listener.roads.write(data, to) {
			_, _ = conn.WriteToUDPAddrPort(data, to)
		}
	})
	n.port = conf.Port
	quiet := logging.NewDefaultLoggerFactory()
	quiet.DefaultLogLevel = logging.LogLevelDisabled
	server, err := turn.NewServer(turn.ServerConfig{
		Realm:         realm,
		LoggerFactory: quiet,
		AuthHandler: func(ask *turn.RequestAttributes) (string, []byte, bool) {
			link, ok := n.store.login(ask.Username)
			if !ok {
				n.refuse()
				return "", nil, false
			}
			return link.ID, turn.GenerateAuthKey(link.User, realm, link.Password), true
		},
		QuotaHandler: func(string, string, net.Addr) bool {
			if n.store.spent(time.Now()) {
				n.log.add("log_limit", "")
				return false
			}
			return true
		},
		EventHandler: turn.EventHandler{
			OnAllocationCreated: func(from, _ net.Addr, _, _, _ string, relayed net.Addr, _ int) { n.met(from, relayed) },
			OnAuth: func(_, _ net.Addr, _, user, _, _ string, good bool) {
				if !good && user != "" {
					n.refuse()
				}
			},
		},
		PacketConnConfigs: []turn.PacketConnConfig{
			{PacketConn: listener, RelayAddressGenerator: n, PermissionHandler: n.allowed},
			{PacketConn: listener.roads, RelayAddressGenerator: n, PermissionHandler: n.allowed},
		},
	})
	if err != nil {
		conn.Close()
		return err
	}
	n.server, n.front = server, listener
	for _, door := range []*burrow{n.base.Load(), n.post.Load()} {
		if door != nil {
			door.roads.Store(listener.roads)
		}
	}
	n.quiet = make(chan struct{})
	go listener.air.work(n.quiet)
	go listener.roads.work(n.quiet)
	n.log.add("log_started", "")
	return nil
}

func (n *Node) refuse() {
	// Одной строки на сотню попыток достаточно: журнал не должен расти от чужого перебора.
	if n.refused.Add(1)%100 == 1 {
		n.log.add("log_refused", "")
	}
}

func (n *Node) stop() {
	n.mu.Lock()
	server, router, door := n.server, n.router, n.front
	if server != nil {
		close(n.quiet)
	}
	n.server, n.front, n.router = nil, nil, nil
	n.mu.Unlock()
	if router != nil {
		router.close()
	}
	if door != nil {
		door.air.drop("")
		door.roads.drop("")
		_ = door.roads.Close()
	}
	if server != nil {
		_ = server.Close()
		n.log.add("log_stopped", "")
	}
	_ = n.store.flush()
}

func (n *Node) restart() error {
	n.stop()
	return n.start()
}

// drop рвёт соединения по отозванной ссылке: иначе она прожила бы до конца разговора.
func (n *Node) drop(id string) {
	for _, one := range n.all() {
		if one.link == id {
			one.Close()
		}
	}
	if door := n.door(); door != nil {
		door.air.drop(id)
		door.roads.drop(id)
	}
}

func (n *Node) all() []*relay {
	n.mu.Lock()
	defer n.mu.Unlock()
	list := make([]*relay, 0, len(n.relays))
	for _, one := range n.relays {
		list = append(list, one)
	}
	return list
}

// met запоминает, чьё устройство получило порт.
func (n *Node) met(from, relayed net.Addr) {
	who, ok := from.(*net.UDPAddr)
	port, good := relayed.(*net.UDPAddr)
	if !ok || !good {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if one := n.relays[port.Port]; one != nil {
		at := who.AddrPort()
		one.at.Store(&at)
	}
}

func (n *Node) active() map[string]int {
	active := map[string]int{}
	for _, one := range n.all() {
		active[one.link]++
	}
	return active
}

// span — порты, которые сейчас раздаём.
func span(conf *Config) (int, int) {
	if conf.Router && conf.Max-conf.Min+1 > routerPorts {
		return conf.Min, conf.Min + routerPorts - 1
	}
	return conf.Min, conf.Max
}

var closedNets = func() []netip.Prefix {
	list := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/3",
	}
	nets := make([]netip.Prefix, len(list))
	for i, text := range list {
		nets[i] = netip.MustParsePrefix(text)
	}
	return nets
}()

// public — обычный адрес из интернета, а не домашний и не служебный.
func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.Is4() {
		return false
	}
	for _, closed := range closedNets {
		if closed.Contains(ip) {
			return false
		}
	}
	return true
}

// allowed не пускает через сервер в его домашнюю сеть: к роутеру, принтеру и чужим компьютерам. Тому,
// кто и сам сидит в этой сети, она открыта и так, и двум домашним устройствам сервер помогает.
func (n *Node) allowed(client net.Addr, peer net.IP) bool {
	ip, ok := netip.AddrFromSlice(peer)
	if !ok || !ip.Unmap().Is4() {
		return false
	}
	ip = ip.Unmap()
	if public(ip) || n.private {
		return true
	}
	from, ok := client.(*net.UDPAddr)
	return ok && ip.IsPrivate() && neighbour(n.real(from.AddrPort()).Addr().Unmap())
}

func (n *Node) real(at netip.AddrPort) netip.AddrPort {
	if door := n.door(); door != nil {
		return door.roads.real(at)
	}
	return at
}

// neighbour — адрес из нашей же сети, а не роутер: за роутером, который подменяет адреса, прячутся
// все, кто пришёл из интернета.
func neighbour(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsPrivate() {
		return false
	}
	last := ip.As4()[3]
	return last != 1 && last != 254 && ip != gateway()
}

// Validate и дальше — то, что нужно библиотеке TURN, чтобы выдавать порты.
func (n *Node) Validate() error { return nil }

var errOnlyUDP = errors.New("only UDP is relayed")

func (n *Node) AllocateListener(turn.AllocateListenerConfig) (net.Listener, net.Addr, error) {
	return nil, nil, errOnlyUDP
}

func (n *Node) AllocateConn(turn.AllocateConnConfig) (net.Conn, error) { return nil, errOnlyUDP }

func (n *Node) AllocatePacketConn(ask turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	external := n.external.Load()
	if external == nil {
		return nil, nil, errors.New("external address is not known yet")
	}
	if ask.Network != "udp4" {
		return nil, nil, errOnlyUDP
	}
	conf := n.store.get()
	low, high := span(&conf)
	if n.taken() > high-low {
		n.evict(time.Now())
	}
	for _, shift := range rand.Perm(high - low + 1) {
		port := low + shift
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
		if err != nil {
			continue
		}
		_ = conn.SetReadBuffer(1 << 20)
		_ = conn.SetWriteBuffer(1 << 20)
		now := time.Now()
		one := &relay{UDPConn: conn, node: n, link: ask.UserID, port: port, since: now, pace: pace{when: now}}
		one.last.Store(now.UnixNano())
		n.mu.Lock()
		n.relays[port] = one
		n.mu.Unlock()
		return one, &net.UDPAddr{IP: external.AsSlice(), Port: port}, nil
	}
	n.log.add("log_full", "")
	return nil, nil, errors.New("no free ports")
}

func (n *Node) taken() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.relays)
}

// evict освобождает место, когда их не осталось. Приложение могло закрыться не попрощавшись, и порт
// за ним держится ещё десять минут; берём тот, что молчит дольше всех.
func (n *Node) evict(now time.Time) {
	var idle *relay
	for _, one := range n.all() {
		if now.Sub(time.Unix(0, one.last.Load())) > seatQuiet && (idle == nil || one.last.Load() < idle.last.Load()) {
			idle = one
		}
	}
	if idle != nil {
		idle.Close()
	}
}

// relay — порт одного соединения.
type relay struct {
	*net.UDPConn
	node  *Node
	link  string
	port  int
	bytes atomic.Uint64
	once  sync.Once

	// Для списка подключений: кто это, давно ли и сколько прошло всего.
	at    atomic.Pointer[netip.AddrPort]
	since time.Time
	total atomic.Uint64
	pace  pace
	last  atomic.Int64 // когда по нему что-то шло
}

// pace считает скорость между двумя взглядами на счётчик.
type pace struct {
	mu   sync.Mutex
	was  uint64
	when time.Time
	last float64
}

// rate — бит в секунду в обе стороны.
func (p *pace) rate(total uint64, now time.Time) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if passed := now.Sub(p.when); passed >= time.Second {
		p.last = float64(total-p.was) * 8 / passed.Seconds()
		p.was, p.when = total, now
	}
	return p.last
}

// add учитывает пакет: сервер его и получил, и отдал.
func (r *relay) add(size int) {
	r.bytes.Add(2 * uint64(size))
	r.total.Add(uint64(size))
	r.last.Store(time.Now().UnixNano())
}

func (r *relay) Close() error {
	err := net.ErrClosed
	r.once.Do(func() {
		n := r.node
		n.mu.Lock()
		delete(n.relays, r.port)
		n.mu.Unlock()
		err = r.UDPConn.Close()
		r.settle()
	})
	return err
}

// settle переносит насчитанное в общий счёт.
func (r *relay) settle() {
	if bytes := r.bytes.Swap(0); bytes > 0 {
		r.node.store.count(r.link, bytes, time.Now())
	}
}

func (n *Node) relayed(port int) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.relays[port] != nil
}

var home = netip.MustParseAddr("127.0.0.1")

// WriteTo отправляет собеседнику. Когда он подключён к этому же серверу, пакет не выпускаем наружу:
// вернуть его по внешнему адресу умеет не каждый роутер.
func (r *relay) WriteTo(data []byte, to net.Addr) (int, error) {
	peer, ok := to.(*net.UDPAddr)
	if !ok {
		return 0, errOnlyUDP
	}
	at := peer.AddrPort()
	at = netip.AddrPortFrom(at.Addr().Unmap(), at.Port())
	external := r.node.external.Load()
	if external != nil && at.Addr() == *external {
		switch {
		case r.node.relayed(int(at.Port())):
			at = netip.AddrPortFrom(home, at.Port())
		case !r.node.private:
			// Другие службы этого компьютера через сервер недоступны.
			return len(data), nil
		}
	}
	r.add(len(data))
	return r.UDPConn.WriteToUDPAddrPort(data, at)
}

func (r *relay) ReadFrom(data []byte) (int, net.Addr, error) {
	for {
		size, from, err := r.UDPConn.ReadFromUDPAddrPort(data)
		if err != nil {
			return size, nil, err
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		if from.Addr().IsLoopback() {
			external := r.node.external.Load()
			if external == nil || !r.node.relayed(int(from.Port())) {
				continue
			}
			from = netip.AddrPortFrom(*external, from.Port())
		}
		r.add(size)
		return size, net.UDPAddrFromAddrPort(from), nil
	}
}

// work следит за внешним адресом, роутером и счётчиками, пока не закроют done.
func (n *Node) work(done <-chan struct{}) {
	quick, slow := time.NewTicker(25*time.Second), time.NewTicker(5*time.Minute)
	defer quick.Stop()
	defer slow.Stop()
	for _, node := range beaconNodes {
		go n.hearKnocks(node, done)
	}
	n.refresh()
	if n.running() {
		n.check()
	}
	for {
		select {
		case <-done:
			return
		case now := <-quick.C:
			for _, one := range n.all() {
				one.settle()
			}
			door := n.door()
			if door != nil {
				door.air.settleAll()
			}
			if n.store.spent(now) {
				for _, one := range n.all() {
					one.Close()
				}
				if door != nil {
					door.air.drop("")
					door.roads.drop("")
				}
			}
			if err := n.store.flush(); err != nil {
				n.log.add("log_disk", err.Error())
			}
			// Адреса ещё нет — пробуем чаще. А есть — не даём роутеру забыть, что порт занят нами.
			if n.external.Load() == nil {
				n.refresh()
			} else {
				n.keepAlive()
			}
		case <-slow.C:
			n.refresh()
		}
	}
}

// refresh узнаёт внешний адрес и продлевает всё, что от него зависит.
func (n *Node) refresh() {
	if !n.running() {
		return
	}
	conf := n.store.get()
	n.askRouter(&conf)
	n.meetSix()
	address, ok := n.findExternal(&conf)
	if !ok {
		return
	}
	was := n.external.Swap(&address)
	if was == nil || *was != address {
		n.log.add("log_address", address.String())
		for _, one := range n.all() {
			one.Close()
		}
		if conf.DuckName != "" {
			n.tellDuck(&conf, address)
		}
	}
	go n.announce(&conf, address)
}
