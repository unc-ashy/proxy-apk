package modules

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func init() {
	Register(Command{
		Name:        ".disconnect",
		Description: "Auto-disconnect when health reaches a threshold",
		Usage:       [][]Param{{}, {IntArg("health")}, {Lit("off")}, {Lit("status")}},
		Run:         runDisconnect,
	})
	RegisterServerHook(disconnectServerHook)
}

func runDisconnect(c *Context) {
	c.mu.Lock()
	defer c.mu.Unlock()

	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}

	switch arg {
	case "", "off", "0":
		c.disconnectAt = 0
		c.Toggled("Auto-Disconnect", "", false)
	case "status":
		if c.disconnectAt <= 0 {
			c.Reply(fmt.Sprintf("Auto-disconnect OFF  (health now ≈ %.1f)", c.lastHealth))
		} else {
			c.Reply(fmt.Sprintf("Auto-disconnect at ≤ %.0f HP  (health now ≈ %.1f)", c.disconnectAt, c.lastHealth))
		}
	default:
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 {
			c.Reply("Usage: /.disconnect <health> | /.disconnect off | /.disconnect status")
			c.Reply("Example: /.disconnect 6  → leave when you hit 6 HP or less")
			return
		}
		if n > 20 {
			c.Reply("Health threshold should be 1–20 (normal max is 20)")
			return
		}
		c.disconnectAt = float32(n)
		c.Toggled("Auto-Disconnect", fmt.Sprintf("%d HP", n), true)
	}
}

func disconnectServerHook(s *Session, pk packet.Packet) packet.Packet {
	ua, ok := pk.(*packet.UpdateAttributes)
	if !ok || ua.EntityRuntimeID != s.RuntimeID {
		return pk
	}

	var health float32
	found := false
	for _, a := range ua.Attributes {
		if a.Name == "minecraft:health" {
			health = a.Value
			found = true
			break
		}
	}
	if !found {
		return pk
	}

	s.mu.Lock()
	s.lastHealth = health
	threshold := s.disconnectAt
	s.mu.Unlock()

	if threshold > 0 && health <= threshold {
		// Tell the client why, then close both sides.
		_ = s.Client.WritePacket(&packet.Disconnect{
			Reason:  packet.DisconnectReasonNoFailOccurred, // generic / clean
			Message: fmt.Sprintf("§cAuto-disconnect: health reached %.1f (threshold %.0f)", health, threshold),
		})
		_ = s.Client.Close()
	}
	return pk
}
