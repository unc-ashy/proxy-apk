package modules

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// /.timer [x|off]
//
// Speeds mining up. While a miner (/.mine, /.mine grade, /.baritonemine) is
// running, the proxy sends the server `x` input ticks for every real tick
// (x = 1.5 -> one extra tick every other tick) and holds each block for
// 1/x of the usual time. Whether the server honours it depends on the server:
// it only helps if the server counts the player's input ticks, not wall time.
// If a block is refused the miner raises its hold time again by itself.
// ---------------------------------------------------------------------------

const (
	timerMax     = 3.0
	timerDefault = 1.5
)

func init() {
	Register(Command{
		Name:        ".timer",
		Description: "Speed up mining (extra input ticks)",
		Usage: [][]Param{
			{},
			{Lit("off")},
			{StrArg("speed")},
		},
		Run: runTimer,
	})
	RegisterClientHook(timerClientHook)
}

func runTimer(c *Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := &c.mine
	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(strings.TrimSpace(c.Args[0]))
	}
	set := func(v float64) {
		if v <= 1 {
			m.timer, m.timerAcc = 1, 0
			c.Toggled("Timer", "", false)
			return
		}
		if v > timerMax {
			v = timerMax
		}
		m.timer = v
		c.Toggled("Timer", fmt.Sprintf("%.1fx", v), true)
	}
	switch arg {
	case "":
		if m.timer > 1 {
			set(1)
		} else {
			set(timerDefault)
		}
	case "off", "0", "stop":
		set(1)
	case "on":
		set(timerDefault)
	default:
		v, err := strconv.ParseFloat(strings.TrimSuffix(arg, "x"), 64)
		if err != nil || v < 1 {
			c.Err("Usage: /.timer <1.1 - 3>  (e.g. /.timer 1.5), /.timer off")
			return
		}
		set(v)
	}
}

// timerClientHook sends the extra input ticks. It runs after the miners, so
// the copies carry their final position / rotation; block actions and item
// uses are NOT repeated.
func timerClientHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	m := &s.mine
	extra := 0
	if m.timer > 1 && (m.on || s.grade.active || s.bm.active) {
		m.timerAcc += m.timer - 1
		for m.timerAcc >= 1 && extra < 3 {
			m.timerAcc--
			extra++
		}
	} else {
		m.timerAcc = 0
	}
	s.mu.Unlock()

	for i := 0; i < extra; i++ {
		cp := *p
		cp.BlockActions = protocol.Optional[[]protocol.PlayerBlockAction]{}
		cp.ItemInteractionData = protocol.Optional[protocol.UseItemTransactionData]{}
		cp.ItemStackRequest = protocol.Optional[protocol.ItemStackRequest]{}
		// the flags are a shared slice: build a new set without the actions
		flags := protocol.NewInputFlags(p.InputData.Len())
		for f := 0; f < p.InputData.Len(); f++ {
			switch f {
			case packet.InputFlagPerformBlockActions, packet.InputFlagPerformItemInteraction,
				packet.InputFlagPerformItemStackRequest, packet.InputFlagStartUsingItem:
				continue
			}
			if p.InputData.Load(f) {
				flags.Set(f)
			}
		}
		cp.InputData = flags
		s.WriteServer(&cp)
	}
	return pk
}
