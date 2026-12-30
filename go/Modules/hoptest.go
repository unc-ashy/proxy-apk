package modules

// Hoptest: tests the teleport theory on YOUR OWN server.
//
//	/.hoptest <x> <y> <z> <step>   x y z = feet position, step = blocks per tick
//
// 1. your screen jumps to the target (MovePlayer),
// 2. each of your next inputs is rewritten to the next point of a straight line,
// 3. at the end your screen is settled on the target.
// It stops as soon as the server corrects you, so you can see what it accepts.

import (
	"fmt"
	"math"
	"strconv"
	"sync"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

const (
	hopEye     = 1.62
	hopMaxStep = 10
	hopMaxDist = 2000
)

type hopState struct {
	mu          sync.Mutex
	last        mgl32.Vec3 // last position your game sent
	seen        bool
	active      bool
	from, to    mgl32.Vec3
	pitch, yaw  float32
	done, total int
	acks        int // inputs left in which to remove the teleport acknowledgement
}

var hopStates sync.Map // *Session -> *hopState

func hopOf(s *Session) *hopState {
	v, _ := hopStates.LoadOrStore(s, &hopState{})
	return v.(*hopState)
}

func (s *Session) hopShow(pos mgl32.Vec3, pitch, yaw float32) {
	_ = s.Client.WritePacket(&packet.MovePlayer{
		EntityRuntimeID: s.RuntimeID,
		Position:        pos,
		Pitch:           pitch,
		Yaw:             yaw,
		HeadYaw:         yaw,
		Mode:            packet.MoveModeTeleport,
	})
}

func runHopTest(c *Context) {
	if !c.Own {
		c.Err("Hoptest only works on your own server profile.")
		return
	}
	var v [4]float64
	if len(c.Args) != 4 {
		c.Reply("Usage: /.hoptest <x> <y> <z> <step>")
		return
	}
	for i := range v {
		n, err := strconv.ParseFloat(c.Args[i], 32)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			c.Reply("Not a number: " + c.Args[i])
			return
		}
		v[i] = n
	}
	if v[3] < 0.1 || v[3] > hopMaxStep {
		c.Reply(fmt.Sprintf("Step must be 0.1 to %d blocks.", hopMaxStep))
		return
	}

	h := hopOf(c.Session)
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.seen || h.active {
		c.Reply("Not ready (no position yet, or a test is running).")
		return
	}
	to := mgl32.Vec3{float32(v[0]), float32(v[1] + hopEye), float32(v[2])}
	dist := float64(to.Sub(h.last).Len())
	if dist > hopMaxDist {
		c.Reply(fmt.Sprintf("Too far (max %d blocks).", hopMaxDist))
		return
	}
	h.from, h.to = h.last, to
	h.done, h.total = 0, int(math.Max(1, math.Ceil(dist/v[3])))
	h.active = true
	c.hopShow(to, h.pitch, h.yaw)
	c.Reply(fmt.Sprintf("Hoptest: %.1f blocks in %d hops (about %.1f s).", dist, h.total, float64(h.total)/20))
}

func hopClient(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	h := hopOf(s)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pitch, h.yaw = p.Pitch, p.Yaw
	// Your game answers the fake teleports; the server never asked for that.
	if h.active || h.acks > 0 {
		p.InputData.Unset(packet.InputFlagHandledTeleport)
	}
	if !h.active && h.acks > 0 {
		h.acks--
	}
	if !h.active {
		h.last, h.seen = p.Position, true
		return pk
	}
	h.done++
	next := h.from.Add(h.to.Sub(h.from).Mul(float32(h.done) / float32(h.total)))
	p.Delta = next.Sub(h.last)
	p.Position, h.last = next, next
	if h.done >= h.total {
		h.active, h.acks = false, 40
		s.hopShow(h.to, p.Pitch, p.Yaw)
		s.Good(fmt.Sprintf("Hoptest: all %d hops sent.", h.total))
	}
	return pk
}

// hopServer stops the test when the server disagrees.
func hopServer(s *Session, pk packet.Packet) packet.Packet {
	var pos mgl32.Vec3
	switch p := pk.(type) {
	case *packet.CorrectPlayerMovePrediction:
		pos = p.Position
	case *packet.MovePlayer:
		if p.EntityRuntimeID != s.RuntimeID {
			return pk
		}
		pos = p.Position
	default:
		return pk
	}
	h := hopOf(s)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active {
		h.active = false
		h.last = pos
		s.hopShow(pos, h.pitch, h.yaw)
		s.Err(fmt.Sprintf("Hoptest: server corrected you at hop %d of %d.", h.done, h.total))
		return nil
	}
	return pk
}

func init() {
	RegisterClientHook(hopClient)
	RegisterServerHook(hopServer)
	Register(Command{
		Name:        ".hoptest",
		Description: "Test hop movement (own server only)",
		Usage:       [][]Param{{FloatArg("x"), FloatArg("y"), FloatArg("z"), FloatArg("step")}},
		Run:         runHopTest,
	})
}