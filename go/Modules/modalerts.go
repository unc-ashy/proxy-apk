package modules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Mod alerts
//
//	/.joinalerts modjoins [on|off]   warn when a moderator from the list is on the server
//	/.webhookalerts webhookurl <discord webhook url>
//	/.webhookalerts test | clear
//
// When a player whose in-game name is in mods.txt shows up in the player list
// (joins, or is already online when you connect) the proxy sends a red embed
//
//	Mod <name> was spotted in your server at <time>.
//
// to your Discord webhook, pinging @everyone. The webhook is saved in
// webhook.json (keep it private: anyone with the URL can post in your channel).
// mods.txt is created on first use with the default list - edit it to add or
// remove names (one per line, # = comment).
// ---------------------------------------------------------------------------

const (
	webhookFile = "webhook.json"
	modsFile    = "mods.txt"
)

var defaultMods = []string{
	"Fazide", "Felixdisc", "SaltOfficialTTV", "GDarksters", "ESTboy313", "Send sets",
	"Assasin1873821", "Dark soilder786", "Szlmon", "TheeRamichick", "Mich6367", "My1Legocraft",
	"qMahess", "ProTrojan8325", "Bon I 27 I", "Asdon505", "xoAeriee", "WelshDragon3741",
	"SanaChan6th", "ineptsky3255696", "TonyMarmot8279", "PastMantis8602", "GeeWhiizz",
	"ItsNotRust1", "Itzdoneromeo", "nesrada", "EchoShardss",
}

var alertCfg = struct {
	mu     sync.Mutex
	loaded bool
	url    string
	mods   map[string]string // normalised name -> name as written in the list
}{}

// normIGN makes names comparable: no colour codes, lower case, single spaces.
func normIGN(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(stripColors(s))), " ")
}

func loadAlertCfgLocked() {
	if alertCfg.loaded {
		return
	}
	alertCfg.loaded = true
	alertCfg.mods = map[string]string{}
	if b, err := os.ReadFile(webhookFile); err == nil {
		var w struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(b, &w) == nil {
			alertCfg.url = w.URL
		}
	}
	b, err := os.ReadFile(modsFile)
	if err != nil { // first use: write the default list so it can be edited
		var sb strings.Builder
		sb.WriteString("# Moderators the proxy warns you about (/.joinalerts modjoins).\n# One in-game name per line. Lines starting with # are ignored.\n")
		for _, m := range defaultMods {
			sb.WriteString(m + "\n")
		}
		_ = os.WriteFile(modsFile, []byte(sb.String()), 0o644)
		b = []byte(sb.String())
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		alertCfg.mods[normIGN(line)] = line
	}
}

// modDisplayName: is this player on the mod list? Returns the name as listed.
func modDisplayName(name string) (string, bool) {
	alertCfg.mu.Lock()
	defer alertCfg.mu.Unlock()
	loadAlertCfgLocked()
	d, ok := alertCfg.mods[normIGN(name)]
	return d, ok
}

func modCount() int {
	alertCfg.mu.Lock()
	defer alertCfg.mu.Unlock()
	loadAlertCfgLocked()
	return len(alertCfg.mods)
}

func webhookURL() string {
	alertCfg.mu.Lock()
	defer alertCfg.mu.Unlock()
	loadAlertCfgLocked()
	return alertCfg.url
}

var webhookRe = regexp.MustCompile(`^https://(?:(?:canary|ptb)\.)?discord(?:app)?\.com/api/webhooks/\d+/[A-Za-z0-9._-]+/?(?:\?[^\s]*)?$`)

func setWebhookURL(url string) error {
	url = strings.TrimSpace(url)
	if url != "" && !webhookRe.MatchString(url) {
		return fmt.Errorf("that is not a Discord webhook URL (it looks like https://discord.com/api/webhooks/<id>/<token>)")
	}
	alertCfg.mu.Lock()
	defer alertCfg.mu.Unlock()
	loadAlertCfgLocked()
	alertCfg.url = url
	if url == "" {
		_ = os.Remove(webhookFile)
		return nil
	}
	b, _ := json.Marshal(map[string]string{"url": url})
	return os.WriteFile(webhookFile, b, 0o600) // the URL is a secret
}

// ---- the Discord message ----

var mdEscape = strings.NewReplacer("\\", "\\\\", "*", "\\*", "_", "\\_", "~", "\\~", "|", "\\|", "`", "\\`", ">", "\\>")

// modPayload is the webhook body: @everyone above a red embed.
func modPayload(ign string, at time.Time) []byte {
	body := map[string]any{
		"username":         "Ace Proxy",
		"content":          "@everyone",
		"allowed_mentions": map[string]any{"parse": []string{"everyone"}},
		"embeds": []any{map[string]any{
			"description": fmt.Sprintf("Mod **%s** was spotted in your server at <t:%d:F>.", mdEscape.Replace(ign), at.Unix()),
			"color":       0xFF0000,
			"timestamp":   at.UTC().Format(time.RFC3339),
		}},
	}
	b, _ := json.Marshal(body)
	return b
}

