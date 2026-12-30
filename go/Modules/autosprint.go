package modules

import (
	"strings"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// /.autosprint on|off: while you walk forward the server is told you sprint
// (you never have to double-tap forward). Only the input the server sees is
// changed; your own game keeps its normal walking animation and speed.
// ---------------------------------------------------------------------------

type sprintState struct {
	on        bool
	sprinting bool
}

func init() {
	Register(Command{
		Name:        ".autosprint",
		Description: "Always sprint while moving forward",
		Usage:       [][]Param{{}, {Lit("on")}, {Lit("off")}},
		Run: func(c *Context) {
			arg := ""
			if len(c.Args) > 0 {
				arg = strings.ToLower(c.Args[0])
			}
			c.mu.Lock()
			on := !c.sprint.on
			switch arg {
			case "on":
				on = true
			case "off":
				on = false
			}
			c.sprint.on, c.sprint.sprinting = on, false
			c.mu.Unlock()
			c.Toggled("AutoSprint", "", on)
		},
	})
	RegisterClientHook(autoSprintHook)
}

func autoSprintHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.sprint
	if !st.on || s.grade.active { // (the auto-miner drives its own movement)
		return pk
	}
	set := func(f int) {
		if !p.InputData.Load(f) {
			p.InputData.Set(f)
		}
	}
	forward := p.MoveVector[1] > 0.3
	sneaking := p.InputData.Load(packet.InputFlagSneaking)
	if forward && !sneaking {
		set(packet.InputFlagSprintDown)
		set(packet.InputFlagSprinting)
		if !st.sprinting {
			set(packet.InputFlagStartSprinting)
			st.sprinting = true
		}
	} else if st.sprinting {
		set(packet.InputFlagStopSprinting)
		st.sprinting = false
	}
	return pk
}
