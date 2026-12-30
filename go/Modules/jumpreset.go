package modules

import (
	"math"
	"math/rand"
	"strconv"
	"strings"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// AutoJumpReset: the jump reset technique - when you get hit while standing
// on the ground you jump at that moment (with a sprint jump you also get the
// forward boost of the jump), which cuts the knockback.
//
//	/.autojumpreset on|off
//	/.autojumpreset chance <1-100>
//
// How it works: the knockback that reaches your game is turned into a real
// jump (vertical speed of a jump, plus the sprint-jump boost along the way you
// look when you were sprinting), and the next two inputs sent to the server
// carry the jump keys, so the server sees the same jump your game makes.
// ---------------------------------------------------------------------------

const (
	jumpVelocity = 0.42 // vertical speed of a jump (blocks per tick)
	sprintBoost  = 0.2  // forward speed a sprint jump adds
)

type jumpResetState struct {
	on      bool
	chance  int
	pending int // inputs still to carry the jump keys
}

func init() {
	Register(Command{
		Name:        ".autojumpreset",
		Description: "Jump the moment you are hit (jump reset)",
		Usage:       [][]Param{{}, {Lit("on")}, {Lit("off")}, {Lit("chance"), IntArg("1-100 %")}},
		Run: func(c *Context) {
			arg := ""
			if len(c.Args) > 0 {
				arg = strings.ToLower(c.Args[0])
			}
			c.mu.Lock()
			a := &c.ajr
			if arg == "chance" {
				if len(c.Args) < 2 {
					c.mu.Unlock()
					c.Err("Usage: /.autojumpreset chance <1-100>")
					return
				}
				n, ok := parseRange(c.Args[1], 1, 100)
				if ok {
					a.chance = n
				}
				d, on := strconv.Itoa(a.chance)+"%", a.on
				c.mu.Unlock()
				if !ok {
					c.Err("Chance must be 1 to 100 %")
					return
				}
				c.Reply("AutoJumpReset chance: " + strconv.Itoa(n) + "%")
				if on {
					c.Refresh("AutoJumpReset", d)
				}
				return
			}
			on := !a.on
			if arg == "on" {
				on = true
			} else if arg == "off" {
				on = false
			}
			a.on = on
			d := strconv.Itoa(a.chance) + "%"
			c.mu.Unlock()
			c.Toggled("AutoJumpReset", d, on)
		},
	})
	RegisterClientHook(jumpResetInputHook)
}

// jumpResetKnockback turns a knockback on the ground into a jump. Called
// from knockbackHook (after Velocity) with the motion the game will get.
func (s *Session) jumpResetKnockback(vel *mgl32.Vec3) {
	s.mu.Lock()
	a := &s.ajr
	last := s.lastInput
	on := a.on && (a.chance >= 100 || rand.Intn(100) < a.chance)
	s.mu.Unlock()
	if !on || last == nil {
		return
	}
	if math.Hypot(float64(vel[0]), float64(vel[2])) < 0.05 && vel[1] < 0.1 {
		return // not a knockback
	}
	if s.airborne(last) {
		return // only a hit taken on the ground is reset
	}
	if vel[1] < jumpVelocity {
		vel[1] = jumpVelocity
	}
	if last.InputData.Load(packet.InputFlagSprinting) || last.InputData.Load(packet.InputFlagSprintDown) {
		yaw := float64(last.Yaw) * math.Pi / 180
		vel[0] += float32(-math.Sin(yaw) * sprintBoost)
		vel[2] += float32(math.Cos(yaw) * sprintBoost)
	}
	s.mu.Lock()
	a.pending = 2
	s.mu.Unlock()
}

// jumpResetInputHook adds the jump keys to the next inputs after a reset.
func jumpResetInputHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := &s.ajr
	if a.pending <= 0 {
		return pk
	}
	set := func(f int) {
		if !p.InputData.Load(f) {
			p.InputData.Set(f)
		}
	}
	if a.pending == 2 {
		set(packet.InputFlagStartJumping)
	}
	set(packet.InputFlagJumping)
	set(packet.InputFlagJumpDown)
	a.pending--
	return pk
}