var webhookClient = &http.Client{Timeout: 10 * time.Second}

// postWebhook sends the body, retrying once if Discord asks to slow down.
func postWebhook(url string, body []byte) error {
	for try := 0; try < 2; try++ {
		resp, err := webhookClient.Post(url, "application/json", bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("could not reach Discord")
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return nil
		case resp.StatusCode == http.StatusTooManyRequests && try == 0:
			var r struct {
				RetryAfter float64 `json:"retry_after"`
			}
			_ = json.Unmarshal(b, &r)
			if r.RetryAfter <= 0 || r.RetryAfter > 10 {
				r.RetryAfter = 2
			}
			time.Sleep(time.Duration(r.RetryAfter * float64(time.Second)))
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized:
			return fmt.Errorf("Discord says the webhook does not exist (HTTP %d) - was it deleted?", resp.StatusCode)
		default:
			return fmt.Errorf("Discord answered HTTP %d", resp.StatusCode)
		}
	}
	return fmt.Errorf("Discord is rate limiting the webhook")
}

func sendModWebhook(url, ign string, at time.Time) error {
	return postWebhook(url, modPayload(ign, at))
}

// ---- commands ----

func init() {
	Register(Command{
		Name:        ".webhookalerts",
		Description: "Discord webhook for the mod alerts",
		Usage:       [][]Param{{Lit("webhookurl"), StrArg("discord webhook url")}, {Lit("test")}, {Lit("clear")}},
		Run:         runWebhookAlerts,
	})
}

func runWebhookAlerts(c *Context) {
	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}
	switch arg {
	case "webhookurl", "url":
		if len(c.Args) < 2 {
			c.Err("Usage: /.webhookalerts webhookurl <discord webhook url>")
			return
		}
		if err := setWebhookURL(c.Args[1]); err != nil {
			c.Err("Webhook not saved: " + err.Error())
			return
		}
		c.Good("Webhook saved. Check it with /.webhookalerts test")
	case "test":
		url := webhookURL()
		if url == "" {
			c.Err("No webhook set yet: /.webhookalerts webhookurl <discord webhook url>")
			return
		}
		go func() {
			if err := sendModWebhook(url, "TestMod (this is a test)", time.Now()); err != nil {
				c.Err("Webhook test failed: " + err.Error())
				return
			}
			c.Good("Webhook test sent - look in your Discord channel")
		}()
	case "clear", "off":
		_ = setWebhookURL("")
		c.Err("Webhook removed")
	default:
		if webhookURL() == "" {
			c.Reply("No webhook set. Use /.webhookalerts webhookurl <discord webhook url>")
		} else {
			c.Reply("A webhook is set (/.webhookalerts test to check it, clear to remove it)")
		}
	}
}

// runModJoins is /.joinalerts modjoins [on|off].
func runModJoins(c *Context) {
	args := c.Args[1:]
	ja := &c.ja
	ja.mu.Lock()
	ja.init()
	on := !ja.modOn
	if len(args) > 0 {
		switch strings.ToLower(args[0]) {
		case "on":
			on = true
		case "off":
			on = false
		}
	}
	ja.modOn = on
	ja.modHere = map[string]bool{}
	ja.mu.Unlock()

	c.Toggled("ModJoins", strconv.Itoa(modCount())+" mods", on)
	if !on {
		return
	}
	if webhookURL() == "" {
		c.Err("No Discord webhook set yet: /.webhookalerts webhookurl <discord webhook url>")
	}
	// mods that are already online count as spotted
	c.mu.Lock()
	names := make([]string, 0, len(c.players))
	for _, n := range c.players {
		names = append(names, n)
	}
	c.mu.Unlock()
	for _, n := range names {
		c.modSpotted(n)
	}
}

// modSpotted: a player is on the server. Alerts once per time a mod is online.
func (s *Session) modSpotted(rawName string) {
	name := stripColors(rawName)
	disp, ok := modDisplayName(name)
	if !ok || normIGN(name) == normIGN(s.ownName()) {
		return
	}
	ja := &s.ja
	ja.mu.Lock()
	ja.init()
	on := ja.modOn
	k := normIGN(name)
	already := ja.modHere[k]
	if on {
		ja.modHere[k] = true
	}
	ja.mu.Unlock()
	if !on || already {
		return
	}
	at := time.Now()
	s.Err("Mod " + disp + " was spotted in your server")
	url := webhookURL()
	if url == "" {
		return
	}
	go func() {
		if err := sendModWebhook(url, disp, at); err != nil {
			s.Err("Discord webhook failed: " + err.Error())
		}
	}()
}
