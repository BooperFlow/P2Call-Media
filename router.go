package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

// router открывает порты на домашнем роутере по UPnP. Включает это только сам человек.
type router struct {
	control *url.URL
	service string
	local   netip.Addr
	// Внешний адрес, как его знает роутер. Если он домашний, до интернета есть ещё один роутер.
	outside netip.Addr
	ports   []int
	renewed time.Time
	failed  error
}

const lease = 3600

// askRouter открывает порты, продлевает их или, если это выключили, закрывает.
func (n *Node) askRouter(conf *Config) {
	n.mu.Lock()
	was := n.router
	n.mu.Unlock()
	if !conf.Router {
		if was != nil {
			was.close()
			n.setRouter(nil)
		}
		return
	}
	low, high := span(conf)
	local, ok := localIP()
	if !ok {
		return
	}
	if was != nil && was.failed == nil && was.local == local && time.Since(was.renewed) < 20*time.Minute {
		return
	}
	next, err := findRouter(local)
	if err == nil {
		ports := []int{conf.Port}
		for port := low; port <= high; port++ {
			ports = append(ports, port)
		}
		err = next.open(ports)
	}
	if err != nil {
		next = &router{local: local, failed: err}
		if was == nil || was.failed == nil {
			n.log.add("log_router_no", err.Error())
		}
	} else if was == nil || was.failed != nil {
		n.log.add("log_router_yes", "")
	}
	n.setRouter(next)
}

func (n *Node) setRouter(next *router) {
	n.mu.Lock()
	n.router = next
	n.mu.Unlock()
}

func (n *Node) routerFailed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.router == nil || n.router.failed != nil
}

// behindProvider — белого адреса нет: провайдер держит за своим роутером много людей сразу.
func (n *Node) behindProvider(external netip.Addr) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.router != nil && n.router.outside.IsValid() && n.router.outside != external
}

var plain = &http.Client{
	Timeout: 4 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func findRouter(local netip.Addr) (*router, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: local.AsSlice()})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	everyone := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	for _, kind := range []string{
		"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
		"urn:schemas-upnp-org:device:InternetGatewayDevice:2",
	} {
		ask := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " + kind + "\r\n\r\n"
		for range 2 {
			if _, err := conn.WriteToUDP([]byte(ask), everyone); err != nil {
				return nil, err
			}
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	data := make([]byte, 4096)
	tried := map[string]bool{}
	for {
		size, from, err := conn.ReadFromUDPAddrPort(data)
		if err != nil {
			return nil, errors.New("no router with UPnP answered")
		}
		head, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(data[:size])), nil)
		if err != nil {
			continue
		}
		place := head.Header.Get("Location")
		head.Body.Close()
		if tried[place] {
			continue
		}
		tried[place] = true
		if found, err := describe(place, from.Addr().Unmap()); err == nil {
			found.local = local
			found.outside = found.askOutside()
			return found, nil
		}
	}
}

type device struct {
	Services []struct {
		Type    string `xml:"serviceType"`
		Control string `xml:"controlURL"`
	} `xml:"serviceList>service"`
	Devices []device `xml:"deviceList>device"`
}

// describe читает описание роутера. Верим только тому, кто сам и ответил: иначе любой сосед по сети
// отправил бы нас с запросами куда захочет.
func describe(place string, from netip.Addr) (*router, error) {
	base, err := url.Parse(place)
	if err != nil {
		return nil, err
	}
	if base.Scheme != "http" || base.Hostname() != from.String() || !from.IsPrivate() {
		return nil, errors.New("strange description address")
	}
	got, err := plain.Get(base.String())
	if err != nil {
		return nil, err
	}
	defer got.Body.Close()
	var page struct {
		Device device `xml:"device"`
	}
	if err := xml.NewDecoder(io.LimitReader(got.Body, 1<<20)).Decode(&page); err != nil {
		return nil, err
	}
	queue := []device{page.Device}
	for steps := 0; len(queue) > 0 && steps < 50; steps++ {
		one := queue[0]
		queue = append(queue[1:], one.Devices...)
		for _, service := range one.Services {
			if !strings.Contains(service.Type, ":service:WANIPConnection:") &&
				!strings.Contains(service.Type, ":service:WANPPPConnection:") {
				continue
			}
			control, err := base.Parse(service.Control)
			if err == nil && control.Scheme == "http" && control.Hostname() == from.String() {
				return &router{control: control, service: service.Type}, nil
			}
		}
	}
	return nil, errors.New("not an internet router")
}

type soapFault struct{ code string }

func (f soapFault) Error() string { return "router refused, code " + f.code }

