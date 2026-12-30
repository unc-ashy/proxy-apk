package modules

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// /.userspec            lists the players on the server
// /.userspec <ign>      picks a player to watch
// /.userspec reach      shows how far that player hits (red above 3 blocks)
// /.userspec speed      shows their speed in blocks per second (red above 8)
// /.userspec off | pad <n>
//
// The "Target Info" panel is drawn at the bottom right of your screen.
// Reach is measured when the player swings and something takes a hit right
// after (the distance from their eye to the hit player's body). Speed is the
// distance they walked over the last second.
// ---------------------------------------------------------------------------

const (
	reachLimit   = 3.0 // blocks: further than this is red
	speedLimit   = 8.0 // blocks per second (sprint-jumping): faster is red
	reachHold    = 8 * time.Second
	defaultPanel = 12 // blank lines in front of the panel = how far down the screen it sits
)

type spSample struct {
	at   time.Time
	x, z float64
}

type userSpec struct {
	name        string
	rid         uint64
	picked      bool
	showReach   bool
	showSpeed   bool
	pad         int
	lastSwing   time.Time
	reachVal    float64
	reachAt     time.Time
	samples     []spSample
	bps         float64
	running     bool
	panelOnHUD  bool
	lastPanelOK bool
}

func init() {
	Register(Command{
		Name:        ".userspec",
		Description: "Watch a player's reach and speed (Target Info, bottom right)",
		Usage: [][]Param{
			{}, {StrArg("ign")}, {Lit("reach")}, {Lit("reach"), Lit("off")}, {Lit("speed")}, {Lit("speed"), Lit("off")},
			{Lit("off")}, {Lit("pad"), IntArg("0-40")},
		},
		Run: runUserSpec,
	})
	RegisterServerHook(userSpecHook)
}

// playerNames: everyone on the server (not you, not fake NPC entries).
func (s *Session) playerNames() []string {
	own := normIGN(s.ownName())
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, n := range s.players {
		if hasControlChars(n) {
			continue
		}
		n = stripColors(n)
		k := normIGN(n)
		if k == "" || k == own || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return out
}

// findPlayerEntity resolves an in-game name (exact, then unique prefix) to a tracked player.
func (s *Session) findPlayerEntity(name string) (string, uint64, bool) {
	want := normIGN(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	var prefixName string
	var prefixRID uint64
	n := 0
	for rid, e := range s.ents {
		if !strings.HasPrefix(e.kind, "player:") || rid == s.RuntimeID {
			continue
		}
		disp := stripColors(strings.TrimPrefix(e.kind, "player:"))
		k := normIGN(disp)
		if k == want {
			return disp, rid, true
		}
		if strings.HasPrefix(k, want) {
			prefixName, prefixRID = disp, rid
			n++
		}
	}
	if n == 1 {
		return prefixName, prefixRID, true
	}
	return "", 0, false
}

func runUserSpec(c *Context) {
	s := c.Session
	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}
	us := &s.us
	switch arg {
	case "":
		names := s.playerNames()
		if len(names) == 0 {
			c.Reply("No other players on the server.")
		} else {
			c.Reply(fmt.Sprintf("Players (%d): %s", len(names), strings.Join(names, ", ")))
		}
		return
	case "off":
		s.mu.Lock()
		*us = userSpec{pad: us.pad}
		s.mu.Unlock()
		s.hudSetPanel(nil, 0)
		c.Err("Target Info OFF")
		return
	case "pad":
		if len(c.Args) < 2 {
			c.Err("Usage: /.userspec pad <0-40>")
			return
		}
		n, ok := parseRange(c.Args[1], 0, 40)
		if !ok {
			c.Err("Pad must be 0 to 40 (blank lines before the panel: more = lower on the screen)")
			return
		}
		s.mu.Lock()
		us.pad = n
		s.mu.Unlock()
		s.userSpecRefresh()
		c.Reply(fmt.Sprintf("Target Info is %d lines down", n))
		return
	case "reach", "speed":
		s.mu.Lock()
		picked := us.picked
		on := true
		if len(c.Args) > 1 && strings.EqualFold(c.Args[1], "off") {
			on = false
		}
		if picked {
			if arg == "reach" {
				us.showReach = on
			} else {
				us.showSpeed = on
			}
		}
		s.mu.Unlock()
		if !picked {
			c.Err("Pick a player first: /.userspec <ign>")
			return
		}
		s.userSpecRefresh()
		if on {
			c.Good("Target Info: " + arg + " ON")
		} else {
			c.Err("Target Info: " + arg + " OFF")
		}
		return
	}
	name, rid, ok := s.findPlayerEntity(c.Args[0])
	if !ok {
		c.Err("No player called " + c.Args[0] + " here (/.userspec lists them)")
		return
	}
	s.mu.Lock()
	pad := us.pad
	if pad == 0 {
		pad = defaultPanel
	}
	*us = userSpec{name: name, rid: rid, picked: true, pad: pad}
	start := !us.running
	us.running = true
	s.mu.Unlock()
	c.Good("Target Info: watching " + name + "  (now: /.userspec reach, /.userspec speed)")
	s.userSpecRefresh()
	if start {
		go s.userSpecLoop()
	}
}

// userSpecLoop samples the watched player 4 times a second.
func (s *Session) userSpecLoop() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for range t.C {
		s.mu.Lock()
		us := &s.us
		if !us.picked {
			us.running = false
			s.mu.Unlock()
			return
		}
		now := time.Now()
		if e, ok := s.ents[us.rid]; ok {
			us.samples = append(us.samples, spSample{now, float64(e.pos[0]), float64(e.pos[2])})
		}
		cut := 0
		for cut < len(us.samples) && now.Sub(us.samples[cut].at) > 1100*time.Millisecond {
			cut++
		}
		if cut > 0 && len(us.samples)-cut >= 2 {
			us.samples = us.samples[cut-1:] // keep one sample just outside the window
		}
		if n := len(us.samples); n >= 2 {
			a, b := us.samples[0], us.samples[n-1]
			if dt := b.at.Sub(a.at).Seconds(); dt > 0.3 {
				us.bps = math.Hypot(b.x-a.x, b.z-a.z) / dt
			}
		}
		s.mu.Unlock()
		s.userSpecRefresh()
	}
}

