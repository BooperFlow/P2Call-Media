package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

// Как до базы добираются. Ни домена, ни открытого порта у домашнего сервера нет, зато есть дорога, по
// которой ходят звонки. По ней же идёт QUIC: внутри него обычные HTTP и WebSocket. Сертификат у базы
// свой, и его отпечаток лежит в коде подключения, поэтому подменить её по пути нельзя.
//
// Пакет базы на дороге начинается с 0xC6. Мимо дороги её не видно вовсе. Описание — в PROTOCOL.md.

const (
	baseMark     = 0xC6
	baseProtocol = "p2call-base/1"
	baseStreams  = 64 // просьб сразу от одного приложения
	baseGuests   = 1500
)

// burrow — дорога глазами QUIC.
type burrow struct {
	mark  byte
	roads atomic.Pointer[Roads]
	inbox chan parcel
	done  chan struct{}
	once  sync.Once
}

func newBurrow(mark byte) *burrow {
	return &burrow{mark: mark, inbox: make(chan parcel, 2048), done: make(chan struct{})}
}

func (b *burrow) ReadFrom(data []byte) (int, net.Addr, error) {
	select {
	case one := <-b.inbox:
		return copy(data, one.data), net.UDPAddrFromAddrPort(one.from), nil
	case <-b.done:
		return 0, nil, net.ErrClosed
	}
}

func (b *burrow) WriteTo(data []byte, to net.Addr) (int, error) {
	at, ok := to.(*net.UDPAddr)
	if roads := b.roads.Load(); ok && roads != nil {
		place := at.AddrPort()
		roads.write(append([]byte{b.mark}, data...), netip.AddrPortFrom(place.Addr().Unmap(), place.Port()))
	}
	return len(data), nil
}

func (b *burrow) Close() error {
	b.once.Do(func() { close(b.done) })
	return nil
}

func (b *burrow) LocalAddr() net.Addr              { return &net.UDPAddr{IP: net.IPv4(240, 0, 0, 0)} }
func (b *burrow) SetDeadline(time.Time) error      { return nil }
func (b *burrow) SetReadDeadline(time.Time) error  { return nil }
func (b *burrow) SetWriteDeadline(time.Time) error { return nil }

// take принимает пакет с дороги.
func (b *burrow) take(data []byte, from netip.AddrPort) {
	select {
	case b.inbox <- parcel{append([]byte(nil), data...), from}:
	default: // очередь полна: QUIC повторит
	}
}

// Keeper — работающая база вместе со входом в неё.
type Keeper struct {
	base   *Base
	print  string // отпечаток сертификата
	burrow *burrow
	stop   func()
}

