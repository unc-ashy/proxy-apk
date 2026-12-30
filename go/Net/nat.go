// Package nat helps people outside your Wi-Fi reach the proxy running on your
// own PC:
//
//   - PublicIP finds the address friends have to use.
//   - OpenPorts asks your router (UPnP) to forward the proxy and website ports
//     to this PC, so you do not have to log in to the router.
//   - OpenFirewall allows the ports through Windows Defender Firewall.
//
// Only the standard library is used.
package nat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Mapping is one port to open.
type Mapping struct {
	Proto string // "UDP" or "TCP"
	Port  int
	Desc  string
}

var (
	ssdpAddr   = "239.255.255.250:1900"
	ipServices = []string{"https://api.ipify.org", "https://checkip.amazonaws.com", "https://ifconfig.me/ip"}
)

// ---- public IP ----

// PublicIP asks an IP-echo service for the address the internet sees.
func PublicIP(ctx context.Context) (string, error) {
	var last error
	for _, u := range ipServices {
		c, cancel := context.WithTimeout(ctx, 4*time.Second)
		ip, err := fetchIP(c, u)
		cancel()
		if err == nil {
			return ip, nil
		}
		last = err
	}
	return "", last
}

func fetchIP(ctx context.Context, u string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 100))
	if err != nil {
		return "", err
	}
	ip := net.ParseIP(strings.TrimSpace(string(b)))
	if ip == nil {
		return "", fmt.Errorf("%s did not return an IP address", u)
	}
	return ip.String(), nil
}

// IsPrivate reports whether an address can not be reached from the internet
// (home LAN ranges and carrier-grade NAT 100.64.0.0/10).
func IsPrivate(ip string) bool {
	p := net.ParseIP(ip)
	if p == nil {
		return false
	}
	if p.IsPrivate() || p.IsLoopback() || p.IsLinkLocalUnicast() {
		return true
	}
	if v4 := p.To4(); v4 != nil && v4[0] == 100 && v4[1]&0xC0 == 64 {
		return true
	}
	return false
}

// LocalIP is this PC's address on the home network.
func LocalIP() string {
	c, err := net.Dial("udp4", "192.0.2.1:9") // no packet is sent
	if err != nil {
		return ""
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// ---- Windows firewall ----

// OpenFirewall allows the ports through Windows Defender Firewall. It needs an
// administrator; on other systems there is nothing to do (returns false, nil).
func OpenFirewall(maps []Mapping) (bool, error) {
	if runtime.GOOS != "windows" {
		return false, nil
	}
	for _, m := range maps {
		name := fmt.Sprintf("Ace Proxy %s %d", m.Proto, m.Port)
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+name).Run()
		out, err := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
			"name="+name, "dir=in", "action=allow", "protocol="+m.Proto,
			"localport="+strconv.Itoa(m.Port), "profile=any").CombinedOutput()
		if err != nil {
			return false, fmt.Errorf("netsh: %s", strings.TrimSpace(string(out)))
		}
	}
	return true, nil
}

// ---- UPnP (router port forwarding) ----

// Gateway is the router found with UPnP.
type Gateway struct {
	control    string // SOAP control URL
	service    string // WANIPConnection / WANPPPConnection service type
	Local      string // this PC's address towards the router
	ExternalIP string // the router's address on the internet side
}

type xmlService struct {
	Type    string `xml:"serviceType"`
	Control string `xml:"controlURL"`
}

type xmlDevice struct {
	Services []xmlService `xml:"serviceList>service"`
	Devices  []xmlDevice  `xml:"deviceList>device"`
}

type xmlRoot struct {
	URLBase string    `xml:"URLBase"`
	Device  xmlDevice `xml:"device"`
}

func (d xmlDevice) find() (xmlService, bool) {
	for _, s := range d.Services {
		if strings.Contains(s.Type, "WANIPConnection") || strings.Contains(s.Type, "WANPPPConnection") {
			return s, true
		}
	}
	for _, c := range d.Devices {
		if s, ok := c.find(); ok {
			return s, true
		}
	}
	return xmlService{}, false
}

// Discover looks for a UPnP router on the network (takes up to ~3 seconds).
func Discover(ctx context.Context) (*Gateway, error) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	dst, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		return nil, err
	}
	for _, st := range []string{
		"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
		"urn:schemas-upnp-org:service:WANIPConnection:1",
		"urn:schemas-upnp-org:service:WANPPPConnection:1",
	} {
		msg := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " + st + "\r\n\r\n"
		_, _ = conn.WriteToUDP([]byte(msg), dst)
	}
	deadline := time.Now().Add(3 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)

	tried := map[string]bool{}
	var lastErr error = fmt.Errorf("no UPnP router answered (UPnP may be switched off in the router)")
	buf := make([]byte, 4096)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return nil, lastErr
		}
		resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(buf[:n])), nil)
		if err != nil {
			continue
		}
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if loc == "" || tried[loc] {
			continue
		}
		tried[loc] = true
		g, err := fromLocation(ctx, loc)
		if err != nil {
			lastErr = err
			continue
		}
		return g, nil
	}
}