func (r *router) call(action string, args [][2]string) ([]byte, error) {
	var body bytes.Buffer
	fmt.Fprintf(&body, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:%s xmlns:u="`, action)
	_ = xml.EscapeText(&body, []byte(r.service))
	body.WriteString(`">`)
	for _, arg := range args {
		fmt.Fprintf(&body, "<%s>", arg[0])
		_ = xml.EscapeText(&body, []byte(arg[1]))
		fmt.Fprintf(&body, "</%s>", arg[0])
	}
	fmt.Fprintf(&body, "</u:%s></s:Body></s:Envelope>", action)
	ask, err := http.NewRequestWithContext(context.Background(), http.MethodPost, r.control.String(), &body)
	if err != nil {
		return nil, err
	}
	ask.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	ask.Header["SOAPAction"] = []string{`"` + r.service + "#" + action + `"`}
	got, err := plain.Do(ask)
	if err != nil {
		return nil, err
	}
	defer got.Body.Close()
	data, err := io.ReadAll(io.LimitReader(got.Body, 1<<16))
	if err != nil {
		return nil, err
	}
	if got.StatusCode != http.StatusOK {
		return nil, soapFault{between(data, "errorCode")}
	}
	return data, nil
}

// between достаёт простое поле из ответа.
func between(data []byte, tag string) string {
	_, rest, ok := bytes.Cut(data, []byte("<"+tag+">"))
	text, _, ok2 := bytes.Cut(rest, []byte("</"))
	if !ok || !ok2 || len(text) > 100 {
		return "?"
	}
	return strings.TrimSpace(string(text))
}

func (r *router) askOutside() netip.Addr {
	data, err := r.call("GetExternalIPAddress", nil)
	if err != nil {
		return netip.Addr{}
	}
	ip, _ := netip.ParseAddr(between(data, "NewExternalIPAddress"))
	return ip
}

func (r *router) open(ports []int) error {
	for i, port := range ports {
		if err := r.openOne(port); err != nil {
			r.close()
			return fmt.Errorf("port %d (%d/%d): %w", port, i+1, len(ports), err)
		}
		r.ports = append(r.ports, port)
	}
	r.renewed = time.Now()
	return nil
}

func (r *router) openOne(port int) error {
	ask := func(seconds int) error {
		_, err := r.call("AddPortMapping", [][2]string{
			{"NewRemoteHost", ""}, {"NewExternalPort", fmt.Sprint(port)}, {"NewProtocol", "UDP"},
			{"NewInternalPort", fmt.Sprint(port)}, {"NewInternalClient", r.local.String()},
			{"NewEnabled", "1"}, {"NewPortMappingDescription", "P2Call Media"},
			{"NewLeaseDuration", fmt.Sprint(seconds)},
		})
		return err
	}
	err := ask(lease)
	// Есть роутеры, которые открывают порт только насовсем.
	if fault := (soapFault{}); errors.As(err, &fault) && (fault.code == "725" || fault.code == "402") {
		err = ask(0)
	}
	return err
}

func (r *router) close() {
	for _, port := range r.ports {
		_, _ = r.call("DeletePortMapping", [][2]string{
			{"NewRemoteHost", ""}, {"NewExternalPort", fmt.Sprint(port)}, {"NewProtocol", "UDP"},
		})
	}
	r.ports = nil
}

// gateway — адрес роутера, если система его показывает.
func gateway() netip.Addr {
	table, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return netip.Addr{}
	}
	return readGateway(string(table))
}

func readGateway(table string) netip.Addr {
	for line := range strings.Lines(table) {
		cells := strings.Fields(line)
		if len(cells) < 3 || cells[1] != "00000000" {
			continue
		}
		raw, err := hex.DecodeString(cells[2])
		if err == nil && len(raw) == 4 {
			// Ядро пишет адрес числом, а не байтами по порядку.
			var ip [4]byte
			binary.NativeEndian.PutUint32(ip[:], binary.BigEndian.Uint32(raw))
			return netip.AddrFrom4(ip)
		}
	}
	return netip.Addr{}
}

// tellDuck сообщает duckdns.org новый адрес: имя в ссылках остаётся прежним.
func (n *Node) tellDuck(conf *Config, address netip.Addr) {
	page := url.URL{Scheme: "https", Host: "www.duckdns.org", Path: "/update", RawQuery: url.Values{
		"domains": {conf.DuckName}, "token": {conf.DuckToken}, "ip": {address.String()},
	}.Encode()}
	got, err := (&http.Client{Timeout: 15 * time.Second}).Get(page.String())
	if err != nil {
		// Сам текст ошибки называет адрес страницы, а в нём ключ.
		n.log.add("log_duck_no", "")
		return
	}
	defer got.Body.Close()
	said, _ := io.ReadAll(io.LimitReader(got.Body, 100))
	if strings.HasPrefix(string(said), "OK") {
		n.log.add("log_duck_yes", conf.DuckName+".duckdns.org")
	} else {
		n.log.add("log_duck_no", "")
	}
}