func (b *Base) certificate() (tls.Certificate, error) {
	if cert, key := b.about("cert"), b.about("cert_key"); cert != nil && key != nil {
		private, err := x509.ParsePKCS8PrivateKey(key)
		return tls.Certificate{Certificate: [][]byte{cert}, PrivateKey: private}, err
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	number, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, err
	}
	about := &x509.Certificate{
		SerialNumber: number, Subject: pkix.Name{CommonName: "P2Call"}, DNSNames: []string{"p2call.invalid"},
		// Верят ему по отпечатку, поэтому срок ничего не значит.
		NotBefore: time.Unix(1_700_000_000, 0), NotAfter: time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	cert, err := x509.CreateCertificate(rand.Reader, about, about, public, private)
	if err != nil {
		return tls.Certificate{}, err
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err == nil {
		err = b.setAbout("cert_key", key)
	}
	if err == nil {
		err = b.setAbout("cert", cert)
	}
	return tls.Certificate{Certificate: [][]byte{cert}, PrivateKey: private}, err
}

func openKeeper(dir string) (*Keeper, error) {
	base, err := openBase(dir)
	if err != nil {
		return nil, err
	}
	k := &Keeper{base: base, burrow: newBurrow(baseMark)}
	cert, err := base.certificate()
	if err != nil {
		base.close()
		return nil, err
	}
	sum := sha256.Sum256(cert.Certificate[0])
	k.print = base64.RawURLEncoding.EncodeToString(sum[:])
	conf := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{baseProtocol}, MinVersion: tls.VersionTLS13}
	k.stop, err = k.burrow.open(conf, base.about("cert_key"), base.handler())
	if err != nil {
		base.close()
		return nil, err
	}
	return k, nil
}

type streamKey struct{}

// open пускает по дороге тех, кто говорит на этом протоколе; `handler` отвечает им по HTTP.
func (b *burrow) open(conf *tls.Config, reset []byte, handler http.Handler) (stop func(), err error) {
	// Буферы у нас свои, и просить систему не о чем.
	_ = os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	transport := &quic.Transport{Conn: b}
	// После перезапуска приложения сразу узнают, что прежнего соединения больше нет.
	if reset != nil {
		key := quic.StatelessResetKey(sha256.Sum256(append([]byte("p2call base reset"), reset...)))
		transport.StatelessResetKey = &key
	}
	listener, err := transport.Listen(conf, &quic.Config{
		MaxIdleTimeout: 60 * time.Second, HandshakeIdleTimeout: 10 * time.Second, MaxIncomingStreams: baseStreams,
		MaxIncomingUniStreams: -1, InitialPacketSize: 1200, DisablePathMTUDiscovery: true,
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	streams := &streams{ready: make(chan net.Conn), done: ctx.Done()}
	web := &http.Server{
		Handler: handler, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10,
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, streamKey{}, conn)
		},
	}
	go func() { _ = web.Serve(streams) }()
	go b.accept(ctx, listener, streams)
	return func() {
		cancel()
		// Сначала дорога: иначе QUIC ждал бы с неё ещё одного пакета.
		_ = b.Close()
		_ = transport.Close()
		_ = web.Close()
	}, nil
}

func (b *burrow) accept(ctx context.Context, listener *quic.Listener, streams *streams) {
	var guests atomic.Int32
	for {
		conn, err := listener.Accept(ctx)
		if err != nil {
			return
		}
		if guests.Add(1) > baseGuests {
			guests.Add(-1)
			_ = conn.CloseWithError(1, "full")
			continue
		}
		go func() {
			defer guests.Add(-1)
			for {
				one, err := conn.AcceptStream(ctx)
				if err != nil {
					return
				}
				select {
				case streams.ready <- &stream{one, conn, b}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
}

func (k *Keeper) close() {
	k.stop() // пока вход открыт, HTTP не закроется
	k.base.close()
}

// stream делает из потока QUIC обычное соединение: дальше с ним работает библиотека HTTP.
type stream struct {
	*quic.Stream
	conn   *quic.Conn
	burrow *burrow
}

func (s *stream) LocalAddr() net.Addr { return s.conn.LocalAddr() }

// RemoteAddr — настоящий адрес человека. Канал дороги не годится: с новой дорогой он был бы другим, и
// пределы на вход считались бы заново.
func (s *stream) RemoteAddr() net.Addr {
	at, ok := s.conn.RemoteAddr().(*net.UDPAddr)
	if roads := s.burrow.roads.Load(); ok && roads != nil {
		return net.UDPAddrFromAddrPort(roads.real(at.AddrPort()))
	}
	return s.conn.RemoteAddr()
}

func (s *stream) Close() error {
	s.CancelRead(0)
	return s.Stream.Close()
}

type streams struct {
	ready chan net.Conn
	done  <-chan struct{}
}

func (s *streams) Accept() (net.Conn, error) {
	select {
	case one := <-s.ready:
		return one, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

func (s *streams) Close() error   { return nil }
func (s *streams) Addr() net.Addr { return &net.UDPAddr{} }

// ------------------------------------------------------------------ код подключения

// baseCode — то, что вставляют в P2Call: где база, чем её открыть и как узнать.
func baseCode(link *Link, host string, port int, key, print, title string) string {
	parts := struct {
		URL   string `json:"u"`
		Key   string `json:"k"`
		Print string `json:"c"`
		Title string `json:"n,omitempty"`
	}{"p2call://" + link.User + ":" + link.Password + "@" + net.JoinHostPort(host, itoa(port)), key, print, title}
	data, _ := json.Marshal(parts)
	return "p2call1." + base64.RawURLEncoding.EncodeToString(data)
}

// placeOf — имя базы для P2Call: оно подмешано в пароли, поэтому от адреса не зависит.
func placeOf(print string) string { return "p2call-" + print[:16] }
