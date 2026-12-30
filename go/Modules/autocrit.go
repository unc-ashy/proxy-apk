package modules

import (
	"math"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Auto-crit: a hit only crits on the server when the player is in the air AND
// falling. Whenever you hit something while even a pixel above the ground
// (jumping up, at the top of a jump, falling, or hovering just over a block)
// the proxy first sends the server two extra movement updates - a tiny hop,
// then a drop - so the server sees you falling and counts the hit as a
// critical. EVERY airborne hit gets this (100%): no throttle, and it is also
// sent while you are already falling. Hits while standing on the ground are
// left alone.

const critHop = 0.06

func init() {
	Register(Command{
		Name:        ".autocrit",
		Description: "Every hit while in the air (even a pixel above the ground) is a critical hit",
		Usage:       [][]Param{{}},
		Run: func(c *Context) {
			c.mu.Lock()
			c.autoCrit = !c.autoCrit
			on := c.autoCrit
			c.mu.Unlock()
			c.Toggled("AutoCrit", "", on)
		},
	})
	Register(Command{
		Name:        ".forcecrit",
		Description: "EVERY hit is a critical hit (on the ground too)",
		Usage:       [][]Param{{}},
		Run: func(c *Context) {
			c.mu.Lock()
			c.forceCrit = !c.forceCrit
			on := c.forceCrit
			c.mu.Unlock()
			c.Toggled("ForceCrit", "", on)
		},
	})
	RegisterClientHook(autoCritHook)
}

func autoCritHook(s *Session, pk packet.Packet) packet.Packet {
	switch p := pk.(type) {
	case *packet.PlayerAuthInput:
		// Runs before the disabler, so this is the untouched client input.
		cp := clonePAI(p) // own flag list: other hooks keep editing p's flags
		s.mu.Lock()
		s.lastInput = &cp
		s.mu.Unlock()

	case *packet.InventoryTransaction:
		tx, ok := p.TransactionData.(*protocol.UseItemOnEntityTransactionData)
		if !ok || tx.ActionType != int32(protocol.UseItemOnEntityActionAttack) {
			return pk
		}
		s.mu.Lock()
		last := s.lastInput
		on := s.autoCrit
		force := s.forceCrit
		flying := s.mine.flyGranted || s.tpFlyOn
		friend := s.entityIsFriend(tx.TargetEntityRuntimeID)
		s.mu.Unlock()
		if last == nil || friend {
			return pk
		}
		switch {
		case force:
			// Every hit, wherever we stand (also while flying).
			s.mu.Lock()
			s.lastCritHop = time.Now()
			s.mu.Unlock()
			s.sendForceCritHop(last, s.airborne(last))
		case on && !flying && s.airborne(last):
			s.mu.Lock()
			s.lastCritHop = time.Now()
			s.mu.Unlock()
			s.sendCritHop(last)
		}
	}
	return pk
}

// airborne reports whether the player is above the ground, even by a pixel.
// The client's own "vertical collision" flag says it is standing; the world
// data catches the cases the flag misses (a pixel above a block, a ceiling
// bump while jumping).
func (s *Session) airborne(last *packet.PlayerAuthInput) bool {
	flagGround := last.InputData.Load(packet.InputFlagVerticalCollision)
	feetY := float64(last.Position[1]) - eyeHeight
	if gap, ok := s.groundGap(float64(last.Position[0]), feetY, float64(last.Position[2])); ok {
		if gap > 0.002 {
			return true // above the ground, however little
		}
		if gap >= -0.001 {
			return false // standing on a block
		}
		// gap < 0: the feet are lower than the block top (slab, snow ...)
	}
	return !flagGround
}

// groundGap is the distance from the feet down to the top of the nearest
// block below (full block tops assumed). ok is false when the world is unknown.
func (s *Session) groundGap(x, feetY, z float64) (float64, bool) {
	air, known := s.world.Air()
	if !known || s.world.subCount() == 0 {
		return 0, false
	}
	top := int32(math.Floor(feetY - 1e-4))
	for dy := int32(0); dy < 6; dy++ {
		c := top - dy
		for _, ox := range []float64{-0.3, 0.3} {
			for _, oz := range []float64{-0.3, 0.3} {
				id, has := s.world.Block(int32(math.Floor(x+ox)), c, int32(math.Floor(z+oz)))
				if has && !isAirID(id, air) {
					return feetY - float64(c+1), true
				}
			}
		}
	}
	return 99, true
}

// sendForceCritHop makes ANY hit a critical. In the air it is the normal hop.
// On the ground it lifts the player and leaves them a few hundredths of a
// block above the ground, falling, so that when the attack arrives the server
// sees an airborne, falling player. The next real input from the client puts
// the position back.
func (s *Session) sendForceCritHop(last *packet.PlayerAuthInput, inAir bool) {
	if inAir {
		s.sendCritHop(last)
		return
	}
	var noActions protocol.Optional[[]protocol.PlayerBlockAction]
	steps := []struct{ y, dy float32 }{{0.12, 0.12}, {0.04, -0.08}}
	for _, st := range steps {
		cp := clonePAI(last)
		cp.BlockActions = noActions
		cp.InputData.Unset(packet.InputFlagPerformBlockActions)
		cp.InputData.Unset(packet.InputFlagVerticalCollision)
		cp.Position[1] = last.Position[1] + st.y
		cp.Delta = mgl32.Vec3{0, st.dy, 0}
		ApplyDisabler(s, &cp)
		s.WriteServer(&cp)
	}
}

// sendCritHop sends "slightly up" then "back down" so the server marks the
// player as falling right before the attack arrives.
func (s *Session) sendCritHop(last *packet.PlayerAuthInput) {
	var noActions protocol.Optional[[]protocol.PlayerBlockAction]
	for i, dy := range []float32{critHop, -critHop} {
		cp := clonePAI(last)
		cp.BlockActions = noActions
		cp.InputData.Unset(packet.InputFlagPerformBlockActions)
		cp.InputData.Unset(packet.InputFlagVerticalCollision)
		if i == 0 {
			cp.Position[1] = last.Position[1] + critHop
		} else {
			cp.Position[1] = last.Position[1]
		}
		cp.Delta = mgl32.Vec3{0, dy, 0}
		ApplyDisabler(s, &cp)
		s.WriteServer(&cp)
	}
}

// clonePAI copies a PlayerAuthInput including its OWN input-flag list.
//
// A plain "cp := *p" shares the flag list with the original, and Unset() edits
// that list in place - so removing a flag from the copy left duplicate entries
// in the original / in the other copies, and the next time one of them was
// sent the game library panicked with "flags must be unique". Every copy that
// gets modified must go through this function.
func clonePAI(p *packet.PlayerAuthInput) packet.PlayerAuthInput {
	cp := *p
	flags := protocol.NewInputFlags(p.InputData.Len())
	for f := 0; f < p.InputData.Len(); f++ {
		if p.InputData.Load(f) {
			flags.Set(f)
		}
	}
	cp.InputData = flags
	return cp
}