func fromLocation(ctx context.Context, loc string) (*Gateway, error) {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodGet, loc, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var root xmlRoot
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&root); err != nil {
		return nil, fmt.Errorf("router description: %w", err)
	}
	svc, ok := root.Device.find()
	if !ok {
		return nil, fmt.Errorf("the device at %s is not an internet router", loc)
	}
	base, err := url.Parse(loc)
	if err != nil {
		return nil, err
	}
	if root.URLBase != "" {
		if b, err := url.Parse(root.URLBase); err == nil {
			base = b
		}
	}
	ctl, err := base.Parse(svc.Control)
	if err != nil {
		return nil, err
	}
	g := &Gateway{control: ctl.String(), service: svc.Type}
	if ua, err := net.ResolveUDPAddr("udp4", ctl.Host); err == nil {
		if lc, err := net.DialUDP("udp4", nil, ua); err == nil {
			g.Local = lc.LocalAddr().(*net.UDPAddr).IP.String()
			lc.Close()
		}
	}
	if g.Local == "" {
		g.Local = LocalIP()
	}
	if out, err := g.call(ctx, "GetExternalIPAddress", nil); err == nil {
		g.ExternalIP = tag(out, "NewExternalIPAddress")
	}
	return g, nil
}

var (
	errCodeRe = regexp.MustCompile(`<errorCode>\s*(\d+)\s*</errorCode>`)
	errDescRe = regexp.MustCompile(`<errorDescription>([^<]*)</errorDescription>`)
)

type soapError struct {
	Code int
	Desc string
}

func (e *soapError) Error() string {
	return fmt.Sprintf("router refused it (error %d %s)", e.Code, e.Desc)
}

func tag(s, name string) string {
	re := regexp.MustCompile(`<` + name + `>([^<]*)</` + name + `>`)
	if m := re.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func (g *Gateway) call(ctx context.Context, action string, args [][2]string) (string, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&b, `<u:%s xmlns:u="%s">`, action, g.service)
	for _, a := range args {
		var esc bytes.Buffer
		_ = xml.EscapeText(&esc, []byte(a[1]))
		fmt.Fprintf(&b, "<%s>%s</%s>", a[0], esc.String(), a[0])
	}
	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)

	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodPost, g.control, strings.NewReader(b.String()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", fmt.Sprintf(`"%s#%s"`, g.service, action))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		se := &soapError{Desc: strings.TrimSpace(strconvDesc(body))}
		if m := errCodeRe.FindSubmatch(body); m != nil {
			se.Code, _ = strconv.Atoi(string(m[1]))
		}
		return "", se
	}
	return string(body), nil
}

func strconvDesc(body []byte) string {
	if m := errDescRe.FindSubmatch(body); m != nil {
		return string(m[1])
	}
	return ""
}

// Add forwards one port to this PC. lease 0 = permanent. It returns true when
// the router only allowed a timed lease, which must be renewed.
func (g *Gateway) Add(ctx context.Context, m Mapping) (timed bool, err error) {
	try := func(lease int) error {
		_, err := g.call(ctx, "AddPortMapping", [][2]string{
			{"NewRemoteHost", ""},
			{"NewExternalPort", strconv.Itoa(m.Port)},
			{"NewProtocol", m.Proto},
			{"NewInternalPort", strconv.Itoa(m.Port)},
			{"NewInternalClient", g.Local},
			{"NewEnabled", "1"},
			{"NewPortMappingDescription", m.Desc},
			{"NewLeaseDuration", strconv.Itoa(lease)},
		})
		return err
	}
	err = try(0)
	var se *soapError
	if asSoap(err, &se) {
		switch se.Code {
		case 718: // already mapped (maybe to an old address): replace it
			_, _ = g.call(ctx, "DeletePortMapping", [][2]string{
				{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(m.Port)}, {"NewProtocol", m.Proto}})
			err = try(0)
		case 725: // only timed leases allowed
			if err = try(3600); err == nil {
				return true, nil
			}
		}
	}
	return false, err
}

func asSoap(err error, target **soapError) bool {
	if se, ok := err.(*soapError); ok {
		*target = se
		return true
	}
	return false
}

// Report is the result of OpenPorts.
type Report struct {
	Err        error     // no router found / UPnP off
	Local      string    // this PC on the home network
	ExternalIP string    // the router's internet-side address
	Opened     []Mapping // forwarded
	Failed     map[string]error
}

// OpenPorts forwards the ports with UPnP and keeps timed leases alive until ctx ends.
func OpenPorts(ctx context.Context, maps []Mapping) Report {
	rep := Report{Failed: map[string]error{}}
	g, err := Discover(ctx)
	if err != nil {
		rep.Err = err
		return rep
	}
	rep.Local, rep.ExternalIP = g.Local, g.ExternalIP
	var timed []Mapping
	for _, m := range maps {
		t, err := g.Add(ctx, m)
		if err != nil {
			rep.Failed[fmt.Sprintf("%s %d", m.Proto, m.Port)] = err
			continue
		}
		rep.Opened = append(rep.Opened, m)
		if t {
			timed = append(timed, m)
		}
	}
	if len(timed) > 0 {
		go func() {
			t := time.NewTicker(30 * time.Minute)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					for _, m := range timed {
						_, _ = g.Add(ctx, m)
					}
				}
			}
		}()
	}
	return rep
}
