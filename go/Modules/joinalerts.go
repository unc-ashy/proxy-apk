package modules

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// /.joinalerts - client-side join / leave messages in chat (only you see them).
//
//	[+] Test1 joined                (green)
//	[-] Test2 left 1h10m 1s         (red, with how long they were on)
//
// The proxy always remembers when it first saw each player (so the time is
// right even if you switch the alerts on later), but only prints messages
// while /.joinalerts is ON. The players that are already online when you
// connect (the first player list the server sends) never trigger a [+].
// For those, the time shown is counted from when you connected.
//
// The server also puts fake "players" in the list (shop / teleport NPCs and
// holograms such as "SELL / Block of Diamond"). Those are filtered out:
//   - names with a line break or other control character are never real names
//   - entries with no XUID are ignored when the server fills in the XUID for
//     real players (checked against your own entry, so it adapts by itself)
//   - a join is only shown after joinAlertsDelay, and dropped if the entry
//     disappears again before that (short-lived NPC entries)
//
//	/.joinalerts          toggle
//	/.joinalerts on|off
//	/.joinalerts modjoins [on|off]   Discord warning when a moderator is on the server (modalerts.go)
// ---------------------------------------------------------------------------

const (
	joinAlertsFlag  = "joinalerts"
	joinAlertsGrace = 4 * time.Second // the initial player list arrives within this window
	joinAlertsDelay = 1500 * time.Millisecond
)

type joinAlertState struct {
	mu     sync.Mutex
	joined map[string]time.Time // player-list UUID -> when we first saw the player
	start  time.Time            // when the first player-list entry arrived

	skip      map[string]bool // UUIDs that are not real players (never announced)
	pending   map[string]bool // joins waiting out joinAlertsDelay
	xuidEmpty map[string]bool // entries that came with an empty XUID
	xuidOK    bool            // true once your own entry showed that real players carry an XUID

	modOn   bool            // /.joinalerts modjoins
	modHere map[string]bool // mods that are on the server right now (alerted once)
}

func init() {
	Register(Command{
		Name:        ".joinalerts",
		Description: "Show [+] joined / [-] left (with time online) messages in chat; modjoins = warn about moderators",
		Usage:       [][]Param{{}, {Lit("on")}, {Lit("off")}, {Lit("modjoins")}, {Lit("modjoins"), Lit("on")}, {Lit("modjoins"), Lit("off")}},
		Run:         runJoinAlerts,
	})
}

func runJoinAlerts(c *Context) {
	if len(c.Args) > 0 && strings.EqualFold(c.Args[0], "modjoins") {
		runModJoins(c)
		return
	}
	c.mu.Lock()
	cur := c.flags[joinAlertsFlag]
	c.mu.Unlock()

	on := !cur
	if len(c.Args) > 0 {
		switch strings.ToLower(c.Args[0]) {
		case "on":
			on = true
		case "off":
			on = false
		case "toggle":
		default:
			c.Err("Usage: /.joinalerts [on|off]")
			return
		}
	}
	c.mu.Lock()
	c.flags[joinAlertsFlag] = on
	c.mu.Unlock()

	c.Toggled("JoinAlerts", "", on)
}

func (s *Session) joinAlertsOn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flags[joinAlertsFlag]
}

// ownName is your own in-game name (never announced).
func (s *Session) ownName() string {
	if s.Client == nil {
		return ""
	}
	return stripColors(s.Client.IdentityData().DisplayName)
}

func (ja *joinAlertState) init() {
	if ja.joined == nil {
		ja.joined = map[string]time.Time{}
		ja.skip = map[string]bool{}
		ja.pending = map[string]bool{}
		ja.xuidEmpty = map[string]bool{}
		ja.modHere = map[string]bool{}
	}
}

// noteXUID is called from the player-list tracker (before setPlayer) with the
// XUID the server sent for this entry.
func (s *Session) noteXUID(uuid, name, xuid string) {
	own := s.ownName()
	ja := &s.ja
	ja.mu.Lock()
	defer ja.mu.Unlock()
	ja.init()
	if xuid == "" {
		ja.xuidEmpty[uuid] = true
	} else {
		delete(ja.xuidEmpty, uuid)
	}
	if own != "" && strings.EqualFold(stripColors(name), own) {
		ja.xuidOK = xuid != ""
	}
}

// hasControlChars: a real name never contains a line break or other control character.
func hasControlChars(name string) bool {
	for _, r := range name {
		if r < 32 || r == 127 {
			return true
		}
	}
	return false
}

// playerJoined is called when a new UUID shows up in the player list.
func (s *Session) playerJoined(uuid, name string) {
	now := time.Now()
	notAPlayer := false
	rawName := name
	defer func() { // /.joinalerts modjoins: is this a moderator?
		if !notAPlayer {
			s.modSpotted(rawName)
		}
	}()
	ja := &s.ja
	ja.mu.Lock()
	ja.init()
	if ja.start.IsZero() {
		ja.start = now
	}
	initial := now.Sub(ja.start) < joinAlertsGrace
	if hasControlChars(name) || (ja.xuidOK && ja.xuidEmpty[uuid]) {
		ja.skip[uuid] = true // NPC / hologram entry, not a player
		notAPlayer = true
		ja.mu.Unlock()
		return
	}
	if _, ok := ja.joined[uuid]; !ok {
		ja.joined[uuid] = now
	}
	name = stripColors(name)
	if initial || name == "" || !s.joinAlertsOn() || strings.EqualFold(name, s.ownName()) {
		ja.mu.Unlock()
		return
	}
	ja.pending[uuid] = true
	ja.mu.Unlock()

	// Wait a moment: short-lived fake entries vanish again before this fires.
	time.AfterFunc(joinAlertsDelay, func() {
		ja.mu.Lock()
		still := ja.pending[uuid]
		delete(ja.pending, uuid)
		ja.mu.Unlock()
		if still {
			s.Good("[+] " + name + " joined")
		}
	})
}

// playerLeft is called when a known UUID is removed from the player list.
func (s *Session) playerLeft(uuid, name string) {
	ja := &s.ja
	ja.mu.Lock()
	ja.init()
	t, ok := ja.joined[uuid]
	delete(ja.joined, uuid)
	skipped := ja.skip[uuid]
	delete(ja.skip, uuid)
	wasPending := ja.pending[uuid]
	delete(ja.pending, uuid)
	delete(ja.xuidEmpty, uuid)
	delete(ja.modHere, normIGN(name)) // a mod that leaves and comes back is spotted again
	ja.mu.Unlock()

	// not a player, or gone again before its [+] was ever shown
	if skipped || wasPending {
		return
	}
	name = stripColors(name)
	if name == "" || !s.joinAlertsOn() || strings.EqualFold(name, s.ownName()) {
		return
	}
	msg := "[-] " + name + " left"
	if ok {
		msg += " " + formatStay(time.Since(t))
	}
	s.Err(msg)
}

// formatStay turns a duration into "1h10m 1s", "10m 1s" or "5s".
func formatStay(d time.Duration) string {
	secs := int(d.Round(time.Second) / time.Second)
	if secs < 0 {
		secs = 0
	}
	h, m, sec := secs/3600, secs/60%60, secs%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%dm %ds", h, m, sec)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, sec)
	}
	return fmt.Sprintf("%ds", sec)
}
