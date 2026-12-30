package modules

import (
	"container/heap"
	"fmt"
	"log"
	"math"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Walker speeds in blocks per tick (20 ticks = 1 second).
const (
	walkSpeed  = 0.28 // sprint speed (5.6 blocks/s)
	climbSpeed = 0.115
	riseSpeed  = 0.20
	fallSpeed  = 0.40
)

// Cell kinds seen by the path finder.
const (
	kUnknown = 0
	kAir     = 1
	kSolid   = 2
	kLadder  = 3
	kAvoid   = 4 // liquids etc. the user told us to stay away from (see baritone.go)
)

var navDirs = [][2]int32{{1, 0}, {-1, 0}, {0, 1}, {0, -1}, {1, 1}, {1, -1}, {-1, 1}, {-1, -1}}

// navState is the walker. The proxy keeps its own authoritative position and
// pushes it to the real client every tick (MovePlayer reset), and into the
// PlayerAuthInput that goes to the server.
type navState struct {
	active    bool
	done      bool // arrived (consumed by the phase code)
	failed    bool // gave up (consumed by the phase code)
	path      [][3]int32
	breaks    map[int][][3]int32 // blocks to mine before entering path[idx]
	idx       int
	final     bool // after the last cell, walk to an exact x/z
	finalX    float64
	finalZ    float64
	pos       mgl32.Vec3 // feet position
	hasPos    bool
	lastYaw   float32
	steps     int
	forceWait int
}

// ---- planner ----

type planEnv struct {
	s          *Session
	air        uint32
	def        *MineDef
	allowBreak bool
	lo, hi     [3]int32

	// Open-world mode (used by /.baritonemine). breakOK decides which blocks
	// may be mined on the way; dig additionally allows tunnelling stairs up
	// and down through solid rock.
	breakOK func(x, y, z int32) bool
	dig     bool
	noClear bool // ignore the lava/gravel clearance (we start inside the zone)
}

func (e *planEnv) setBounds(a, b [3]int32, margin int32) {
	for i := 0; i < 3; i++ {
		lo, hi := a[i], b[i]
		if lo > hi {
			lo, hi = hi, lo
		}
		m := margin
		if i == 1 {
			m = 8
		}
		e.lo[i] = lo - m
		e.hi[i] = hi + m
	}
}

func (e *planEnv) inBounds(c [3]int32) bool {
	for i := 0; i < 3; i++ {
		if c[i] < e.lo[i] || c[i] > e.hi[i] {
			return false
		}
	}
	return true
}

func (e *planEnv) kind(x, y, z int32) int {
	if e.def != nil && e.def.isLadder(x, y, z) {
		return kLadder
	}
	id, has := e.s.world.Block(x, y, z)
	if !has {
		return kUnknown
	}
	// Keep clear of lava / gravel (baritone.go): the whole zone is off limits.
	if !e.noClear && e.s.bm.active && e.s.bm.clearance > 0 && e.s.bm.hz.near(x, y, z, int32(e.s.bm.clearance)) {
		return kAvoid
	}
	if isAirID(id, e.air) || e.s.grade.passRID[id] {
		return kAir
	}
	if e.s.bm.avoid[id] {
		return kAvoid
	}
	return kSolid
}

func (e *planEnv) canBreak(x, y, z int32) bool {
	if !e.allowBreak {
		return false
	}
	if e.breakOK != nil {
		return e.breakOK(x, y, z)
	}
	if e.def == nil {
		return false
	}
	x0, x1, z0, z1 := e.def.bounds()
	if x < x0-1 || x > x1+1 || z < z0-1 || z > z1+1 {
		return false
	}
	if e.s.mine.blacklist[[3]int32{x, y, z}] {
		return false
	}
	id, _ := e.s.world.Block(x, y, z)
	return !e.s.isIgnoredBlock(x, y, z, id)
}

// pass: can the body occupy this cell? brk: a block has to be mined first.
func (e *planEnv) pass(x, y, z int32) (ok, brk bool) {
	switch e.kind(x, y, z) {
	case kAir, kLadder:
		return true, false
	case kSolid:
		if e.canBreak(x, y, z) {
			return true, true
		}
	}
	return false, false
}

// clear: feet and head cell are free without mining.
func (e *planEnv) clear(x, y, z int32) bool {
	a, ab := e.pass(x, y, z)
	b, bb := e.pass(x, y+1, z)
	return a && b && !ab && !bb
}

// standable: the player can stand with feet in this cell.
func (e *planEnv) standable(x, y, z int32) (bool, [][3]int32) {
	okF, bF := e.pass(x, y, z)
	if !okF {
		return false, nil
	}
	okH, bH := e.pass(x, y+1, z)
	if !okH {
		return false, nil
	}
	if e.kind(x, y, z) != kLadder && e.kind(x, y-1, z) != kSolid {
		return false, nil
	}
	var brk [][3]int32
	if bF {
		brk = append(brk, [3]int32{x, y, z})
	}
	if bH {
		brk = append(brk, [3]int32{x, y + 1, z})
	}
	return true, brk
}

type pmove struct {
	to   [3]int32
	cost float64
	brk  [][3]int32
}

func brkCost(b [][3]int32) float64 { return float64(len(b)) * 6 }

func (e *planEnv) neighbors(c [3]int32) []pmove {
	x, y, z := c[0], c[1], c[2]
	out := make([]pmove, 0, 16)

	// Ladder: climb up / down inside the ladder column.
	if e.def != nil && e.kind(x, y, z) == kLadder {
		if e.def.isLadder(x, y+1, z) {
			out = append(out, pmove{to: [3]int32{x, y + 1, z}, cost: 1.3})
		}
		if e.def.isLadder(x, y-1, z) {
			out = append(out, pmove{to: [3]int32{x, y - 1, z}, cost: 1.0})
		}
	}

	// Dig a shaft straight down: mine the block under our feet and drop into it.
	if e.dig {
		if okD, bD := e.pass(x, y-1, z); okD && bD && e.kind(x, y-2, z) == kSolid {
			brk := [][3]int32{{x, y - 1, z}}
			out = append(out, pmove{to: [3]int32{x, y - 1, z}, cost: 1.2 + brkCost(brk), brk: brk})
		}
	}

	for _, d := range navDirs {
		nx, nz := x+d[0], z+d[1]
		diag := d[0] != 0 && d[1] != 0
		base := 1.0
		if diag {
			base = 1.414
			// no cutting corners
			if !e.clear(x+d[0], y, z) || !e.clear(x, y, z+d[1]) {
				continue
			}
		}

		// same level
		if ok, brk := e.standable(nx, y, nz); ok {
			out = append(out, pmove{to: [3]int32{nx, y, nz}, cost: base + brkCost(brk), brk: brk})
		}
		if diag {
			continue
		}

		// one block up (a jump): needs head room above the current cell
		if okUp, bUp := e.pass(x, y+2, z); okUp && !bUp {
			if ok, brk := e.standable(nx, y+1, nz); ok {
				out = append(out, pmove{to: [3]int32{nx, y + 1, nz}, cost: base + 1.5 + brkCost(brk), brk: brk})
			}
		}

		// step off an edge / into a hole and drop 1..3 blocks
		if e.clear(nx, y, nz) {
			for k := int32(1); k <= 3; k++ {
				ok, brk := e.pass(nx, y-k, nz)
				if !ok || brk {
					break
				}
				if st, sb := e.standable(nx, y-k, nz); st {
					out = append(out, pmove{to: [3]int32{nx, y - k, nz}, cost: base + 1 + float64(k)*0.7, brk: sb})
					break
				}
			}
		}

		if !e.dig {
			continue
		}

		// Tunnel a stair UP: mine the block above our head first, then step up
		// into the next column (whose feet/head cells may need mining too).
		if okUp, bUp := e.pass(x, y+2, z); okUp && bUp {
			if ok, brk := e.standable(nx, y+1, nz); ok {
				all := append([][3]int32{{x, y + 2, z}}, brk...)
				out = append(out, pmove{to: [3]int32{nx, y + 1, nz}, cost: base + 1.5 + brkCost(all), brk: all})
			}
		}

		// Tunnel a stair DOWN: mine the three cells of the next column
		// (walking in at head height, then dropping one block).
		okA, bA := e.pass(nx, y+1, nz)
		okB, bB := e.pass(nx, y, nz)
		okC, bC := e.pass(nx, y-1, nz)
		if okA && okB && okC && (bA || bB || bC) && e.kind(nx, y-2, nz) == kSolid {
			var brk [][3]int32
			if bA {
				brk = append(brk, [3]int32{nx, y + 1, nz})
			}
			if bB {
				brk = append(brk, [3]int32{nx, y, nz})
			}
			if bC {
				brk = append(brk, [3]int32{nx, y - 1, nz})
			}
			out = append(out, pmove{to: [3]int32{nx, y - 1, nz}, cost: base + 1.5 + brkCost(brk), brk: brk})
		}
	}
	return out
}

type hItem struct {
	c [3]int32
	f float64
}
type hHeap []hItem

func (h hHeap) Len() int            { return len(h) }
func (h hHeap) Less(i, j int) bool  { return h[i].f < h[j].f }
func (h hHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *hHeap) Push(x interface{}) { *h = append(*h, x.(hItem)) }
func (h *hHeap) Pop() interface{} {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

type pnode struct {
	g      float64
	parent [3]int32
	has    bool
	brk    [][3]int32
	closed bool
}

// search is A*. The returned path does NOT contain the start cell. breaks[i]
// lists the blocks that must be mined before entering path[i].
func (e *planEnv) search(start [3]int32, goal func([3]int32) bool, h func([3]int32) float64, maxNodes int) ([][3]int32, map[int][][3]int32, bool) {
	nodes := map[[3]int32]*pnode{start: {g: 0}}
	open := &hHeap{}
	heap.Push(open, hItem{c: start, f: h(start)})
	expanded := 0
	for open.Len() > 0 {
		it := heap.Pop(open).(hItem)
		cur := nodes[it.c]
		if cur.closed {
			continue
		}
		cur.closed = true
		if goal(it.c) {
			var rev [][3]int32
			var revB [][][3]int32
			c := it.c
			for {
				nd := nodes[c]
				if !nd.has {
					break
				}
				rev = append(rev, c)
				revB = append(revB, nd.brk)
				c = nd.parent
			}
			path := make([][3]int32, len(rev))
			br := map[int][][3]int32{}
			for i := range rev {
				j := len(rev) - 1 - i
				path[i] = rev[j]
				if len(revB[j]) > 0 {
					br[i] = revB[j]
				}
			}
			return path, br, true
		}
		expanded++
		if expanded > maxNodes {
			break
		}
		for _, mv := range e.neighbors(it.c) {
			if !e.inBounds(mv.to) {
				continue
			}
			g := cur.g + mv.cost
			nd, ok := nodes[mv.to]
			if ok && (nd.closed || nd.g <= g) {
				continue
			}
			if !ok {
				nd = &pnode{}
				nodes[mv.to] = nd
			}
			nd.g, nd.parent, nd.has, nd.brk = g, it.c, true, mv.brk
			heap.Push(open, hItem{c: mv.to, f: g + h(mv.to)})
		}
	}
	return nil, nil, false
}

// ---- helpers ----

// cellOfFeet is the cell the player's feet are in.
// learnWalkThrough: if the block your feet are inside is not air (carpet,
// snow layer ...) it is a block you can walk through, so the planner treats
// that block type as free space from now on.
func (s *Session) learnWalkThrough() {
	c := s.cellOfFeet()
	id, has := s.world.Block(c[0], c[1], c[2])
	air, ok := s.world.Air()
	if !has || !ok || isAirID(id, air) || s.grade.passRID[id] {
		return
	}
	s.grade.passRID[id] = true
	log.Printf("[nav] learned walk-through block rid=%d (you are standing in it at %v)", id, c)
}

// debugNav logs what surrounds a cell, to diagnose "no path" problems.
func (s *Session) debugNav(c [3]int32) {
	log.Printf("[nav] no path from %v. Block ids (rid, 'air' = free) around you, y-1 / y / y+1:", c)
	air, _ := s.world.Air()
	for dz := int32(-1); dz <= 1; dz++ {
		for dx := int32(-1); dx <= 1; dx++ {
			line := ""
			for dy := int32(-1); dy <= 1; dy++ {
				id, has := s.world.Block(c[0]+dx, c[1]+dy, c[2]+dz)
				switch {
				case !has:
					line += "  ?    "
				case isAirID(id, air):
					line += " air   "
				default:
					line += fmt.Sprintf(" %-5d ", id)
				}
			}
			log.Printf("[nav]   dx=%+d dz=%+d : %s", dx, dz, line)
		}
	}
}

func (s *Session) cellOfFeet() [3]int32 {
	f := s.feetPos()
	return [3]int32{
		int32(math.Floor(f[0])),
		int32(math.Floor(f[1] + 0.05)),
		int32(math.Floor(f[2])),
	}
}

func (s *Session) blockSolid(b [3]int32) bool {
	air, ok := s.world.Air()
	if !ok {
		return false
	}
	id, has := s.world.Block(b[0], b[1], b[2])
	return has && !isAirID(id, air)
}

func (s *Session) navCancel() {
	n := &s.grade.nav
	n.active, n.done, n.failed = false, false, false
	n.path, n.breaks, n.idx = nil, nil, 0
	n.final = false
	n.hasPos = false
	n.forceWait = 0
	s.grade.hasForce = false
}

func (s *Session) navBegin(path [][3]int32, breaks map[int][][3]int32, final bool, fx, fz float64) {
	n := &s.grade.nav
	n.active, n.done, n.failed = true, false, false
	n.path, n.breaks, n.idx = path, breaks, 0
	n.final, n.finalX, n.finalZ = final, fx, fz
	n.hasPos = false
	n.steps = 0
	n.forceWait = 0
}

// navToPoint walks to an exact lobby point: A* to the block, then straight to
// the exact spot. Falls back to a straight walk if no path can be found
// (for example when the chunks are not loaded).
func (s *Session) navToPoint(x, y, z float64) {
	s.learnWalkThrough()
	start := s.cellOfFeet()
	goalCell := [3]int32{int32(math.Floor(x)), int32(math.Round(y)), int32(math.Floor(z))}
	air, ok := s.world.Air()
	if ok && s.world.subCount() > 0 {
		env := &planEnv{s: s, air: air}
		env.setBounds(start, goalCell, 25)
		gc := center(goalCell)
		goal := func(c [3]int32) bool { return c == goalCell }
		h := func(c [3]int32) float64 { return dist(center(c), gc) }
		if path, br, found := env.search(start, goal, h, 25000); found {
			log.Printf("[nav] path to %.1f,%.1f,%.1f: %d steps", x, y, z, len(path))
			s.navBegin(path, br, true, x, z)
			return
		}
		log.Printf("[nav] no path to %.1f,%.1f,%.1f - walking straight", x, y, z)
	}
	s.navBegin(nil, nil, true, x, z)
}

// navApply writes the walker position into the packet and pushes it to the client.
//
// Smooth walking: while the move is flat the real client walks by itself
// (we only give it a velocity); the client is snapped (reset) onto the
// proxy's position only when it drifts away, or for climbing / jumping /
// falling. That is what removes the stutter of a reset every tick.
func (s *Session) navApply(p *packet.PlayerAuthInput, feet mgl32.Vec3, yaw float32, climbing bool, vel mgl32.Vec3) {
	g := &s.grade
	clientPos := p.Position
	clientYaw, clientPitch := p.Yaw, p.Pitch
	eye := mgl32.Vec3{feet[0], feet[1] + eyeHeight, feet[2]}

	p.Position = eye
	p.Delta = vel
	p.Yaw, p.HeadYaw = yaw, yaw
	s.pos = [3]float32{eye[0], eye[1], eye[2]}
	if !g.sprinting {
		p.InputData.Set(packet.InputFlagStartSprinting)
		g.sprinting = true
	}

	flat := math.Abs(float64(vel[1])) < 0.001 && !climbing
	drift := math.Hypot(float64(clientPos[0]-eye[0]), float64(clientPos[2]-eye[2]))
	dy := math.Abs(float64(clientPos[1] - eye[1]))
	if flat && drift < 1.0 && dy < 0.35 {
		if vel[0] != 0 || vel[2] != 0 {
			_ = s.Client.WritePacket(&packet.SetActorMotion{
				EntityRuntimeID: s.RuntimeID,
				Velocity:        mgl32.Vec3{vel[0], 0, vel[2]},
				Tick:            p.Tick,
			})
		}
		return
	}
	_ = s.Client.WritePacket(&packet.MovePlayer{
		EntityRuntimeID: s.RuntimeID,
		Position:        eye,
		Pitch:           clientPitch,
		Yaw:             clientYaw,
		HeadYaw:         clientYaw,
		Mode:            packet.MoveModeReset,
		OnGround:        !climbing,
	})
}

// navStep moves the player one tick along the route. Called with s.mu held.
func (s *Session) navStep(p *packet.PlayerAuthInput) {
	g := &s.grade
	n := &g.nav
	if !n.active {
		return
	}
	if !n.hasPos {
		n.pos = mgl32.Vec3{p.Position[0], p.Position[1] - eyeHeight, p.Position[2]}
		n.hasPos = true
	}
	n.steps++
	if n.steps > 20*90 {
		log.Printf("[nav] timeout")
		n.active, n.failed = false, true
		return
	}
	cur := [3]float64{float64(n.pos[0]), float64(n.pos[1]), float64(n.pos[2])}

	var tx, ty, tz float64
	switch {
	case n.idx < len(n.path):
		c := n.path[n.idx]
		// Blocks in the way are mined first (the miner picks g.force as target).
		for _, b := range n.breaks[n.idx] {
			if s.blockSolid(b) {
				g.force, g.hasForce = b, true
				g.forceWait++
				if g.forceWait > 100 {
					s.mine.blacklist[b] = true
					g.hasForce = false
					g.forceWait = 0
					log.Printf("[nav] could not mine obstruction %v - replanning", b)
					n.active, n.failed = false, true
					return
				}
				s.navApply(p, n.pos, n.lastYaw, false, mgl32.Vec3{})
				return
			}
		}
		g.hasForce = false
		g.forceWait = 0
		tx, tz, ty = float64(c[0])+0.5, float64(c[2])+0.5, float64(c[1])
		if g.hasDef && g.def.isLadder(c[0], c[1], c[2]) {
			tx, tz = g.def.ladderCenter(c[0], c[2])
		}
	case n.final:
		tx, tz, ty = n.finalX, n.finalZ, cur[1]
	default:
		n.active, n.done = false, true
		return
	}

	dx, dz, dy := tx-cur[0], tz-cur[2], ty-cur[1]
	hd := math.Hypot(dx, dz)
	onLadder := g.hasDef && g.def.isLadder(int32(math.Floor(cur[0])), int32(math.Floor(cur[1]+0.05)), int32(math.Floor(cur[2])))
	nx, ny, nz := cur[0], cur[1], cur[2]
	climbing := false

	// Rise first (jump up a ledge / climb), then walk; fall after walking off.
	moveH := true
	if dy > 0.3 && !onLadder {
		moveH = false
	}
	if moveH && hd > 0.001 {
		st := math.Min(walkSpeed, hd)
		nx += dx / hd * st
		nz += dz / hd * st
	}
	switch {
	case dy > 0.02:
		sp := riseSpeed
		if onLadder {
			sp = climbSpeed
			climbing = true
		}
		ny += math.Min(dy, sp)
	case dy < -0.02:
		if onLadder {
			ny -= math.Min(-dy, climbSpeed)
			climbing = true
		} else if hd < 0.3 {
			ny -= math.Min(-dy, fallSpeed)
		}
	}

	n.pos = mgl32.Vec3{float32(nx), float32(ny), float32(nz)}
	if math.Hypot(tx-nx, tz-nz) < 0.1 && math.Abs(ty-ny) < 0.06 {
		if n.idx < len(n.path) {
			n.idx++
		} else {
			n.active, n.done = false, true
		}
	}

	yaw := n.lastYaw
	if hd > 0.05 {
		yaw = float32(math.Atan2(-dx, dz) * 180 / math.Pi)
		n.lastYaw = yaw
	}
	vel := mgl32.Vec3{float32(nx - cur[0]), float32(ny - cur[1]), float32(nz - cur[2])}
	s.navApply(p, n.pos, yaw, climbing, vel)
}
