package modules

import (
	"math/rand"
	"strconv"
	"strings"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// Velocity: take less knockback.
//
//	/.velocity on|off
//	/.velocity horizontal <0-100>   0 = no sideways knockback, 100 = full
//	/.velocity vertical <0-100>     0 = no upward knockback,   100 = full
//	/.velocity chance <1-100>       % of the knockbacks that are reduced
//
// The knockback the server sends to you (a motion packet for your own player)
// is scaled before it reaches your game. AutoJumpReset (jumpreset.go) hooks
// into the same packet, after the scaling.
// ---------------------------------------------------------------------------

type velocityState struct {
	on     bool
	h, v   int // percent of the knockback that is kept
	chance int
}

func (v *velocityState) detail() string {
	d := "§8H §7" + strconv.Itoa(v.h) + "% §8V §7" + strconv.Itoa(v.v) + "%"
	if v.chance < 100 {
		d += " §8C §7" + strconv.Itoa(v.chance) + "%"
	}
	return d
}

func init() {
	Register(Command{
		Name:        ".velocity",
		Description: "Take less knockback (horizontal / vertical in %)",
		Usage: [][]Param{
			{}, {Lit("on")}, {Lit("off")},
			{Lit("horizontal"), IntArg("0-100 %")},
			{Lit("vertical"), IntArg("0-100 %")},
			{Lit("chance"), IntArg("1-100 %")},
		},
		Run: runVelocity,
	})
	RegisterServerHook(knockbackHook)
}

func runVelocity(c *Context) {
	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}
	c.mu.Lock()
	v := &c.vel
	switch arg {
	case "", "on", "off":
		on := !v.on
		if arg == "on" {
			on = true
		} else if arg == "off" {
			on = false
		}
		v.on = on
		d := v.detail()
		c.mu.Unlock()
		c.Toggled("Velocity", d, on)
	case "horizontal", "h", "vertical", "v", "chance":
		if len(c.Args) < 2 {
			c.mu.Unlock()
			c.Err("Usage: /.velocity " + arg + " <value>")
			return
		}
		min := 0
		if arg == "chance" {
			min = 1
		}
		n, ok := parseRange(c.Args[1], min, 100)
		if ok {
			switch arg {
			case "horizontal", "h":
				v.h = n
			case "vertical", "v":
				v.v = n
			default:
				v.chance = n
			}
		}
		d, on := v.detail(), v.on
		c.mu.Unlock()
		if !ok {
			if arg == "chance" {
				c.Err("Chance must be 1 to 100 %")
			} else {
				c.Err("Value must be 0 to 100 %  (0 = no knockback, 100 = full)")
			}
			return
		}
		name := map[string]string{"h": "horizontal", "v": "vertical"}[arg]
		if name == "" {
			name = arg
		}
		c.Reply("Velocity " + name + ": " + strconv.Itoa(n) + "%")
		if on {
			c.Refresh("Velocity", d)
		}
	default:
		c.mu.Unlock()
		c.Err("Usage: /.velocity on|off | horizontal <0-100> | vertical <0-100> | chance <1-100>")
	}
}

// knockbackHook sees every motion the server sets on your own player.
func knockbackHook(s *Session, pk packet.Packet) packet.Packet {
	switch p := pk.(type) {
	case *packet.SetActorMotion:
		if p.EntityRuntimeID == s.RuntimeID {
			s.applyKnockback(&p.Velocity)
		}
	case *packet.MotionPredictionHints:
		if p.EntityRuntimeID == s.RuntimeID {
			s.applyKnockback(&p.Velocity)
		}
	}
	return pk
}

// applyKnockback scales the knockback (Velocity), then lets AutoJumpReset act.
func (s *Session) applyKnockback(vel *mgl32.Vec3) {
	s.mu.Lock()
	v := s.vel
	scale := v.on && (v.chance >= 100 || rand.Intn(100) < v.chance)
	s.mu.Unlock()
	if scale {
		vel[0] *= float32(v.h) / 100
		vel[2] *= float32(v.h) / 100
		vel[1] *= float32(v.v) / 100
	}
	s.jumpResetKnockback(vel)
}
