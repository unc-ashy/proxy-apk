package modules

import (
	"math"
	"strings"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// disablerTickMax is for bypass — leave at max.
// Default OFF: a warning is shown in chat after joining. Turn it on with
// /.disabler. Confirm twice to turn it off again.
const disablerTickMax = uint64(math.MaxInt64)

const (
	boostMoveZ         = float32(-0.333333)
	boostJitter        = float32(0.02)
	boostHash          = uint32(0x9E3779B1)
	boostFlagEvery     = 3
	boostJitterEnabled = false
	disablerConfirmMS  = int64(20_000)
)

func boostOffset(hash uint32, axis uint32) float32 {
	return float32(int32((uint64(hash)+uint64(axis))%3)-1) * boostJitter
}

type disablerState struct {
	mu             sync.Mutex
	active         bool
	holds          int
	confirmUntilMs int64
}

func (s *disablerState) effectiveActive() bool {
	return s.active || s.holds > 0
}

func (s *Session) disabler() *disablerState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disablerSt == nil {
		s.disablerSt = &disablerState{active: false} // off until /.disabler
	}
	return s.disablerSt
}

// DisablerHold temporarily forces the disabler on (ref-counted).
func DisablerHold(s *Session) {
	st := s.disabler()
	st.mu.Lock()
	st.holds++
	st.mu.Unlock()
}

// DisablerRelease releases a previous DisablerHold.
func DisablerRelease(s *Session) {
	st := s.disabler()
	st.mu.Lock()
	if st.holds > 0 {
		st.holds--
	}
	st.mu.Unlock()
}

func disablerIsActive(s *Session) bool {
	st := s.disabler()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.effectiveActive()
}

func init() {
	Register(Command{
		Name:        ".disabler",
		Description: "Anticheat disabler (OFF by default, /.disabler to toggle)",
		Usage: [][]Param{
			{},
			{Lit("on")},
			{Lit("off")},
			{Lit("toggle")},
			{Lit("status")},
		},
		Run: runDisabler,
	})
	RegisterClientHook(disablerClientHook)
}

func runDisabler(c *Context) {
	st := c.disabler()
	sub := ""
	if len(c.Args) > 0 {
		sub = strings.ToLower(c.Args[0])
	}
	now := time.Now().UnixMilli()

	st.mu.Lock()
	wasActive := st.active
	confirmOpen := st.confirmUntilMs > now

	switch sub {
	case "on":
		st.active = true
		st.confirmUntilMs = 0
	case "status":
		on := st.effectiveActive()
		st.mu.Unlock()
		c.Toggled("Disabler", "", on)
		return
	case "", "off", "toggle":
		if !wasActive {
			if sub == "off" {
				st.mu.Unlock()
				c.Toggled("Disabler", "", false)
				return
			}
			st.active = true
			st.confirmUntilMs = 0
			break
		}
		if !confirmOpen {
			st.confirmUntilMs = now + disablerConfirmMS
			st.mu.Unlock()
			c.Reply("Disabling the disabler drops you from the server. Run /.disabler again to confirm.")
			return
		}
		st.active = false
		st.confirmUntilMs = 0
	default:
		st.mu.Unlock()
		c.Reply("Usage: /.disabler on|off|toggle|status")
		return
	}

	on := st.active
	st.mu.Unlock()

	c.Toggled("Disabler", "", on)
	if !on {
		c.Err("Reconnect now, the server will drop you.")
	}
}

func disablerClientHook(s *Session, pk packet.Packet) packet.Packet {
	pai, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	ApplyDisabler(s, pai)
	return pk
}

// ApplyDisabler mutates PlayerAuthInput when the disabler is active.
func ApplyDisabler(s *Session, pai *packet.PlayerAuthInput) {
	st := s.disabler()
	st.mu.Lock()
	active := st.effectiveActive()
	st.mu.Unlock()
	if !active {
		return
	}

	if boostJitterEnabled && pai.MoveVector[1] == boostMoveZ {
		return
	}

	realTick := uint32(pai.Tick)

	if boostJitterEnabled {
		h := realTick * boostHash
		pai.Position[0] += boostOffset(h, 0)
		pai.Position[1] += boostOffset(h, 1)
		pai.Position[2] += boostOffset(h, 2)
	}

	pai.MoveVector[1] = boostMoveZ
	pai.Tick = disablerTickMax

	if realTick%boostFlagEvery == 0 {
		pai.InputData.Set(packet.InputFlagStartJumping)
	}
}
