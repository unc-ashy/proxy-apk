package modules

import (
	"log"
	"math"
	"time"
)

// ---------------------------------------------------------------------------
// Making the grade miner hard to throw off:
//
//   - the mine gets reset (the server fills it up again and teleports you
//     back to the entrance): the miner starts again from the first layer
//   - the pickaxe is checked every second (and held again if something
//     switched it away)
//   - the surroundings are checked: the world data of the mine and of the
//     blocks around you must be there before and while it mines. A world
//     that never loads is reported instead of stalling silently.
//   - the "can't mine this block" list is emptied from time to time, so a
//     block that failed once while the world was out of sync gets a new try
// ---------------------------------------------------------------------------

// gradeCheckReset (once a second): has the mine been reset? true = it was restarted.
func (s *Session) gradeCheckReset(now time.Time) bool {
	g := &s.grade
	if g.roam || !g.hasDef || g.phase != gpMining || g.ms.stage != 0 || now.Sub(g.lastReset) < 6*time.Second {
		return false
	}
	// 1) the top layer is full of blocks again although we mined our way down
	//    (compared with the fewest blocks it had since we left it, so blocks
	//    that were skipped on purpose never look like a reset)
	if g.layersDone > 0 {
		top := int32(g.def.TopY + g.off)
		solid, _, _ := s.slabCounts(g.def, top)
		if !g.topBaseSet || solid < g.topBase {
			g.topBase, g.topBaseSet = solid, true
		}
		if cells := g.def.cellsPerLayer(); cells > 0 && solid*100 >= cells*40 && solid-g.topBase >= cells*30/100 {
			g.topBaseSet = false
			s.gradeRestartFromTop("the top layer is full again")
			return true
		}
	} else {
		g.topBaseSet = false
	}
	// 2) we are outside the mine while mining (a reset teleports you out, to
	//    the entrance next to the mine): after 2 seconds start again. This does
	//    not depend on which packet moved us, or on how far.
	if g.entering || g.nav.active || s.insideMine() {
		g.outSince = time.Time{}
		return false
	}
	if g.outSince.IsZero() {
		g.outSince = now
		return false
	}
	if now.Sub(g.outSince) > 2*time.Second {
		g.outSince = time.Time{}
		g.tpAt = time.Time{}
		s.gradeRestartFromTop("you are outside the mine (it was reset)")
		return true
	}
	return false
}

// noteBroken remembers what a block we mined was.
func (g *gradeState) noteBroken(pos [3]int32, rid uint32) {
	if g.broken == nil || len(g.broken) > 40000 {
		g.broken = map[[3]int32]uint32{}
	}
	g.broken[pos] = rid
}

// restoreBroken puts the blocks we mined back into our picture of the world:
// after a reset the mine is full again. If the server's own block updates
// arrive (they overwrite this) or are missing (this is what we have), the
// miner starts from a full mine either way.
func (s *Session) restoreBroken() {
	g := &s.grade
	n := 0
	for pos, rid := range g.broken {
		s.world.setBlock(pos[0], pos[1], pos[2], rid)
		n++
	}
	if n > 0 {
		log.Printf("[grade] mine reset: %d mined blocks put back into the world picture", n)
	}
	g.broken = map[[3]int32]uint32{}
}

// onLadderCell: are we standing in the ladder column (or on it)?
func (s *Session) onLadderCell() bool {
	g := &s.grade
	if !g.hasDef || g.roam {
		return false
	}
	f := s.feetPos()
	cx, cy, cz := int32(math.Floor(f[0])), int32(math.Floor(f[1]+0.001)), int32(math.Floor(f[2]))
	return g.def.onLadderXZ(cx, cz) && cy >= int32(g.def.BottomY) && cy <= int32(g.def.TopY)
}

// gradeStepOffLadder: never mine from the ladder. When the miner finds itself
// on the ladder it stops, climbs on to the layer it is going to mine and steps
// off next to the blocks. true = handled (walking, or waiting for the walk).
func (s *Session) gradeStepOffLadder() bool {
	g := &s.grade
	if !s.onLadderCell() {
		return false
	}
	if g.entering || g.nav.active {
		return true
	}
	s.gradeDisableMiner()
	if s.gradeEnterPlan() {
		return true
	}
	s.gradeEnableMiner() // no way off found: carry on from here rather than stand still
	return false
}

