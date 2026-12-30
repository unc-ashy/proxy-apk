package modules

import (
	"math"
	"sort"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// gradeFindTarget is findTarget for the grade miner: it only returns blocks
// of the layer being mined (inside the mine box), or the obstruction the
// walker asked for.
func (s *Session) gradeFindTarget(eye [3]float64) (pos [3]int32, rid uint32, face int32, found bool) {
	g := &s.grade
	if !g.hasForce && s.onLadderCell() {
		return // not from the ladder: gradePlan walks us off it first
	}
	m := &s.mine
	if s.world.subCount() == 0 {
		return
	}
	air, ok := s.world.Air()
	if !ok {
		return
	}

	// An obstruction in the walking path.
	if g.hasForce {
		id, has := s.world.Block(g.force[0], g.force[1], g.force[2])
		if has && !isAirID(id, air) && dist(eye, center(g.force)) <= m.reach+0.35 {
			c := center(g.force)
			f := faceFor(eye[0]-c[0], eye[1]-c[1], eye[2]-c[2])
			if vf, vis := s.visibleFace(eye, g.force, air); vis {
				f = vf
			}
			return g.force, id, f, true
		}
		return
	}

	feetY := eye[1] - eyeHeight
	headX := int32(math.Floor(eye[0]))
	headZ := int32(math.Floor(eye[2]))
	x0, x1, z0, z1 := g.def.bounds()
	r := int32(math.Ceil(m.reach))
	y := g.slabY

	// First the block under our feet (we drop into the layer), then the ones near us.
	if !g.dugIn {
		switch {
		case math.Abs(feetY+0.001-float64(y+1)) <= 0.35 && headX >= x0 && headX <= x1 && headZ >= z0 && headZ <= z1 && !g.def.onLadderXZ(headX, headZ):
			if p, id, f, ok := s.digUnder(eye, air, [3]int32{headX, y, headZ}); ok {
				return p, id, f, true
			}
		case feetY < float64(y)+0.5:
			g.dugIn = true // already inside the layer
		}
	}

	type cand struct {
		pos [3]int32
		rid uint32
		d   float64
	}
	var cands []cand
	for x := headX - r; x <= headX+r; x++ {
		for z := headZ - r; z <= headZ+r; z++ {
			if x < x0 || x > x1 || z < z0 || z > z1 || g.def.onLadderXZ(x, z) {
				continue
			}
			id, has := s.world.Block(x, y, z)
			if !has || isAirID(id, air) || s.isIgnoredBlock(x, y, z, id) {
				continue
			}
			bp := [3]int32{x, y, z}
			if m.blacklist[bp] {
				continue
			}
			if !g.allowFloor && underFeet(bp, [3]float64{eye[0], feetY, eye[2]}) {
				continue
			}
			d := dist(eye, center(bp))
			if d > m.reach {
				continue
			}
			cands = append(cands, cand{bp, id, d})
		}
	}
	// Always mine the block next to the one that was just mined (the
	// nearest to it); the distance to the eye only breaks ties.
	if m.hasLast {
		lc := center(m.last)
		sort.Slice(cands, func(i, j int) bool {
			ki := dist(lc, center(cands[i].pos)) + 0.001*cands[i].d
			kj := dist(lc, center(cands[j].pos)) + 0.001*cands[j].d
			return ki < kj
		})
	} else {
		sort.Slice(cands, func(i, j int) bool { return cands[i].d < cands[j].d })
	}
	if s.fovOn() { // only the blocks in view (the view turns when none can be hit)
		keep := s.fovSelect(eye, air, len(cands), func(i int) [3]int32 { return cands[i].pos })
		in := make([]cand, 0, len(keep))
		for _, i := range keep {
			in = append(in, cands[i])
		}
		cands = in
	}
	for _, c := range cands {
		if f, vis := s.visibleFace(eye, c.pos, air); vis {
			return c.pos, c.rid, f, true
		}
	}
	for _, c := range cands { // very close blocks without a clear line
		if c.d < 1.8 {
			cc := center(c.pos)
			return c.pos, c.rid, faceFor(eye[0]-cc[0], eye[1]-cc[1], eye[2]-cc[2]), true
		}
	}
	return
}

// swingArm plays the pickaxe swing: the server (so other players see it)
// and your own client.
func (s *Session) swingArm() {
	pk := &packet.Animate{ActionType: packet.AnimateActionSwingArm, EntityRuntimeID: s.RuntimeID}
	s.WriteServer(pk)
	_ = s.Client.WritePacket(pk)
}

func wrapAngle(a float32) float32 {
	for a > 180 {
		a -= 360
	}
	for a < -180 {
		a += 360
	}
	return a
}

func clampF(v, lim float32) float32 {
	if v > lim {
		return lim
	}
	if v < -lim {
		return -lim
	}
	return v
}

// smoothAim turns YOUR camera towards the block in quick steps (max 20
// degrees per tick) so you visibly aim at what is being mined.
func (s *Session) smoothAim(eye mgl32.Vec3, clientYaw, clientPitch, yaw, pitch float32) {
	m := &s.mine
	curYaw, curPitch := clientYaw, clientPitch
	if m.tick-m.camTick <= 2 {
		curYaw, curPitch = m.camYaw, m.camPitch
	}
	dy := wrapAngle(yaw - curYaw)
	dp := pitch - curPitch
	if math.Abs(float64(dy)) < 1.0 && math.Abs(float64(dp)) < 1.0 {
		return
	}
	ny := curYaw + clampF(dy, 20)
	np := curPitch + clampF(dp, 20)
	m.camYaw, m.camPitch, m.camTick = ny, np, m.tick
	s.forceCamera(eye, ny, np)
}
