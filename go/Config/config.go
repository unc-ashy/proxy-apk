// Package config loads config.json (server profiles).
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type Profile struct {
	Address string `json:"address"` // host:port of the real server
	Own     bool   `json:"own"`     // true = your own server (enables automation modules)
}

// Web is the Ace website that hosts the account list and the Verify ID page.
type Web struct {
	Enabled    *bool    `json:"enabled,omitempty"`    // default true; false = old single-account mode
	Listen     string   `json:"listen"`               // where the site listens, default 0.0.0.0:8080
	ProxyIP    string   `json:"proxyIp"`              // address players type in Minecraft (shown on the site); "" = the host the site was opened on
	SiteURL    string   `json:"siteUrl"`              // what the in-game kick message tells players to open; "" = built from proxyIp + listen
	TLSCert    string   `json:"tlsCert,omitempty"`    // optional: serve https
	TLSKey     string   `json:"tlsKey,omitempty"`     //
	TrustProxy bool     `json:"trustProxy,omitempty"` // only behind your own reverse proxy: read X-Forwarded-For
	Logins     []string `json:"logins"`               // sha256 of "username:password" (add with: go run . webuser add <name> <password>)
}

// DemoLogin is the sha256 of the "testing period" login that was built into
// Ace.html. Remove it from config.json once you have your own logins.
const DemoLogin = "5cc0259e5a1a8a10eaef10286e6e5402221595558ce92df379a2c98b84dccd55"

// Network controls what the proxy does so people outside your Wi-Fi can join.
type Network struct {
	Upnp     *bool `json:"upnp,omitempty"`     // ask the router to forward the ports (default true)
	Firewall *bool `json:"firewall,omitempty"` // open the ports in Windows Firewall (default true, needs start.bat as administrator)
}

// UpnpOn / FirewallOn: both default to on.
func (n Network) UpnpOn() bool     { return n.Upnp == nil || *n.Upnp }
func (n Network) FirewallOn() bool { return n.Firewall == nil || *n.Firewall }

type Config struct {
	Active   string             `json:"active"`
	Profiles map[string]Profile `json:"profiles"`
	Web      Web                `json:"web"`
	Network  Network            `json:"network"`
}

// On reports whether the website + verification is used.
func (w Web) On() bool { return w.Enabled == nil || *w.Enabled }

const Path = "config.json"

func defaults() *Config {
	return &Config{
		Active: "lifeboat",
		Profiles: map[string]Profile{
			"lifeboat": {Address: "mco.lbsg.net:19132", Own: false},
			"own":      {Address: "YOUR_IP:19132", Own: true},
		},
		Web: Web{Listen: "0.0.0.0:8080", Logins: []string{DemoLogin}},
	}
}

// Load reads config.json, creating it with defaults if it does not exist.
func Load() (*Config, error) {
	data, err := os.ReadFile(Path)
	if err != nil {
		c := defaults()
		b, _ := json.MarshalIndent(c, "", "  ")
		_ = os.WriteFile(Path, b, 0644)
		return c, nil
	}
	c := new(Config)
	if err := json.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if c.Web.Listen == "" {
		c.Web.Listen = "0.0.0.0:8080"
	}
	if len(c.Web.Logins) == 0 && c.Web.On() {
		c.Web.Logins = []string{DemoLogin} // nobody could sign in otherwise
	}
	return c, nil
}

// Save writes config.json.
func (c *Config) Save() error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(Path, b, 0o644)
}

// SiteAddress is what the in-game kick message tells players to open.
func (w Web) SiteAddress() string {
	if w.SiteURL != "" {
		return strings.TrimRight(w.SiteURL, "/")
	}
	scheme, host := "http", w.ProxyIP
	if w.TLSCert != "" {
		scheme = "https"
	}
	if host == "" {
		host = "YOUR_IP"
	}
	if i := strings.LastIndex(w.Listen, ":"); i >= 0 {
		port := w.Listen[i+1:]
		if !(scheme == "http" && port == "80") && !(scheme == "https" && port == "443") {
			host += ":" + port
		}
	}
	return scheme + "://" + host
}

// Pick returns the named profile. Lifeboat addresses can never be "own".
func (c *Config) Pick(name string) (string, Profile, error) {
	for k, p := range c.Profiles {
		if !strings.EqualFold(k, name) {
			continue
		}
		if strings.Contains(p.Address, "YOUR_IP") {
			return k, p, fmt.Errorf("edit config.json: set the address of profile %q first", k)
		}
		if strings.Contains(strings.ToLower(p.Address), "q") {
			p.Own = false
		}
		return k, p, nil
	}
	return "", Profile{}, fmt.Errorf("profile %q not found in config.json", name)
}
