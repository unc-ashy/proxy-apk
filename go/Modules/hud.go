package modules

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// HUD (ported from Boost Proxy): a "watermark" in the top-right corner and,
// under it, the list of every feature that is ON, right-aligned, white,
// longest name first.
//
// How it works (same idea as Boost):
//   - The HUDPack resource pack (hudpack.go) hides the normal action bar and
//     draws its text in its own label at the top-right of the screen, and it
//     draws the watermark label.
//   - This file sends the arraylist text as the action bar. The label cannot
//     right-align text itself, so every row is padded with spaces on the left
//     until all rows are as wide as the longest one.
//   - Short toggle notifications / messages (Notify, NotifyText) and the live
//     coordinates line are rows of the same block.
//
// /.hud shows / hides the arraylist.
// ---------------------------------------------------------------------------

const (
	hudToggleHold = 1500 * time.Millisecond // how long "<feature> ON/OFF" stays
	hudMaxNotes   = 3
	hudNameColor  = "§8" // module name in the arraylist (dark grey)
	hudValueColor = "§7" // its value (light grey)
)

// NotifyDuration is how long a plain NotifyText message stays on screen.
const NotifyDuration = 1500 * time.Millisecond

type hudItem struct {
	text  string
	since time.Time
}

type hudNote struct {
	text  string
	start time.Time
	hold  time.Duration
}

type hudState struct {
	mu       sync.Mutex
	items    []hudItem
	notes    []hudNote
	coords   string
	last     string
	lastSend time.Time
	started  bool
	dead     bool
	hidden   bool
	panel    []string // the Target Info panel (/.userspec)
	panelPad int
}

func init() {
	OnJoinHook(func(s *Session) { s.hudStart() })
	Register(Command{
		Name:        ".arraylist",
		Description: "Show / hide the HUD and every proxy message (modules keep working)",
		Usage:       [][]Param{{}, {Lit("on")}, {Lit("off")}},
		Run: func(c *Context) {
			h := &c.hud
			h.mu.Lock()
			hidden := !h.hidden
			if len(c.Args) > 0 {
				switch strings.ToLower(c.Args[0]) {
				case "on":
					hidden = false
				case "off":
					hidden = true
				}
			}
			h.hidden = hidden
			h.mu.Unlock()
			if !hidden {
				c.Good("Arraylist ON")
			}
			c.hudRender(true)
		},
	})
}

// hudSetPanel sets the Target Info lines (nil removes the panel); pad = blank
// lines before it, which pushes it down the screen.
func (s *Session) hudSetPanel(lines []string, pad int) {
	h := &s.hud
	h.mu.Lock()
	h.panel, h.panelPad = lines, pad
	h.mu.Unlock()
	s.hudRender(false)
}

func (h *hudState) isHidden() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hidden
}

// hudFeature builds the "<name> ≤<value>" text the arraylist stores.
func hudFeature(name, detail string) string {
	if detail == "" {
		return name
	}
	return name + " ≤" + detail
}

// hudRow is one arraylist row: dark grey name, light grey value.
func hudRow(text string) string {
	row := hudNameColor + hudKey(text)
	if i := strings.Index(text, " ≤"); i >= 0 {
		detail := text[i+len(" ≤"):]
		if detail != "" {
			if !strings.Contains(detail, "§") {
				detail = hudValueColor + detail
			}
			row += " " + detail
		}
	}
	return row
}

// hudTitle is "Ace Proxy" in an aqua gradient.
func hudTitle() string {
	cols := []string{"§b", "§b", "§s", "§s", "§s", "§3", "§3", "§3"}
	var b strings.Builder
	i := 0
	for _, r := range "Ace Proxy" {
		if r == ' ' {
			b.WriteString(" ")
			continue
		}
		b.WriteString(cols[i] + "§l" + string(r))
		i++
	}
	return b.String()
}

func hudKey(feature string) string {
	if i := strings.Index(feature, " ≤"); i >= 0 {
		return feature[:i]
	}
	return feature
}

// Notify keeps the arraylist up to date ("<feature>" is added / removed) and
// pops up "<feature> ON/OFF" for a moment. It never takes s.mu, so it is safe
// to call while holding it.
func (s *Session) Notify(feature string, on bool) {
	key := hudKey(feature)
	h := &s.hud
	now := time.Now()
	h.mu.Lock()
	found := -1
	for i, it := range h.items {
		if hudKey(it.text) == key {
			found = i
			break
		}
	}
	switch {
	case on && found >= 0:
		h.items[found].text = feature // e.g. "Timer ≤1.5x" changed value
	case on:
		h.items = append(h.items, hudItem{text: feature, since: now})
	case found >= 0:
		h.items = append(h.items[:found], h.items[found+1:]...)
	}
	h.mu.Unlock()

	state := "§a§lON"
	if !on {
		state = "§c§lOFF"
	}
	s.notify(fmt.Sprintf("§b§l%s §r§8» %s", key, state), hudToggleHold)
}

// hudUpdate changes the arraylist row of a feature that is already on (its
// value changed). It does nothing if the feature is off.
func (s *Session) hudUpdate(feature string) {
	key := hudKey(feature)
	h := &s.hud
	h.mu.Lock()
	for i, it := range h.items {
		if hudKey(it.text) == key {
			h.items[i].text = feature
		}
	}
	h.mu.Unlock()
	s.hudRender(false)
}