// gradeRestartFromTop begins again at the first layer: pickaxe check, world
// check, then down the ladder to the top layer.
func (s *Session) gradeRestartFromTop(why string) {
	g := &s.grade
	m := &s.mine
	log.Printf("[grade] mine reset (%s): starting again from the first layer", why)
	s.restoreBroken()
	s.gradeDisableMiner()
	s.navCancel()
	m.hasTarget = false
	m.blacklist = map[[3]int32]bool{}
	m.timeouts = map[uint32]int{}
	g.resetView()
	g.entering, g.hasForce, g.allowFloor = false, false, false
	g.layersDone, g.idle, g.noPath, g.reachStuck, g.skipped = 0, 0, 0, 0, 0
	g.fail = map[[3]int32]int{}
	g.lastReset, g.blClear = time.Now(), time.Now()
	g.phase, g.prepStep, g.phaseStart = gpPrep, 0, time.Now()
	g.prepWait = time.Now().Add(1500 * time.Millisecond) // let the new blocks arrive
	s.requestNearbySubChunks(s.pos)
	s.Reply("Mine reset - starting again from the first layer")
}

// gradeEquipment (once a second): the pickaxe must be in the hotbar and in the hand.
func (s *Session) gradeEquipment() {
	g := &s.grade
	if g.ms.stage != 0 || g.phase != gpMining {
		return
	}
	slot := s.findPickaxe()
	if slot < 0 {
		g.noPick++
		if g.noPick == 8 {
			log.Printf("[grade] no pickaxe in the hotbar for 8 seconds: %s", s.bmHotbarList())
			s.gradeStop(true, "The pickaxe is gone from the hotbar. Hotbar as I see it: "+s.bmHotbarList())
		}
		return
	}
	g.noPick = 0
	g.pickSlot = slot
	if s.inv.held != slot {
		s.selectHotbar(slot) // something switched it away: take the pickaxe again
	}
}

// gradeSweep: every 45 seconds the "can't mine this block" lists start fresh.
func (s *Session) gradeSweep(now time.Time) {
	g := &s.grade
	if g.blClear.IsZero() {
		g.blClear = now
	}
	if now.Sub(g.blClear) < 45*time.Second {
		return
	}
	g.blClear = now
	if len(s.mine.blacklist) > 0 || len(g.fail) > 0 {
		log.Printf("[grade] giving the %d skipped blocks another try", len(s.mine.blacklist))
	}
	s.mine.blacklist = map[[3]int32]bool{}
	g.fail = map[[3]int32]int{}
	// (the per-type failure counters are NOT cleared here: a type that keeps
	// failing - bedrock - must be able to reach the limit and be given up)
}

// surroundings checks that the world data needed to mine is there.
func (s *Session) surroundings() (ok bool, why string) {
	g := &s.grade
	air, known := s.world.Air()
	if !known {
		return false, "no chunk data has arrived yet (the air block id is not known)"
	}
	f := s.feetPos()
	cx, cy, cz := int32(math.Floor(f[0])), int32(math.Floor(f[1]+0.001)), int32(math.Floor(f[2]))
	if _, has := s.world.Block(cx, cy, cz); !has {
		return false, "the blocks around you are not loaded yet"
	}
	if _, has := s.world.Block(cx, cy-1, cz); !has {
		return false, "the blocks under you are not loaded yet"
	}
	if id, has := s.world.Block(cx, cy, cz); has && !isAirID(id, air) && !(g.hasDef && g.def.isLadder(cx, cy, cz)) && !g.passRID[id] {
		// standing inside a solid block (not a ladder, not a plant)
		if id2, has2 := s.world.Block(cx, cy+1, cz); has2 && !isAirID(id2, air) && !g.passRID[id2] {
			return false, "you seem to be inside a block"
		}
	}
	if g.hasDef && !g.roam {
		x0, x1, z0, z1 := g.def.bounds()
		if cells := g.def.cellsPerLayer(); cells > 0 {
			_, _, unknown := s.slabCounts(g.def, g.slabY)
			if unknown*100 > cells*25 && x1 >= x0 && z1 >= z0 {
				return false, "the layer to mine is not loaded yet"
			}
		}
	}
	return true, ""
}

// gradeWorldWatch (once a second while mining): if the world data is missing,
// ask for it, and say so if it never arrives. false = skip the rest this second.
func (s *Session) gradeWorldWatch() bool {
	g := &s.grade
	if g.phase != gpMining || g.entering {
		g.badSince = time.Time{}
		return true
	}
	ok, why := s.surroundings()
	if ok {
		g.badSince = time.Time{}
		return true
	}
	now := time.Now()
	if g.badSince.IsZero() {
		g.badSince = now
	}
	waited := now.Sub(g.badSince)
	if waited > 3*time.Second {
		s.requestNearbySubChunks(s.pos)
	}
	if waited > 25*time.Second {
		s.gradeFail("The world around you did not load (" + why + "). Try /.mine on again.")
		return false
	}
	return waited < 3*time.Second // a short hiccup does not stop mining; a longer one waits for the data
}
