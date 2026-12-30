package modules

import (
	"math/rand"
	"strconv"
	"strings"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// AutoSwitch.  Every time you hit something the proxy switches your hotbar to
// the next of the slots you picked (slot 1 -> slot 2 -> slot 1 ...), so each
// of your hits is made with the other item:
//
//	/.autoswitch on|off
//	/.autoswitch slot 1      (run it again with 2: now slots 1 and 2 are used;
//	/.autoswitch slot 2       run it with a slot that is already in the list to remove it)
//	/.autoswitch slot clear
//	/.autoswitch delay 0-5   (ms between your hit and the switch)
//	/.autoswitch chance 1-100  (% of your hits that switch)
//
// The switch is real: your game's hotbar moves too. Friends (/.friend) are
// never switched on.
// ---------------------------------------------------------------------------

type autoSwitchState struct {
	on        bool
	slots     []int // hotbar slots 0-8, in the order they were added
	delayMs   int   // 0-5
	chance    int   // 1-100
	busyUntil time.Time
}

func newAutoSwitchState() autoSwitchState { return autoSwitchState{delayMs: 1, chance: 100} }

func (a *autoSwitchState) detail() string {
	sl := "none"
	if len(a.slots) > 0 {
		parts := make([]string, len(a.slots))
		for i, v := range a.slots {
			parts[i] = strconv.Itoa(v + 1)
		}
		sl = strings.Join(parts, "-")
	}
	return sl + " " + strconv.Itoa(a.delayMs) + "ms " + strconv.Itoa(a.chance) + "%"
}

// parseRange reads "5", "5ms" or "50%" and checks min..max.
func parseRange(arg string, min, max int) (int, bool) {
	arg = strings.ToLower(strings.TrimSpace(arg))
	arg = strings.TrimSuffix(strings.TrimSuffix(arg, "%"), "ms")
	n, err := strconv.Atoi(arg)
	if err != nil || n < min || n > max {
		return 0, false
	}
	return n, true
}

func init() {
	Register(Command{
		Name:        ".autoswitch",
		Description: "After each hit, switch to your next chosen hotbar slot",
		Usage: [][]Param{
			{}, {Lit("on")}, {Lit("off")},
			{Lit("slot"), IntArg("1-9")}, {Lit("slot"), Lit("clear")},
			{Lit("delay"), IntArg("0-5 ms")},
			{Lit("chance"), IntArg("1-100 %")},
		},
		Run: runAutoSwitch,
	})
	RegisterClientHook(autoSwitchHook)
}

func runAutoSwitch(c *Context) {
	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}
	c.mu.Lock()
	a := &c.asw
	switch arg {
	case "", "on", "off":
		on := !a.on
		if arg == "on" {
			on = true
		} else if arg == "off" {
			on = false
		}
		a.on = on
		d := a.detail()
		c.mu.Unlock()
		c.Toggled("AutoSwitch", d, on)
		return
	case "slot":
		if len(c.Args) < 2 {
			c.mu.Unlock()
			c.Err("Usage: /.autoswitch slot <1-9>  (or: slot clear)")
			return
		}
		if strings.EqualFold(c.Args[1], "clear") {
			a.slots = nil
		} else {
			n, ok := parseRange(c.Args[1], 1, 9)
			if !ok {
				c.mu.Unlock()
				c.Err("Slot must be 1-9")
				return
			}
			slot, found := n-1, -1
			for i, v := range a.slots {
				if v == slot {
					found = i
				}
			}
			if found >= 0 {
				a.slots = append(a.slots[:found], a.slots[found+1:]...)
			} else {
				a.slots = append(a.slots, slot)
			}
		}
		d, on := a.detail(), a.on
		sl := append([]int(nil), a.slots...)
		c.mu.Unlock()
		if len(sl) == 0 {
			c.Reply("AutoSwitch slots: none")
		} else {
			parts := make([]string, len(sl))
			for i, v := range sl {
				parts[i] = strconv.Itoa(v + 1)
			}
			c.Reply("AutoSwitch slots: " + strings.Join(parts, ", "))
		}
		if on {
			c.Refresh("AutoSwitch", d)
		}
	case "delay", "chance":
		if len(c.Args) < 2 {
			c.mu.Unlock()
			c.Err("Usage: /.autoswitch " + arg + " <value>")
			return
		}
		var ok bool
		var n int
		if arg == "delay" {
			if n, ok = parseRange(c.Args[1], 0, 5); ok {
				a.delayMs = n
			}
		} else if n, ok = parseRange(c.Args[1], 1, 100); ok {
			a.chance = n
		}
		d, on := a.detail(), a.on
		c.mu.Unlock()
		if !ok {
			if arg == "delay" {
				c.Err("Delay must be 0 to 5 ms")
			} else {
				c.Err("Chance must be 1 to 100 %")
			}
			return
		}
		if arg == "delay" {
			c.Reply("AutoSwitch delay: " + strconv.Itoa(n) + " ms")
		} else {
			c.Reply("AutoSwitch chance: " + strconv.Itoa(n) + "%")
		}
		if on {
			c.Refresh("AutoSwitch", d)
		}
	default:
		c.mu.Unlock()
		c.Err("Usage: /.autoswitch on|off | slot <1-9> | delay <0-5> | chance <1-100>")
	}
}

// nextSlot is the slot to switch to after a hit made while holding `held`:
// the one after it in your list (the list is a loop: 1 -> 2 -> 1 -> ...). If
// you hold a slot that is not in the list, the first slot of the list.
func (a *autoSwitchState) nextSlot(held int) (int, bool) {
	if len(a.slots) == 0 {
		return 0, false
	}
	for i, v := range a.slots {
		if v == held {
			n := a.slots[(i+1)%len(a.slots)]
			return n, n != held
		}
	}
	return a.slots[0], true
}

func autoSwitchHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.InventoryTransaction)
	if !ok {
		return pk
	}
	tx, ok := p.TransactionData.(*protocol.UseItemOnEntityTransactionData)
	if !ok || tx.ActionType != int32(protocol.UseItemOnEntityActionAttack) {
		return pk
	}
	s.mu.Lock()
	// the hit itself says which slot you really hold
	held := int(tx.HotBarSlot)
	if held < 0 || held > 8 {
		held = s.inv.held
	}
	s.inv.held = held
	a := &s.asw
	if !a.on || s.entityIsFriend(tx.TargetEntityRuntimeID) || (a.chance < 100 && rand.Intn(100) >= a.chance) {
		s.mu.Unlock()
		return pk
	}
	next, ok := a.nextSlot(held)
	item := s.inv.slots[next]
	delay := time.Duration(a.delayMs) * time.Millisecond
	s.mu.Unlock()
	if ok {
		go s.switchTo(next, item, delay)
	}
	return pk // your hit goes out first, the switch follows right behind it
}

// switchTo changes the slot you hold, for real: the server is told, and your
// game's hotbar moves to the slot too, so your next hit is made with it.
func (s *Session) switchTo(slot int, item protocol.ItemInstance, delay time.Duration) {
	if delay < time.Millisecond {
		delay = time.Millisecond // the hit you just made is forwarded first
	}
	time.Sleep(delay)
	s.mu.Lock()
	s.inv.held = slot
	s.mu.Unlock()
	s.WriteServer(&packet.MobEquipment{
		EntityRuntimeID: s.RuntimeID, NewItem: item,
		InventorySlot: byte(slot), HotBarSlot: byte(slot), WindowID: 0,
	})
	_ = s.Client.WritePacket(&packet.PlayerHotBar{SelectedHotBarSlot: uint32(slot), WindowID: 0, SelectHotBarSlot: true})
}
