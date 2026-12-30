package modules

import (
	"math"
	"strconv"
)

// ---------------------------------------------------------------------------
// /.mine fov <30-120>  (default 60)
//
// The miner only aims at and breaks blocks inside a cone - the "FOV" - around
// a heading. When no block inside the cone can be hit, the heading turns to
// the nearest block that can, and the miner works through the blocks in that
// new view. The block under your feet is mined first, then the ones near it.
// Used by /.mine on and /.mine 360.
// ---------------------------------------------------------------------------

const defaultFOV = 60

// fovOn: is the FOV filter used right now?
func (s *Session) fovOn() bool {
	g := &s.grade
	return g.active && g.fov > 0 && !s.bm.active
}

// inFov: is this point inside the cone around the heading, seen from the eye?
func (s *Session) inFov(eye, c [3]float64) bool {
	g := &s.grade
	if !g.fovSet {
		return false
	}
	d := [3]float64{c[0] - eye[0], c[1] - eye[1], c[2] - eye[2]}
	l := math.Sqrt(d[0]*d[0] + d[1]*d[1] + d[2]*d[2])
	if l < 1e-6 {
		return true
	}
	cos := (d[0]*g.fovDir[0] + d[1]*g.fovDir[1] + d[2]*g.fovDir[2]) / l
	return cos >= math.Cos(float64(g.fov)/2*math.Pi/180)
}

// fovAim turns the heading towards a point.
func (s *Session) fovAim(eye, c [3]float64) {
	g := &s.grade
	d := [3]float64{c[0] - eye[0], c[1] - eye[1], c[2] - eye[2]}
	l := math.Sqrt(d[0]*d[0] + d[1]*d[1] + d[2]*d[2])
	if l < 1e-6 {
		return
	}
	g.fovDir = [3]float64{d[0] / l, d[1] / l, d[2] / l}
	g.fovSet = true
}

// fovSelect narrows a nearest-first candidate list to the ones in view. When
// nothing in the current view can be hit, the heading first turns to the
// nearest block that can. It returns the indexes to keep.
func (s *Session) fovSelect(eye [3]float64, air uint32, n int, posAt func(i int) [3]int32) []int {
	canHit := func(i int) bool {
		p := posAt(i)
		if _, vis := s.visibleFace(eye, p, air); vis {
			return true
		}
		return dist(eye, center(p)) < 1.8
	}
	filter := func() (keep []int, hit bool) {
		for i := 0; i < n; i++ {
			if s.inFov(eye, center(posAt(i))) {
				keep = append(keep, i)
				if !hit && canHit(i) {
					hit = true
				}
			}
		}
		return
	}
	keep, hit := filter()
	if hit {
		return keep
	}
	for i := 0; i < n; i++ { // nothing hittable in this view: turn to the nearest block that can be hit
		if canHit(i) {
			s.fovAim(eye, center(posAt(i)))
			keep, _ = filter()
			return keep
		}
	}
	return keep
}

// digUnder: first mine the block under your feet (you drop into the layer),
// then the blocks near you. floor is the block you stand on. ok=false once
// that is done (or not possible).
func (s *Session) digUnder(eye [3]float64, air uint32, floor [3]int32) (pos [3]int32, rid uint32, face int32, ok bool) {
	g := &s.grade
	if g.dugIn {
		return
	}
	feetY := eye[1] - eyeHeight + 0.001
	if g.digFeet != 0 && feetY <= g.digFeet-0.5 { // we dropped into the hole
		g.dugIn = true
		return
	}
	id, has := s.world.Block(floor[0], floor[1], floor[2])
	if !has || isAirID(id, air) || s.isIgnoredBlock(floor[0], floor[1], floor[2], id) || s.mine.blacklist[floor] {
		g.dugIn = true // nothing (minable) under us
		return
	}
	if g.digFeet == 0 {
		g.digFeet = feetY
	}
	c := center(floor)
	return floor, id, faceFor(eye[0]-c[0], eye[1]-c[1], eye[2]-c[2]), true
}

// resetView starts the view and the "under your feet first" step again.
func (g *gradeState) resetView() {
	g.fovSet = false
	g.dugIn = false
	g.digFeet = 0
}

func (s *Session) gradeCmdFov(args []string) {
	g := &s.grade
	if len(args) == 0 {
		s.Reply("Mine FOV: " + strconv.Itoa(g.fov) + " degrees (/.mine fov <30-120>)")
		return
	}
	n, ok := parseRange(args[0], 30, 120)
	if !ok {
		s.Err("FOV must be 30 to 120 (default 60)")
		return
	}
	g.fov = n
	g.fovSet = false // the next block picks the view again
	s.Good("Mine FOV: " + strconv.Itoa(n))
}
