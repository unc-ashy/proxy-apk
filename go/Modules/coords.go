package modules

import (
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func init() {
	Register(Command{
		Name:        ".coordinates",
		Description: "Toggle realtime coordinates on the action bar",
		Usage:       [][]Param{{}},
		Run:         runCoordinates,
	})
	Register(Command{
		Name:        ".tpfly",
		Description: "Fly to X Y Z (phase, fast). /.tpfly stop to cancel",
		Usage: [][]Param{
			{Lit("stop")},
			{FloatArg("x"), FloatArg("y"), FloatArg("z")},
			{StrArg("x"), StrArg("y"), StrArg("z")},
		},
		Run: runTPFly,
	})
	RegisterClientHook(coordsClientHook)
}

func runCoordinates(c *Context) {
	c.mu.Lock()
	c.showCoords = !c.showCoords
	on := c.showCoords
	c.mu.Unlock()
	if on {
		c.Toggled("Coordinates", "", true)
	} else {
		c.Toggled("Coordinates", "", false)
		c.hudSetCoords("")
	}
}

func runTPFly(c *Context) {
	if len(c.Args) >= 1 && strings.EqualFold(c.Args[0], "stop") {
		c.mu.Lock()
		was := c.tpFlyOn
		c.tpFlyOn = false
		c.mu.Unlock()
		c.revokeFlyLB()
		if was {
			c.Reply("TPFly stopped")
			c.Notify("TPFly", false)
		} else {
			c.Reply("TPFly was not active")
		}
		return
	}
	if len(c.Args) < 3 {
		c.Reply("Usage: /.tpfly <x> <y> <z>  |  /.tpfly stop")
		return
	}
	x, err1 := strconv.ParseFloat(c.Args[0], 64)
	y, err2 := strconv.ParseFloat(c.Args[1], 64)
	z, err3 := strconv.ParseFloat(c.Args[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		c.Reply("Usage: /.tpfly <x> <y> <z>  (numbers)  |  /.tpfly stop")
		return
	}

	c.mu.Lock()
	c.tpFlyOn = true
	c.tpFlyTarget = [3]float64{x, y, z}
	c.mu.Unlock()

	c.grantFlyLB() // includes NoClip phase
	c.Reply(fmt.Sprintf("TPFly → %.1f %.1f %.1f  (phase, /.tpfly stop to cancel)", x, y, z))
	c.NotifyText(fmt.Sprintf("§b§lTPFly §r§8» §e%.0f %.0f %.0f", x, y, z))
	log.Printf("[tpfly] start → %.2f %.2f %.2f", x, y, z)
}

func coordsClientHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pos = [3]float32{p.Position[0], p.Position[1], p.Position[2]}

	if s.showCoords {
		feetY := p.Position[1] - eyeHeight
		text := fmt.Sprintf("§bXYZ §f%.1f §7/ §f%.1f §7/ §f%.1f", p.Position[0], feetY, p.Position[2])
		s.hudSetCoords(text)
	}

	if s.tpFlyOn {
		s.tpFlyStep(p)
	}
	return pk
}

// tpFlyStep: fast phase-flight along the full path (server sees continuous
// movement; client is pushed hard so it feels near-instant).
func (s *Session) tpFlyStep(p *packet.PlayerAuthInput) {
	const flySpeed = 0.55
	tgt := s.tpFlyTarget
	eyeTgt := [3]float64{tgt[0], tgt[1] + eyeHeight, tgt[2]}

	m := &s.mine
	if !m.flyGranted {
		s.grantFlyLB()
		m.flyPos = p.Position
		m.hasFlyPos = true
	}
	if !m.hasFlyPos {
		m.flyPos = p.Position
		m.hasFlyPos = true
	}
	eye := [3]float64{float64(m.flyPos[0]), float64(m.flyPos[1]), float64(m.flyPos[2])}

	tx := eyeTgt[0] - eye[0]
	ty := eyeTgt[1] - eye[1]
	tz := eyeTgt[2] - eye[2]
	d := math.Sqrt(tx*tx + ty*ty + tz*tz)

	if d < 0.8 {
		s.tpFlyOn = false
		p.Position = mgl32.Vec3{float32(eyeTgt[0]), float32(eyeTgt[1]), float32(eyeTgt[2])}
		s.pos = [3]float32{float32(eyeTgt[0]), float32(eyeTgt[1]), float32(eyeTgt[2])}
		s.revokeFlyLB()
		s.NotifyText("§aTPFly §farrived")
		log.Printf("[tpfly] arrived %.2f %.2f %.2f", tgt[0], tgt[1], tgt[2])
		return
	}

	step := flySpeed
	if step > d {
		step = d
	}
	nx := eye[0] + tx/d*step
	ny := eye[1] + ty/d*step
	nz := eye[2] + tz/d*step
	m.flyPos = mgl32.Vec3{float32(nx), float32(ny), float32(nz)}
	p.Position = m.flyPos
	p.InputData.Set(packet.InputFlagStartFlying)
	p.InputData.Unset(packet.InputFlagStopFlying)
	s.pos = [3]float32{m.flyPos[0], m.flyPos[1], m.flyPos[2]}

	vx := float32(tx / d * step * 20)
	vy := float32(ty / d * step * 20)
	vz := float32(tz / d * step * 20)
	_ = s.Client.WritePacket(&packet.SetActorMotion{
		EntityRuntimeID: s.RuntimeID,
		Velocity:        mgl32.Vec3{vx, vy, vz},
		Tick:            p.Tick,
	})
	s.applyFlyLBPath(p)
}
