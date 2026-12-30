package modules

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Tracers: an aqua line ("leash") from in front of your camera to every
// player in range, drawn with the LinePack particle (see ../linepack.go).
// Only you see it.

const (
	tracerParticle = "ace:tracer_line" // aqua line dot from the LinePack resource pack
	tracerSpacing  = 0.35              // blocks between two dots (dense enough to look like one line)
	tracerMaxDots  = 60                // per line
	tracerMax      = 12                // nearest players that get a line
)

func init() {
	Register(Command{
		Name:        ".tracers",
		Description: "Draw a leash to the players in range",
		Usage:       [][]Param{{}, {Lit("range"), IntArg("blocks")}},
		Run:         runTracers,
	})
	RegisterClientHook(tracersHook)
}

func runTracers(c *Context) {
	if len(c.Args) >= 1 && strings.EqualFold(c.Args[0], "range") {
		c.mu.Lock()
		cur := c.tracerRange
		c.mu.Unlock()
		if cur <= 0 {
			cur = 32
		}
		if len(c.Args) < 2 {
			c.Reply(fmt.Sprintf("Tracer range is %d blocks. Use /.tracers range <5-128>", cur))
			return
		}
		n, err := strconv.Atoi(c.Args[1])
		if err != nil || n < 5 || n > 128 {
			c.Err("Range must be 5-128 blocks")
			return
		}
		c.mu.Lock()
		c.tracerRange = n
		c.mu.Unlock()
		c.Reply(fmt.Sprintf("Tracer range set to %d blocks", n))
		return
	}
	c.mu.Lock()
	c.tracers = !c.tracers
	on := c.tracers
	c.mu.Unlock()
	c.Toggled("Tracers", "", on)
}

func tracersHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	if !s.tracers {
		s.mu.Unlock()
		return pk
	}
	s.tracerTick++
	if s.tracerTick%5 != 0 { // 4 refreshes per second
		s.mu.Unlock()
		return pk
	}
	rng := float64(s.tracerRange)
	if rng <= 0 {
		rng = 32
	}
	eye := p.Position
	type target struct {
		pos mgl32.Vec3
		d   float64
	}
	var ts []target
	for id, e := range s.ents {
		if id == s.RuntimeID || !strings.HasPrefix(e.kind, "player:") || s.entityIsFriend(id) {
			continue
		}
		dx := float64(e.pos[0] - eye[0])
		dy := float64(e.pos[1] - eye[1])
		dz := float64(e.pos[2] - eye[2])
		d := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if d > rng || d < 1.5 {
			continue
		}
		ts = append(ts, target{e.pos, d})
	}
	dim := byte(s.mine.dimension)
	s.mu.Unlock()
	if len(ts) == 0 {
		return pk
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].d < ts[j].d })
	if len(ts) > tracerMax {
		ts = ts[:tracerMax]
	}

	// start point: just in front of the camera, a little below it
	yaw := float64(p.Yaw) * math.Pi / 180
	pitch := float64(p.Pitch) * math.Pi / 180
	fx := -math.Sin(yaw) * math.Cos(pitch)
	fy := -math.Sin(pitch)
	fz := math.Cos(yaw) * math.Cos(pitch)
	start := mgl32.Vec3{
		eye[0] + float32(fx*0.9),
		eye[1] + float32(fy*0.9) - 0.25,
		eye[2] + float32(fz*0.9),
	}

	for _, t := range ts {
		end := mgl32.Vec3{t.pos[0], t.pos[1] - 0.6, t.pos[2]} // roughly the player's chest
		seg := end.Sub(start)
		length := float64(seg.Len())
		n := int(length / tracerSpacing)
		if n > tracerMaxDots {
			n = tracerMaxDots
		}
		for i := 1; i <= n; i++ {
			f := float32(i) / float32(n+1)
			pt := start.Add(seg.Mul(f))
			_ = s.Client.WritePacket(&packet.SpawnParticleEffect{
				Dimension:      dim,
				EntityUniqueID: -1,
				Position:       pt,
				ParticleName:   tracerParticle,
			})
		}
	}
	return pk
}
