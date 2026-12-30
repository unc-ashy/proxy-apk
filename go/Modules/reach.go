package modules

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// Reach: hit players that are further away than your game lets you.
//
//	/.reach on|off
//	/.reach range <3-10>     blocks
//
// Your game only attacks what is within about 3 blocks. When you swing and your
// game did not send an attack, the proxy looks along the way you are aiming and
// attacks the nearest player inside `range` blocks (nothing solid in between)
// for you. Friends (/.friend) are skipped.
// ---------------------------------------------------------------------------

type reachState struct {
	on          bool
	rangeBlocks float32
	lastAttack  time.Time // the last attack your own game sent
	lastReach   time.Time // the last attack the proxy sent
	pending     bool
}

func init() {
	Register(Command{
		Name:        ".reach",
		Description: "Hit players further away than normal",
		Usage:       [][]Param{{}, {Lit("on")}, {Lit("off")}, {Lit("range"), FloatArg("3-10 blocks")}},
		Run: func(c *Context) {
			arg := ""
			if len(c.Args) > 0 {
				arg = strings.ToLower(c.Args[0])
			}
			c.mu.Lock()
			r := &c.rch
			if arg == "range" {
				if len(c.Args) < 2 {
					c.mu.Unlock()
					c.Err("Usage: /.reach range <3-10>")
					return
				}
				f, err := strconv.ParseFloat(strings.TrimSuffix(strings.ToLower(c.Args[1]), "blocks"), 64)
				ok := err == nil && f >= 3 && f <= 10
				if ok {
					r.rangeBlocks = float32(f)
				}
				d, on := reachDetail(r), r.on
				c.mu.Unlock()
				if !ok {
					c.Err("Range must be 3 to 10 blocks")
					return
				}
				c.Reply("Reach range: " + strconv.FormatFloat(f, 'f', -1, 64) + " blocks")
				if on {
					c.Refresh("Reach", d)
				}
				return
			}
			on := !r.on
			if arg == "on" {
				on = true
			} else if arg == "off" {
				on = false
			}
			r.on = on
			d := reachDetail(r)
			c.mu.Unlock()
			c.Toggled("Reach", d, on)
		},
	})
	RegisterClientHook(reachHook)
}

func reachDetail(r *reachState) string {
	return strconv.FormatFloat(float64(r.rangeBlocks), 'f', -1, 32)
}

func reachHook(s *Session, pk packet.Packet) packet.Packet {
	switch p := pk.(type) {
	case *packet.InventoryTransaction:
		if tx, ok := p.TransactionData.(*protocol.UseItemOnEntityTransactionData); ok &&
			tx.ActionType == int32(protocol.UseItemOnEntityActionAttack) {
			s.mu.Lock()
			s.rch.lastAttack = time.Now()
			s.mu.Unlock()
		}
	case *packet.Animate:
		if p.ActionType == packet.AnimateActionSwingArm {
			s.reachSwing()
		}
	case *packet.PlayerAuthInput:
		if p.InputData.Load(packet.InputFlagMissedSwing) {
			s.reachSwing()
		}
	}
	return pk
}

// reachSwing: you swung. A moment later (when your game's own attack, if any,
// has arrived) attack what you are aiming at if your game did not.
func (s *Session) reachSwing() {
	s.mu.Lock()
	if !s.rch.on || s.rch.pending {
		s.mu.Unlock()
		return
	}
	s.rch.pending = true
	t0 := time.Now()
	s.mu.Unlock()
	go func() {
		time.Sleep(60 * time.Millisecond)
		s.mu.Lock()
		s.rch.pending = false
		if !s.rch.on || s.rch.lastAttack.After(t0.Add(-60*time.Millisecond)) ||
			time.Since(s.rch.lastReach) < 90*time.Millisecond {
			s.mu.Unlock()
			return
		}
		rid, ok := s.reachTarget()
		held := s.inv.held
		if held < 0 || held > 8 {
			held = 0
		}
		item := s.inv.slots[held]
		eye := mgl32.Vec3{s.pos[0], s.pos[1], s.pos[2]}
		if ok {
			s.rch.lastReach = time.Now()
		}
		s.mu.Unlock()
		if !ok {
			return
		}
		s.WriteServer(&packet.InventoryTransaction{TransactionData: &protocol.UseItemOnEntityTransactionData{
			TargetEntityRuntimeID: rid,
			ActionType:            protocol.UseItemOnEntityActionAttack,
			HotBarSlot:            int32(held),
			HeldItem:              item,
			Position:              eye,
		}})
	}()
}

// aimDirection is the unit vector you are looking along.
func aimDirection(yawDeg, pitchDeg float32) [3]float64 {
	yaw := float64(yawDeg) * math.Pi / 180
	pitch := float64(pitchDeg) * math.Pi / 180
	return [3]float64{-math.Sin(yaw) * math.Cos(pitch), -math.Sin(pitch), math.Cos(yaw) * math.Cos(pitch)}
}

// rayBox returns where a ray enters an axis-aligned box (ok=false: it misses).
func rayBox(o, d, lo, hi [3]float64) (float64, bool) {
	tmin, tmax := 0.0, math.Inf(1)
	for i := 0; i < 3; i++ {
		if math.Abs(d[i]) < 1e-9 {
			if o[i] < lo[i] || o[i] > hi[i] {
				return 0, false
			}
			continue
		}
		t1, t2 := (lo[i]-o[i])/d[i], (hi[i]-o[i])/d[i]
		if t1 > t2 {
			t1, t2 = t2, t1
		}
		if t1 > tmin {
			tmin = t1
		}
		if t2 < tmax {
			tmax = t2
		}
		if tmin > tmax {
			return 0, false
		}
	}
	return tmin, true
}

// reachTarget finds the nearest player along your aim within range. s.mu must be held.
func (s *Session) reachTarget() (uint64, bool) {
	last := s.lastInput
	if last == nil {
		return 0, false
	}
	o := [3]float64{float64(last.Position[0]), float64(last.Position[1]), float64(last.Position[2])}
	d := aimDirection(last.Yaw, last.Pitch)
	rng := float64(s.rch.rangeBlocks)
	var best uint64
	bestT := math.Inf(1)
	for id, e := range s.ents {
		if id == s.RuntimeID || !strings.HasPrefix(e.kind, "player:") || s.entityIsFriend(id) {
			continue
		}
		// player boxes: 0.6 wide, 1.8 tall; the tracked position is the eye
		lo := [3]float64{float64(e.pos[0]) - 0.3, float64(e.pos[1]) - eyeHeight, float64(e.pos[2]) - 0.3}
		hi := [3]float64{float64(e.pos[0]) + 0.3, float64(e.pos[1]) - eyeHeight + 1.8, float64(e.pos[2]) + 0.3}
		t, ok := rayBox(o, d, lo, hi)
		if !ok || t > rng || t >= bestT {
			continue
		}
		if s.rayBlocked(o, d, t) {
			continue
		}
		best, bestT = id, t
	}
	return best, bestT != math.Inf(1)
}

// rayBlocked: is there a solid block between you and the point t along the ray?
func (s *Session) rayBlocked(o, d [3]float64, t float64) bool {
	air, known := s.world.Air()
	if !known || s.world.subCount() == 0 {
		return false
	}
	for dist := 0.5; dist < t-0.3; dist += 0.25 {
		x := int32(math.Floor(o[0] + d[0]*dist))
		y := int32(math.Floor(o[1] + d[1]*dist))
		z := int32(math.Floor(o[2] + d[2]*dist))
		if id, has := s.world.Block(x, y, z); has && !isAirID(id, air) {
			return true
		}
	}
	return false
}
