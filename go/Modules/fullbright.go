package modules

import (
	"math"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func init() {
	Register(Command{
		Name:        ".fullbright",
		Description: "Toggle infinite night vision",
		Run: func(c *Context) {
			if c.Toggle("fullbright") {
				_ = c.Client.WritePacket(&packet.MobEffect{
					EntityRuntimeID: c.RuntimeID,
					Operation:       packet.MobEffectAdd,
					EffectType:      packet.EffectNightVision,
					Amplifier:       0,
					Particles:       false,
					Duration:        math.MaxInt32, // effectively infinite
				})
				c.Toggled("Fullbright", "", true)
			} else {
				_ = c.Client.WritePacket(&packet.MobEffect{
					EntityRuntimeID: c.RuntimeID,
					Operation:       packet.MobEffectRemove,
					EffectType:      packet.EffectNightVision,
				})
				c.Toggled("Fullbright", "", false)
			}
		},
	})
}