// userSpecLines builds the panel text (s.mu held).
func (s *Session) userSpecLines() []string {
	us := &s.us
	if !us.picked || (!us.showReach && !us.showSpeed) {
		if us.picked {
			return []string{"§b§lTarget Info", "§bName§8: §f" + us.name}
		}
		return nil
	}
	lines := []string{"§b§lTarget Info", "§bName§8: §f" + us.name}
	if us.showReach {
		v := "§7-"
		if time.Since(us.reachAt) < reachHold && !us.reachAt.IsZero() {
			col := "§a"
			if us.reachVal > reachLimit {
				col = "§c"
			}
			v = fmt.Sprintf("%s%.1f", col, us.reachVal)
		}
		lines = append(lines, "§bReach§8: "+v)
	}
	if us.showSpeed {
		col := "§a"
		if us.bps > speedLimit {
			col = "§c"
		}
		lines = append(lines, fmt.Sprintf("§bSpeed§8: %s%.1f bps", col, us.bps))
	}
	return lines
}

func (s *Session) userSpecRefresh() {
	s.mu.Lock()
	lines, pad := s.userSpecLines(), s.us.pad
	s.mu.Unlock()
	s.hudSetPanel(lines, pad)
}

// boxDistance: how far a point is from a player's body (0.6 wide, 1.8 tall, eye at the top - 0.18).
func boxDistance(p, eye mgl32.Vec3) float64 {
	lo := [3]float64{float64(eye[0]) - 0.3, float64(eye[1]) - eyeHeight, float64(eye[2]) - 0.3}
	hi := [3]float64{float64(eye[0]) + 0.3, float64(eye[1]) - eyeHeight + 1.8, float64(eye[2]) + 0.3}
	sum := 0.0
	for i := 0; i < 3; i++ {
		v := float64(p[i])
		if v < lo[i] {
			sum += (lo[i] - v) * (lo[i] - v)
		} else if v > hi[i] {
			sum += (v - hi[i]) * (v - hi[i])
		}
	}
	return math.Sqrt(sum)
}

// userSpecHook watches the swings of the chosen player and who gets hurt next.
func userSpecHook(s *Session, pk packet.Packet) packet.Packet {
	switch p := pk.(type) {
	case *packet.Animate:
		s.mu.Lock()
		if s.us.picked && p.EntityRuntimeID == s.us.rid && p.ActionType == packet.AnimateActionSwingArm {
			s.us.lastSwing = time.Now()
		}
		s.mu.Unlock()
	case *packet.ActorEvent:
		if p.EventType != packet.ActorEventHurt {
			return pk
		}
		s.mu.Lock()
		us := &s.us
		if !us.picked || p.EntityRuntimeID == us.rid || time.Since(us.lastSwing) > 450*time.Millisecond {
			s.mu.Unlock()
			return pk
		}
		att, ok := s.ents[us.rid]
		var victim mgl32.Vec3
		if p.EntityRuntimeID == s.RuntimeID {
			victim = mgl32.Vec3{s.pos[0], s.pos[1], s.pos[2]}
		} else if v, found := s.ents[p.EntityRuntimeID]; found {
			victim = v.pos
		} else {
			ok = false
		}
		if ok {
			d := boxDistance(att.pos, victim)
			us.reachVal, us.reachAt = d, time.Now()
			us.lastSwing = time.Time{} // one swing = one hit
		}
		s.mu.Unlock()
		if ok {
			s.userSpecRefresh()
		}
	}
	return pk
}
