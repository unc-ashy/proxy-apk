package modules

import (
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// The grade miner's way into the mine, and /.mine 360.
//
// Way in: the miner no longer starts from the top of the ladder. It climbs
// all the way down the ladder, steps off onto the blocks of the layer it is
// going to mine (next to the ladder) and only then starts mining.
//
// /.mine 360 [A-Z]: mine every block within 5 blocks around you (all
// directions) - but only inside the area of the mine (its corners and ladder,
// the same coordinates /.mine grade uses; /.grade sets them). When nothing is
// in reach, walk to the nearest blocks inside the area, mine again, and
// repeat forever. Nothing outside the area is ever mined or dug through.
// Stop with /.mine off.
// ---------------------------------------------------------------------------

// onSlabLanding: standing on the layer that is about to be mined, not on the ladder.
func (s *Session) onSlabLanding() bool {
	g := &s.grade
	f := s.feetPos()
	x0, x1, z0, z1 := g.def.bounds()
	cx, cz := int32(math.Floor(f[0])), int32(math.Floor(f[2]))
	return cx >= x0 && cx <= x1 && cz >= z0 && cz <= z1 &&
		!g.def.onLadderXZ(cx, cz) &&
		math.Abs(f[1]-float64(g.slabY+1)) < 0.6
}

// gradeEnterPlan walks (and climbs down the ladder) to a spot on top of the
// layer to mine. It returns false when no route could be planned.
func (s *Session) gradeEnterPlan() bool {
	g := &s.grade
	air, ok := s.world.Air()
	if !ok {
		return false
	}
	s.learnWalkThrough()
	start := s.cellOfFeet()
	x0, x1, z0, z1 := g.def.bounds()
	standY := g.slabY + 1
	env := &planEnv{s: s, air: air, def: &g.def, allowBreak: false}
	env.lo = [3]int32{minI32(x0, start[0]) - 4, minI32(int32(g.def.BottomY+g.off), start[1]) - 4, minI32(z0, start[2]) - 4}
	env.hi = [3]int32{maxI32(x1, start[0]) + 4, maxI32(int32(g.def.TopY+g.off)+8, start[1]) + 6, maxI32(z1, start[2]) + 4}
	goal := func(c [3]int32) bool {
		if c[1] != standY || c[0] < x0 || c[0] > x1 || c[2] < z0 || c[2] > z1 || g.def.onLadderXZ(c[0], c[2]) {
			return false
		}
		ok, brk := env.standable(c[0], c[1], c[2])
		return ok && len(brk) == 0
	}
	h := func(c [3]int32) float64 { return 0.5 * math.Abs(float64(c[1]-standY)) }
	path, _, found := env.search(start, goal, h, 25000)
	if !found {
		log.Printf("[grade] no route down to the blocks (feet cell %v, layer %d)", start, g.slabY)
		return false
	}
	if len(path) == 0 {
		s.gradeEnableMiner()
		return true
	}
	log.Printf("[grade] walking down to the blocks: %d steps", len(path))
	s.navBegin(path, nil, false, 0, 0)
	g.entering = true
	return true
}

// ---- /.mine 360 ----

// inRoamArea: is this block inside the area 360 mode works in? (the corners
// give x/z, TopY..BottomY the layers; the ladder column is never mined)
func (s *Session) inRoamArea(x, y, z int32) bool {
	g := &s.grade
	if !g.roam || !g.hasDef {
		return true
	}
	x0, x1, z0, z1 := g.def.bounds()
	if x < x0 || x > x1 || z < z0 || z > z1 || g.def.onLadderXZ(x, z) {
		return false
	}
	return y >= int32(g.def.BottomY+g.off) && y <= int32(g.def.TopY+g.off)
}

// roamEnter walks into the mine area (down the ladder) when we are not in it.
func (s *Session) roamEnter() {
	g := &s.grade
	if s.gradeEnterPlan() {
		return
	}
	lx, lz := g.def.ladder()
	s.navBegin([][3]int32{{lx, int32(g.def.TopY), lz}}, nil, false, 0, 0)
	g.entering = true
}

func (s *Session) mineRoamStart(args []string) {
	g := &s.grade
	m := &s.mine
	if s.bm.active {
		s.Err("Stop /.baritonemine first (/.baritonemine stop).")
		return
	}
	letter := g.grade
	if len(args) > 0 {
		letter = strings.ToUpper(args[0])
		if len(letter) != 1 || letter[0] < 'A' || letter[0] > 'Z' {
			s.Err("Usage: /.mine 360 [A-Z]")
			return
		}
	}
	if letter == "" {
		s.Err("Select the mine first: /.mine grade <A-Z>  (360 only mines inside the area of that mine)")
		return
	}
	def, ok := lookupMine(letter)
	if !ok {
		s.Err(fmt.Sprintf("No mine coordinates are set for grade %s yet (corners + ladder: /.grade, or mines.json).", letter))
		return
	}
	slot := s.findPickaxe()
	if slot < 0 {
		s.Err("No pickaxe found in the hotbar. Hotbar as I see it: " + s.bmHotbarList())
		return
	}
	if m.on { // stop the free miner first
		if m.hasTarget {
			m.abort = true
		}
		m.on = false
		s.revokeFlyLB()
	}
	g.active, g.roam = true, true
	g.def, g.hasDef = def, true
	g.label = "Mine ≤360 " + letter
	g.phase = gpMining
	g.entering, g.hasForce = false, false
	g.fail = map[[3]int32]int{}
	g.idle, g.noPath, g.reachStuck, g.skipped = 0, 0, 0, 0
	g.roamWait = time.Time{}
	g.resetView()
	g.savedTele, g.savedReach = m.tele, m.reach
	m.tele = false // we walk, we do not fly
	m.reach = 5
	m.hasTarget, m.abort, m.mined = false, false, 0
	s.navCancel()
	if s.inv.held != slot {
		s.selectHotbar(slot)
	}
	// are the Y values of this mine block layers or standing heights?
	s.learnLadderRIDs()
	if topSolid, _, _ := s.slabCounts(def, int32(def.TopY)); topSolid >= 3 {
		g.off = 0
	} else {
		g.off = -1
	}
	g.slabY = int32(def.TopY + g.off)
	log.Printf("[grade] start 360 mode in the area of grade %s (offset %d, reach %.1f)", letter, g.off, m.reach)
	s.Notify(g.label, true)
	s.Good("Mine ON (360, grade " + letter + ")")
	if s.insideMine() {
		s.gradeEnableMiner()
	} else {
		s.roamEnter() // down the ladder first; the miner starts when we are in
	}
}

// roamCandidates lists blocks that can be mined (solid, with an open side so
// that nothing has to be dug to reach them), nearest first.
func (s *Session) roamCandidates(eye [3]float64, feet [3]float64, air uint32, radius int32) [][3]int32 {
	m := &s.mine
	bx, by, bz := int32(math.Floor(eye[0])), int32(math.Floor(eye[1])), int32(math.Floor(eye[2]))
	open := func(x, y, z int32) bool {
		id, has := s.world.Block(x, y, z)
		return has && isAirID(id, air)
	}
	var out [][3]int32
	xl, xh, zl, zh, yl, yh := bx-radius, bx+radius, bz-radius, bz+radius, by-10, by+10
	if g := &s.grade; g.hasDef { // only the mine's own area
		x0, x1, z0, z1 := g.def.bounds()
		xl, xh, zl, zh = maxI32(xl, x0), minI32(xh, x1), maxI32(zl, z0), minI32(zh, z1)
		yl, yh = maxI32(yl, int32(g.def.BottomY+g.off)), minI32(yh, int32(g.def.TopY+g.off))
	}
	for x := xl; x <= xh; x++ {
		for z := zl; z <= zh; z++ {
			for y := yl; y <= yh; y++ {
				id, has := s.world.Block(x, y, z)
				if !has || isAirID(id, air) || m.skipRID[id] || s.grade.passRID[id] {
					continue
				}
				b := [3]int32{x, y, z}
				if m.blacklist[b] || s.isIgnoredBlock(x, y, z, id) || underFeet(b, feet) {
					continue
				}
				if !(open(x+1, y, z) || open(x-1, y, z) || open(x, y+1, z) || open(x, y-1, z) || open(x, y, z+1) || open(x, y, z-1)) {
					continue
				}
				out = append(out, b)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return dist(eye, center(out[i])) < dist(eye, center(out[j])) })
	return out
}

// roamPlan runs when nothing is being mined and no walk is under way:
// walk to the nearest blocks, or wait for more of the world to load.
func (s *Session) roamPlan() {
	g := &s.grade
	m := &s.mine
	now := time.Now()
	if g.hasDef && !g.entering && !s.insideMine() { // e.g. the mine was reset and we are at the entrance again
		g.tpAt = time.Time{}
		s.roamEnter()
		return
	}
	if now.Before(g.roamWait) {
		return
	}
	air, ok := s.world.Air()
	if !ok {
		return
	}
	s.learnWalkThrough()
	eye := [3]float64{float64(s.pos[0]), float64(s.pos[1]), float64(s.pos[2])}
	feet := s.feetPos()
	cands := s.roamCandidates(eye, feet, air, 28)

	// Blocks that are within reach but that the miner can not hit from here
	// (something is in the way) are left for later: walk to blocks further
	// out first, the view from the next spot is different.
	var far, near [][3]int32
	for _, b := range cands {
		if dist(eye, center(b)) <= m.reach {
			near = append(near, b)
		} else {
			far = append(far, b)
		}
	}
	if len(far) == 0 {
		if len(near) > 0 { // only blocks that can't be hit from anywhere we stand: give them up
			g.reachStuck++
			if g.reachStuck >= 8 {
				g.reachStuck = 0
				for _, b := range near {
					m.blacklist[b] = true
				}
				g.skipped += len(near)
			}
			return
		}
		g.roamWait = now.Add(3 * time.Second) // nothing to mine nearby: look again soon
		if g.tick%3 == 0 {
			s.requestNearbySubChunks(s.pos)
		}
		return
	}
	g.reachStuck = 0
	cands = far
	// a block that was walked to a few times and still can't be mined is dropped
	keep := cands[:0]
	for _, b := range cands {
		if g.fail[b] >= 3 {
			m.blacklist[b] = true
			continue
		}
		keep = append(keep, b)
	}
	cands = keep
	if len(cands) == 0 {
		return
	}
	g.fail[cands[0]]++

	start := s.cellOfFeet()
	reach := m.reach - 0.7
	if len(cands) > 6 {
		cands = cands[:6]
	}
	// plan(t, dig): a way to a spot from which t is in reach; with dig it may
	// tunnel stairs through solid blocks (to get out of a pit it dug itself).
	plan := func(t [3]int32, dig bool) ([][3]int32, map[int][][3]int32, bool) {
		env := &planEnv{s: s, air: air, allowBreak: dig, dig: dig}
		if dig {
			env.breakOK = func(x, y, z int32) bool {
				id, has := s.world.Block(x, y, z)
				return has && !isAirID(id, air) && !m.skipRID[id] && !m.blacklist[[3]int32{x, y, z}] && !s.isIgnoredBlock(x, y, z, id)
			}
		}
		tc := center(t)
		env.lo = [3]int32{minI32(start[0], t[0]) - 8, minI32(start[1], t[1]) - 8, minI32(start[2], t[2]) - 8}
		env.hi = [3]int32{maxI32(start[0], t[0]) + 8, maxI32(start[1], t[1]) + 8, maxI32(start[2], t[2]) + 8}
		if g.hasDef { // walk and tunnel only inside the mine
			x0, x1, z0, z1 := g.def.bounds()
			env.def = &g.def
			env.lo = [3]int32{maxI32(env.lo[0], x0), maxI32(env.lo[1], int32(g.def.BottomY+g.off)), maxI32(env.lo[2], z0)}
			env.hi = [3]int32{minI32(env.hi[0], x1), minI32(env.hi[1], int32(g.def.TopY+g.off)+3), minI32(env.hi[2], z1)}
		}
		goal := func(c [3]int32) bool {
			if c[0] == t[0] && c[2] == t[2] {
				return false // never stand on the target
			}
			e := [3]float64{float64(c[0]) + 0.5, float64(c[1]) + eyeHeight, float64(c[2]) + 0.5}
			return dist(e, tc) <= reach
		}
		h := func(c [3]int32) float64 {
			e := [3]float64{float64(c[0]) + 0.5, float64(c[1]) + 0.5, float64(c[2]) + 0.5}
			if v := dist(e, tc) - reach; v > 0 {
				return v
			}
			return 0
		}
		return env.search(start, goal, h, 15000)
	}
	// 1) just walk
	for _, t := range cands {
		if path, br, found := plan(t, false); found && len(path) > 0 {
			g.resetView() // at the new spot: the block under us first, in a fresh view
			s.navBegin(path, br, false, 0, 0)
			return
		}
	}
	// 2) no way on foot (e.g. in a pit): tunnel
	for i, t := range cands {
		if i >= 3 {
			break
		}
		path, br, found := plan(t, true)
		if found && len(path) > 0 {
			g.resetView()
			s.navBegin(path, br, false, 0, 0)
			return
		}
		m.blacklist[t] = true // can't get to this one at all
	}
	g.roamWait = now.Add(2 * time.Second)
}
