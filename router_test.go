package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
)

// fakeRouter ведёт себя как домашний роутер: помнит открытые порты.
type fakeRouter struct {
	mu   sync.Mutex
	open map[string]string
	// Открывать порты умеет только насовсем.
	forever bool
	// С какого порта отказывать.
	stubborn string
}

func (f *fakeRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/desc.xml" {
		fmt.Fprint(w, `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device><deviceList><device><deviceList><device><serviceList><service>
<serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/control</controlURL></service></serviceList></device></deviceList></device></deviceList></device></root>`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	port := between(body, "NewExternalPort")
	refuse := func(code int) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "<s:Envelope><errorCode>%d</errorCode></s:Envelope>", code)
	}
	switch action := r.Header.Get("SOAPAction"); {
	case strings.Contains(action, "#AddPortMapping"):
		if f.forever && between(body, "NewLeaseDuration") != "0" {
			refuse(725)
			return
		}
		if port == f.stubborn {
			refuse(718)
			return
		}
		f.open[port] = between(body, "NewInternalClient")
	case strings.Contains(action, "#DeletePortMapping"):
		delete(f.open, port)
	case strings.Contains(action, "#GetExternalIPAddress"):
		fmt.Fprint(w, "<NewExternalIPAddress>93.184.216.34</NewExternalIPAddress>")
	default:
		refuse(401)
	}
}

func useRouter(t *testing.T, fake *fakeRouter) (*router, netip.Addr) {
	t.Helper()
	local, ok := localIP()
	if !ok || !local.IsPrivate() {
		t.Skip("компьютер не в домашней сети")
	}
	fake.open = map[string]string{}
	listener, err := net.Listen("tcp4", local.String()+":0")
	if err != nil {
		t.Fatal(err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: fake}}
	server.Start()
	t.Cleanup(server.Close)
	found, err := describe(server.URL+"/desc.xml", local)
	if err != nil {
		t.Fatal(err)
	}
	found.local = local
	return found, local
}

func TestRouterOpensAndClosesPorts(t *testing.T) {
	for _, forever := range []bool{false, true} {
		fake := &fakeRouter{forever: forever}
		found, local := useRouter(t, fake)
		if got := found.askOutside().String(); got != "93.184.216.34" {
			t.Fatal(got)
		}
		if err := found.open([]int{3478, 49160, 49161}); err != nil {
			t.Fatal(err)
		}
		if len(fake.open) != 3 || fake.open["49160"] != local.String() {
			t.Fatal(fake.open)
		}
		found.close()
		if len(fake.open) != 0 {
			t.Fatal("порты остались открытыми:", fake.open)
		}
	}
}

func TestStubbornRouterIsLeftClean(t *testing.T) {
	fake := &fakeRouter{stubborn: "49161"}
	found, _ := useRouter(t, fake)
	if err := found.open([]int{3478, 49160, 49161}); err == nil || !strings.Contains(err.Error(), "718") {
		t.Fatal(err)
	}
	if len(fake.open) != 0 {
		t.Fatal("открыта половина портов:", fake.open)
	}
}

func TestOnlyTheRouterItselfIsTrusted(t *testing.T) {
	router := netip.MustParseAddr("192.168.1.1")
	for _, place := range []string{"http://192.168.1.77/x", "http://example.com/", "file:///etc/passwd", "https://192.168.1.1/"} {
		if _, err := describe(place, router); err == nil || err.Error() != "strange description address" {
			t.Error(place, err)
		}
	}
	if _, err := describe("http://93.184.216.34/", netip.MustParseAddr("93.184.216.34")); err == nil {
		t.Error("поверили чужому из интернета")
	}
}