// NotifyText shows any text as a notification for a moment.
func (s *Session) NotifyText(msg string) { s.notify(msg, NotifyDuration) }

func (s *Session) notify(msg string, hold time.Duration) {
	h := &s.hud
	h.mu.Lock()
	if h.hidden || s.quiet.Load() {
		h.mu.Unlock()
		return
	}
	h.notes = append(h.notes, hudNote{text: msg, start: time.Now(), hold: hold})
	if len(h.notes) > hudMaxNotes {
		h.notes = h.notes[len(h.notes)-hudMaxNotes:]
	}
	h.mu.Unlock()
	s.hudRender(true)
}

// hudSetCoords sets (or clears, with "") the live coordinates line.
func (s *Session) hudSetCoords(text string) {
	h := &s.hud
	h.mu.Lock()
	h.coords = text
	h.mu.Unlock()
	s.hudRender(false)
}

// ---- text width (Minecraft's default font, in pixels) ----

func charPx(r rune) int {
	switch r {
	case ' ':
		return 4
	case 'i', '!', '|', '.', ',', ':', ';', '\'':
		return 2
	case 'l':
		return 3
	case 'I', 't', '[', ']', '"':
		return 4
	case 'f', 'k', '(', ')', '<', '>', '{', '}', '*':
		return 5
	}
	return 6
}

// pxWidth is the on-screen width of a line (colour codes ignored, bold +1).
func pxWidth(s string) int {
	w := 0
	bold := false
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] == '§' && i+1 < len(rs) {
			switch rs[i+1] {
			case 'l':
				bold = true
			default:
				bold = false
			}
			i++
			continue
		}
		w += charPx(rs[i])
		if bold {
			w++
		}
	}
	return w
}

// hudPlain removes the colour / format codes.
func hudPlain(s string) string {
	rs := []rune(s)
	var b strings.Builder
	for i := 0; i < len(rs); i++ {
		if rs[i] == '§' && i+1 < len(rs) {
			i++
			continue
		}
		b.WriteRune(rs[i])
	}
	return b.String()
}

// hudAlignRight pads every row on the left (4 px per space) so all rows are as
// wide as the widest one - that is what makes the block look right-aligned.
func hudAlignRight(rows []string) []string {
	if len(rows) <= 1 {
		return rows
	}
	maxW := 0
	for _, r := range rows {
		if w := pxWidth(r); w > maxW {
			maxW = w
		}
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		n := (maxW - pxWidth(r)) / 4
		if n < 0 {
			n = 0
		}
		out[i] = strings.Repeat(" ", n) + r
	}
	return out
}

func (s *Session) hudRender(force bool) {
	h := &s.hud
	h.mu.Lock()
	now := time.Now()

	// drop notifications that are over
	var notes []hudNote
	for _, n := range h.notes {
		if now.Sub(n.start) < n.hold {
			notes = append(notes, n)
		}
	}
	h.notes = notes

	var rows []string
	if !h.hidden { // /.arraylist off: nothing at all on screen
		rows = append(rows, hudTitle())
		if h.coords != "" {
			rows = append(rows, h.coords)
		}
		sorted := append([]hudItem(nil), h.items...)
		sort.SliceStable(sorted, func(i, j int) bool {
			return pxWidth(hudPlain(hudRow(sorted[i].text))) > pxWidth(hudPlain(hudRow(sorted[j].text)))
		})
		for _, it := range sorted {
			rows = append(rows, hudRow(it.text))
		}
		if len(notes) > 0 {
			rows = append(rows, " ")
		}
		for _, n := range notes {
			rows = append(rows, n.text)
		}
		if len(h.panel) > 0 { // Target Info: pushed down the screen by blank lines
			for i := 0; i < h.panelPad; i++ {
				rows = append(rows, " ")
			}
			rows = append(rows, h.panel...)
		}
	}

	text := " " // an empty action bar clears the block
	if len(rows) > 0 {
		text = strings.Join(hudAlignRight(rows), "\n")
	}

	if text == h.last && !force {
		limit := 900 * time.Millisecond // keep the action bar alive
		if text == " " {
			limit = 8 * time.Second // nothing to show: only probe now and then
		}
		if now.Sub(h.lastSend) < limit {
			h.mu.Unlock()
			return
		}
	}
	h.last = text
	h.lastSend = now
	h.mu.Unlock()

	err := s.Client.WritePacket(&packet.SetTitle{
		ActionType: packet.TitleActionSetActionBar,
		Text:       text,
	})
	if err != nil {
		h.mu.Lock()
		h.dead = true
		h.mu.Unlock()
	}
}

// hudStart redraws the HUD a few times a second (notifications expire, the
// action bar fades after a few seconds without a new text).
func (s *Session) hudStart() {
	h := &s.hud
	h.mu.Lock()
	if h.started {
		h.mu.Unlock()
		return
	}
	h.started = true
	h.mu.Unlock()
	go func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for range t.C {
			h.mu.Lock()
			dead := h.dead
			h.mu.Unlock()
			if dead {
				return
			}
			s.hudRender(false)
		}
	}()
}
