package nat

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRouter is a UPnP internet gateway: SSDP answer + device XML + SOAP.
type fakeRouter struct {
	mu        sync.Mutex
	adds      []string // "UDP 19132 -> 192.168.1.5"
	onlyTimed bool     // refuse lease 0 (error 725)
	conflict  bool     // first add answers 718
	deleted   []string
	srv       *httptest.Server
	udp       *net.UDPConn
}

func newRouter(t *testing.T) *fakeRouter {
	r := &fakeRouter{}
	mux := http.NewServeMux()
	mux.HandleFunc("/desc.xml", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>
<deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
<deviceList><device><deviceType>urn:schemas-upnp-org:device:WANDevice:1</deviceType><deviceList><device>
<deviceType>urn:schemas-upnp-org:device:WANConnectionDevice:1</deviceType><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/ctl/IPConn</controlURL></service>
</serviceList></device></deviceList></device></deviceList></device></root>`)
	})
	mux.HandleFunc("/ctl/IPConn", func(w http.ResponseWriter, req *http.Request) {
		buf := make([]byte, 4096)
		n, _ := req.Body.Read(buf)
		body := string(buf[:n])
		act := req.Header.Get("SOAPAction")
		r.mu.Lock()
		defer r.mu.Unlock()
		fail := func(code int, desc string) {
			w.WriteHeader(500)
			fmt.Fprintf(w, `<s:Envelope><s:Body><s:Fault><detail><UPnPError><errorCode>%d</errorCode><errorDescription>%s</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code, desc)
		}
		switch {
		case strings.Contains(act, "GetExternalIPAddress"):
			fmt.Fprint(w, `<s:Envelope><s:Body><u:GetExternalIPAddressResponse><NewExternalIPAddress>203.0.113.7</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>`)
		case strings.Contains(act, "DeletePortMapping"):
			r.deleted = append(r.deleted, tag(body, "NewExternalPort"))
			r.conflict = false
			fmt.Fprint(w, `<s:Envelope><s:Body><u:DeletePortMappingResponse/></s:Body></s:Envelope>`)
		case strings.Contains(act, "AddPortMapping"):
			if r.conflict {
				fail(718, "ConflictInMappingEntry")
				return
			}
			if r.onlyTimed && tag(body, "NewLeaseDuration") == "0" {
				fail(725, "OnlyPermanentLeasesSupported")
				return
			}
			r.adds = append(r.adds, fmt.Sprintf("%s %s -> %s (lease %s)", tag(body, "NewProtocol"), tag(body, "NewExternalPort"), tag(body, "NewInternalClient"), tag(body, "NewLeaseDuration")))
			fmt.Fprint(w, `<s:Envelope><s:Body><u:AddPortMappingResponse/></s:Body></s:Envelope>`)
		default:
			fail(401, "Invalid Action")
		}
	})
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)

	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r.udp = udp
	t.Cleanup(func() { udp.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			_, from, err := udp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			resp := "HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=120\r\nLOCATION: " + r.srv.URL + "/desc.xml\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:1\r\n\r\n"
			_, _ = udp.WriteToUDP([]byte(resp), from)
		}
	}()
	ssdpAddr = udp.LocalAddr().String()
	return r
}

var wanted = []Mapping{{"UDP", 19132, "Ace Proxy"}, {"TCP", 8080, "Ace Website"}}

func TestOpenPorts(t *testing.T) {
	r := newRouter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep := OpenPorts(ctx, wanted)
	if rep.Err != nil || len(rep.Opened) != 2 || len(rep.Failed) != 0 {
		t.Fatalf("report: %+v", rep)
	}
	if rep.ExternalIP != "203.0.113.7" || rep.Local != "127.0.0.1" {
		t.Fatalf("addresses: %+v", rep)
	}
	if len(r.adds) != 2 || !strings.HasPrefix(r.adds[0], "UDP 19132 -> 127.0.0.1 (lease 0)") || !strings.HasPrefix(r.adds[1], "TCP 8080") {
		t.Fatalf("router got: %v", r.adds)
	}
}

func TestTimedLeaseFallback(t *testing.T) {
	r := newRouter(t)
	r.onlyTimed = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep := OpenPorts(ctx, wanted[:1])
	if len(rep.Opened) != 1 || !strings.Contains(r.adds[0], "lease 3600") {
		t.Fatalf("report %+v, router %v", rep, r.adds)
	}
}

func TestConflictIsReplaced(t *testing.T) {
	r := newRouter(t)
	r.conflict = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep := OpenPorts(ctx, wanted[:1])
	if len(rep.Opened) != 1 || len(r.deleted) != 1 || r.deleted[0] != "19132" {
		t.Fatalf("report %+v, deleted %v", rep, r.deleted)
	}
}

func TestNoRouter(t *testing.T) {
	// a port nobody answers on
	udp, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	ssdpAddr = udp.LocalAddr().String()
	defer udp.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	rep := OpenPorts(ctx, wanted)
	if rep.Err == nil || len(rep.Opened) != 0 {
		t.Fatalf("expected a clear error, got %+v", rep)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("discovery took too long")
	}
}

func TestPublicIP(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<html>nope</html>") }))
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "198.51.100.23\n") }))
	defer bad.Close()
	defer good.Close()
	old := ipServices
	ipServices = []string{bad.URL, good.URL}
	defer func() { ipServices = old }()
	ip, err := PublicIP(context.Background())
	if err != nil || ip != "198.51.100.23" {
		t.Fatalf("got %q %v", ip, err)
	}
}

func TestIsPrivate(t *testing.T) {
	for ip, want := range map[string]bool{
		"192.168.1.5": true, "10.0.0.2": true, "172.16.5.1": true, "100.64.1.1": true, "100.127.255.1": true,
		"100.128.0.1": false, "203.0.113.7": false, "8.8.8.8": false, "127.0.0.1": true, "": false,
	} {
		if IsPrivate(ip) != want {
			t.Errorf("IsPrivate(%q) = %v, want %v", ip, !want, want)
		}
	}
}
