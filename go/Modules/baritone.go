package modules

import (
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// /.baritonemine block <name>
//
//	scans the loaded chunks for the block (diamond_ore, gold_ore ...), walks /
//	tunnels to the nearest vein, mines the WHOLE vein, picks up the items the
//	vein dropped, then moves on to the next vein.
//
// It re-uses the grade miner's pieces: the A* walker (nav.go) for movement and
// the free miner (mine.go) for the actual block breaking.
// ---------------------------------------------------------------------------

const (
	bmHeuristic     = 3.0 // weighted A*: tunnelling is expensive, so lean towards the goal
	bmMaxNodes      = 40000
	bmHop           = 16.0 // far veins are approached in hops of this many blocks
	bmFarDist       = 20.0 // further away than this -> plan in hops
	bmScanEvery     = 3 * time.Second
	bmScanGiveUp    = 10 // empty scans in a row (about 30 s) before giving up
	bmDropRadius    = 6.0
	bmDropTimeout   = 10 * time.Second
	bmStuckLimit    = 90 * time.Second
	bmLookRange     = 6.0
	bmDefaultHunger = 14               // eat when the hunger bar is at or below this (max 20)
	bmScanReuse     = 20 * time.Second // reuse the last scan's ore list this long
	bmDefaultClear  = 10               // stay this many blocks away from lava / gravel
)

type bmPhase int

const (
	bmIdle    bmPhase = iota
	bmScan            // looking for the next vein
	bmWork            // walking / tunnelling to the vein and mining it
	bmCollect         // picking up the drops
	bmEat             // eating (the previous phase resumes afterwards)
)

func (p bmPhase) String() string {
	switch p {
	case bmScan:
		return "scanning"
	case bmWork:
		return "mining a vein"
	case bmCollect:
		return "collecting drops"
	case bmEat:
		return "eating"
	}
	return "idle"
}

// bmDrop is a dropped item entity.
type bmDrop struct {
	pos      mgl32.Vec3
	name     string
	uniq     int64
	fromVein bool // spawned where an ore block of the vein was
}

// bmHazards answers "is there lava / gravel within r blocks of here?" quickly.
// Hazard blocks are thinned to one per 2x2x2 cell and kept in 8-block buckets.
type bmHazards struct {
	buckets map[[3]int32][][3]int32
	cache   map[[3]int32]bool
	n       int
}

func newBMHazards(list [][3]int32) *bmHazards {
	if len(list) == 0 {
		return nil
	}
	h := &bmHazards{buckets: map[[3]int32][][3]int32{}, cache: map[[3]int32]bool{}}
	seen := map[[3]int32]bool{}
	for _, p := range list {
		c := [3]int32{p[0] >> 1, p[1] >> 1, p[2] >> 1}
		if seen[c] {
			continue
		}
		seen[c] = true
		k := [3]int32{p[0] >> 3, p[1] >> 3, p[2] >> 3}
		h.buckets[k] = append(h.buckets[k], p)
		h.n++
	}
	return h
}

// near reports whether a hazard block is within r blocks of (x,y,z).
func (h *bmHazards) near(x, y, z, r int32) bool {
	if h == nil || r <= 0 {
		return false
	}
	key := [3]int32{x >> 1, y >> 1, z >> 1}
	if v, ok := h.cache[key]; ok {
		return v
	}
	rr := int64(r) * int64(r)
	res := false
loop:
	for bx := (x - r) >> 3; bx <= (x+r)>>3; bx++ {
		for by := (y - r) >> 3; by <= (y+r)>>3; by++ {
			for bz := (z - r) >> 3; bz <= (z+r)>>3; bz++ {
				for _, hp := range h.buckets[[3]int32{bx, by, bz}] {
					dx, dy, dz := int64(hp[0]-x), int64(hp[1]-y), int64(hp[2]-z)
					if dx*dx+dy*dy+dz*dz <= rr {
						res = true
						break loop
					}
				}
			}
		}
	}
	h.cache[key] = res
	return res
}

type bmState struct {
	active    bool
	phase     bmPhase
	tick      int
	gen       int // bumped on every start so stale scans are dropped
	label     string
	rids      map[uint32]bool
	savedTele bool
	startedAt time.Time

	// name -> runtime IDs, learned from the server's creative inventory (or
	// from what the player looked at).
	blockRIDs map[string][]uint32
	// block types the walker must never step on / break next to (liquids...).
	avoid map[uint32]bool

	lastYaw, lastPitch float32 // the real camera, for "look at the block"

	// scanning
	scanning  bool
	scanReady bool
	scanOres  [][3]int32
	nextScan  time.Time
	scanTries int

	// the current vein
	vein       map[[3]int32]bool
	veinOrig   [][3]int32
	veinMined  int
	bad        map[[3]int32]bool // blocks that can't be reached / mined
	planTry    map[[3]int32]int
	idle       int
	reachStuck int
	progressAt time.Time

	// drops
	drops      map[uint64]*bmDrop
	skipDrop   map[uint64]bool
	collectAt  time.Time
	curDrop    uint64
	hasCurDrop bool
	dropSince  time.Time
	dropTries  int
	pickedVein int

	// ore list of the last scan, reused for a while instead of rescanning
	lastOres []([3]int32)
	// lava / gravel (and everything on the avoid list) with a safety radius
	clearance int
	hz        *bmHazards
	// phase to return to after picking up drops that showed up mid-vein
	afterCollect bmPhase
	lastScan     time.Time

	// hunger / eating
	hunger      float32
	hungerKnown bool
	hungerAt    float32 // eat at or below this
	prevPhase   bmPhase
	eatStage    int
	eatAt       time.Time
	eatSlot     int
	eatTries    int
	eatBefore   float32
	eatCount    uint16
	eatName     string
	toolSlot    int
	lastEat     time.Time
	eaten       int

	// totals for this run
	veins  int
	ores   int
	picked int
}

func newBMState() bmState {
	return bmState{
		rids:      map[uint32]bool{},
		blockRIDs: map[string][]uint32{},
		avoid:     map[uint32]bool{},
		vein:      map[[3]int32]bool{},
		bad:       map[[3]int32]bool{},
		planTry:   map[[3]int32]int{},
		drops:     map[uint64]*bmDrop{},
		skipDrop:  map[uint64]bool{},
		hungerAt:  bmDefaultHunger,
		clearance: bmDefaultClear,
	}
}

func init() {
	Register(Command{
		Name:        ".baritonemine",
		Description: "Auto-mine ore veins (diamond_ore, gold_ore ...)",
		Usage: [][]Param{
			{},
			{Lit("block"), Lit("diamond_ore")},
			{Lit("block"), Lit("gold_ore")},
			{Lit("block"), StrArg("blockName")},
			{Lit("stop")},
			{Lit("status")},
			{Lit("avoid")},
			{Lit("avoid"), Lit("reset")},
			{Lit("hunger"), IntArg("level")},
			{Lit("clearance"), IntArg("blocks")},
			{Lit("help")},
		},
		Run: runBaritone,
	})
	RegisterClientHook(bmClientHook)
	RegisterServerHook(bmServerHook)
}

func bmUsage(s *Session) []string {
	b := &s.bm
	state := "OFF"
	if b.active {
		state = "ON: " + b.label
	}
	return []string{
		"§l/.baritonemine commands:§r" + Aqua,
		"/.baritonemine block <name>  - mine every vein of that block (now " + state + ")",
		"   e.g. /.baritonemine block diamond_ore   or   block gold_ore   or   block diamond_ore,gold_ore",
		"/.baritonemine stop  - stop mining",
		"/.baritonemine status  - what it is doing",
		"/.baritonemine avoid  - look at lava / water and run this so it never walks on or digs next to it",
		"/.baritonemine avoid reset  - forget the avoided blocks",
		"/.baritonemine hunger <1-19>  - eat when the hunger bar is at or below this (default 14)",
		"/.baritonemine clearance <0-20>  - stay this many blocks away from lava / gravel / avoided blocks (default 10, 0 = off)",
	}
}

// ---------------------------------------------------------------------------
// commands
// ---------------------------------------------------------------------------

func runBaritone(c *Context) {
	sub := ""
	if len(c.Args) > 0 {
		sub = strings.ToLower(c.Args[0])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch sub {
	case "block", "blocks", "mine", "start":
		c.bmCmdBlock(c.Args[1:])
	case "stop", "off":
		if c.bm.active {
			c.bmStop("Baritone stopped. " + c.bmSummary())
		} else {
			c.Reply("Baritone mining is not running.")
		}
	case "status":
		c.bmStatus()
	case "avoid":
		c.bmCmdAvoid(c.Args[1:])
	case "hunger":
		c.bmCmdHunger(c.Args[1:])
	case "clearance", "clear":
		c.bmCmdClearance(c.Args[1:])
	default:
		c.ReplyLines(bmUsage(c.Session))
	}
}

// bmParseNames turns the command arguments into block names. Names can be
// separated by commas or slashes ("diamond_ore,gold_ore"); one name may also be
// written with spaces ("diamond ore").
func bmParseNames(args []string) []string {
	raw := strings.TrimSpace(strings.Join(args, " "))
	if raw == "" {
		return nil
	}
	var parts []string
	if strings.ContainsAny(raw, ",/|") {
		parts = strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '/' || r == '|' })
	} else {
		parts = []string{raw}
	}
	var out []string
	for _, p := range parts {
		if n := bmNorm(p); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func bmNorm(n string) string {
	n = strings.ToLower(strings.TrimSpace(n))
	n = strings.TrimPrefix(n, "minecraft:")
	n = strings.NewReplacer(" ", "_", "-", "_").Replace(n)
	return n
}

func (s *Session) bmCmdBlock(args []string) {
	b := &s.bm
	names := bmParseNames(args)
	if len(names) == 0 {
		s.ReplyLines(bmUsage(s))
		return
	}
	if s.grade.active {
		s.Err("Stop the grade miner first (/.mine).")
		return
	}
	if s.findPickaxe() < 0 {
		// The name check found no pickaxe (custom item names?). Use whatever is
		// in the hand instead of refusing, and show what the proxy sees.
	}

	rids := map[uint32]bool{}
	var labels []string
	for _, n := range names {
		ids := s.bmResolve(n)
		if len(ids) == 0 {
			rid, err := s.bmLearnLook(n)
			if err != "" {
				s.Err(err)
				return
			}
			b.blockRIDs[n] = append(b.blockRIDs[n], rid)
			ids = []uint32{rid}
			s.Reply(fmt.Sprintf("Learned §f%s§b = block id §f%d§b from what you are looking at.", n, rid))
		}
		for _, id := range ids {
			rids[id] = true
		}
		labels = append(labels, n)
	}
	s.bmStart(strings.Join(labels, ", "), rids)
}

// bmResolve finds the runtime IDs of a block name. "diamond_ore" also covers
// "deepslate_diamond_ore"; "diamond" is accepted for "diamond_ore".
func (s *Session) bmResolve(name string) []uint32 {
	b := &s.bm
	base := bmNorm(name)
	if len(b.blockRIDs[base]) == 0 && len(b.blockRIDs[base+"_ore"]) > 0 {
		base += "_ore"
	}
	names := []string{base}
	if strings.HasSuffix(base, "_ore") && !strings.HasPrefix(base, "deepslate_") {
		names = append(names, "deepslate_"+base)
	}
	if strings.Contains(base, "redstone_ore") {
		for _, n := range names[:len(names):len(names)] {
			names = append(names, "lit_"+n)
		}
	}
	var out []uint32
	seen := map[uint32]bool{}
	for _, n := range names {
		for _, id := range b.blockRIDs[n] {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// bmRaycast returns the first block (not air) in the direction the player is
// looking, up to bmLookRange blocks away.
func (s *Session) bmRaycast() (rid uint32, pos [3]int32, ok bool) {
	air, known := s.world.Air()
	if !known {
		return
	}
	b := &s.bm
	yaw := float64(b.lastYaw) * math.Pi / 180
	pitch := float64(b.lastPitch) * math.Pi / 180
	dx := -math.Sin(yaw) * math.Cos(pitch)
	dy := -math.Sin(pitch)
	dz := math.Cos(yaw) * math.Cos(pitch)
	ex, ey, ez := float64(s.pos[0]), float64(s.pos[1]), float64(s.pos[2])
	for t := 0.5; t <= bmLookRange; t += 0.1 {
		x := int32(math.Floor(ex + dx*t))
		y := int32(math.Floor(ey + dy*t))
		z := int32(math.Floor(ez + dz*t))
		id, has := s.world.Block(x, y, z)
		if !has || isAirID(id, air) {
			continue
		}
		return id, [3]int32{x, y, z}, true
	}
	return
}

// bmLearnLook is the fallback when the server's block list has no entry for the
// name: use the block the player is looking at. Returns a message on failure.
func (s *Session) bmLearnLook(name string) (uint32, string) {
	rid, _, ok := s.bmRaycast()
	if !ok {
		return 0, fmt.Sprintf("I don't know the block id of '%s' on this server. Look straight at one (within %d blocks) and run the command again.", name, int(bmLookRange))
	}
	air, _ := s.world.Air()
	if share := s.world.ridShare(rid, air); share > 0.02 {
		return 0, fmt.Sprintf("I don't know '%s' on this server, and the block you are looking at (id %d) is far too common (%.0f%% of the world) to be it. Look at a real %s and try again.", name, rid, share*100, name)
	}
	if s.bm.avoid[rid] {
		return 0, fmt.Sprintf("The block you are looking at (id %d) is on the avoid list.", rid)
	}
	return rid, ""
}

func (s *Session) bmCmdAvoid(args []string) {
	b := &s.bm
	if len(args) > 0 && strings.ToLower(args[0]) == "reset" {
		b.avoid = map[uint32]bool{}
		s.bmInvalidate()
		s.Reply("Avoid list cleared.")
		return
	}
	rid, pos, ok := s.bmRaycast()
	if !ok {
		s.Err(fmt.Sprintf("Look straight at the block (lava, water ...) within %d blocks first.", int(bmLookRange)))
		return
	}
	if b.rids[rid] {
		s.Err("That is the block you are mining.")
		return
	}
	b.avoid[rid] = true
	s.bmInvalidate()
	s.Reply(fmt.Sprintf("Staying away from block id §f%d§b (seen at %d %d %d). Do the same for every kind of lava / water you see (flowing ones have their own id). %d avoided.",
		rid, pos[0], pos[1], pos[2], len(b.avoid)))
}

func (s *Session) bmSummary() string {
	b := &s.bm
	return fmt.Sprintf("(%d vein(s), %d ore block(s) mined, %d item(s) picked up)", b.veins, b.ores, b.picked)
}

func (s *Session) bmStatus() {
	b := &s.bm
	if !b.active {
		s.Reply(fmt.Sprintf("Baritone is OFF. Known block names: %d. Avoided block ids: %d.", len(b.blockRIDs), len(b.avoid)))
		return
	}
	s.Reply(fmt.Sprintf("Baritone is ON: %s (%d block id(s)), %s.", b.label, len(b.rids), b.phase))
	s.Reply(fmt.Sprintf("Current vein: %d block(s) left. Totals: %d vein(s), %d ore block(s), %d item(s). Avoided ids: %d. Drops tracked: %d.",
		len(b.vein), b.veins, b.ores, b.picked, len(b.avoid), len(b.drops)))
	hzN := 0
	if b.hz != nil {
		hzN = b.hz.n
	}
	s.Reply(fmt.Sprintf("Clearance: %d blocks from lava / gravel / avoided blocks (%d hazard spot(s) known).", b.clearance, hzN))
	s.Reply(fmt.Sprintf("Hunger: %.0f/20 (eats at <= %.0f), meals eaten: %d, food in hotbar: %d.", b.hunger, b.hungerAt, b.eaten, s.bmFoodCount()))
}

// ---------------------------------------------------------------------------
// start / stop
// ---------------------------------------------------------------------------

func (s *Session) bmStart(label string, rids map[uint32]bool) {
	b := &s.bm
	g := &s.grade
	m := &s.mine

	if b.active { // restart with a new target
		if m.hasTarget {
			s.sendPlayerAction(protocol.PlayerActionAbortBreak, m.target, m.face)
		}
	} else {
		if m.on { // stop the free miner first
			if m.hasTarget {
				m.abort = true
			}
			m.on = false
			s.revokeFlyLB()
		}
		b.savedTele = m.tele
	}
	m.tele = false // we walk and tunnel, we do not fly

	b.active = true
	b.gen++
	b.phase = bmScan
	b.label = label
	b.rids = rids
	b.startedAt = time.Now()
	b.scanning, b.scanReady, b.scanOres = false, false, nil
	b.nextScan = time.Time{}
	b.scanTries = 0
	b.vein = map[[3]int32]bool{}
	b.veinOrig = nil
	b.bad = map[[3]int32]bool{}
	b.planTry = map[[3]int32]int{}
	b.skipDrop = map[uint64]bool{}
	b.hasCurDrop = false
	b.idle, b.reachStuck = 0, 0
	b.veins, b.ores, b.picked = 0, 0, 0
	b.tick = 0

	g.hasDef = false // no grade mine here
	s.navCancel()
	g.hasForce = false
	s.bmEnableMiner()

	b.eaten, b.eatTries, b.lastEat = 0, 0, time.Time{}
	b.hz, b.lastOres, b.lastScan = nil, nil, time.Time{}
	b.afterCollect = bmScan
	s.selectHotbar(s.findPickaxe())
	log.Printf("[baritone] start %q ids=%v", label, b.ridList())
	s.Good(fmt.Sprintf("Baritone ON: mining %s", label))
	s.Notify("Baritone Mine", true)
}

func (s *Session) bmEnableMiner() {
	m := &s.mine
	m.on = true
	m.abort = false
	m.hasTarget = false
	m.hasLast = false
	m.tpWait = false
	m.warned = false
	m.blacklist = map[[3]int32]bool{}
	m.skipRID = map[uint32]bool{16706: true} // bedrock
	m.noStand = map[[3]int32]int{}
	m.timeouts = map[uint32]int{}
	m.lastReq = m.tick
	s.requestNearbySubChunks(s.pos)
}

// bmStop stops everything. s.mu must be held.
func (s *Session) bmStop(msg string) {
	b := &s.bm
	m := &s.mine
	if !b.active {
		return
	}
	b.active = false
	b.phase = bmIdle
	b.gen++
	b.hz = nil
	s.navCancel()
	s.grade.hasForce = false
	if m.on {
		m.on = false
		if m.hasTarget {
			m.abort = true
		}
	}
	m.tele = b.savedTele
	log.Printf("[baritone] stop: %s", msg)
	if msg != "" {
		s.Err(msg)
	}
	s.Notify("Baritone Mine", false)
}

func (b *bmState) ridList() []uint32 {
	out := make([]uint32, 0, len(b.rids))
	for r := range b.rids {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ---------------------------------------------------------------------------
// packet hooks
// ---------------------------------------------------------------------------

func bmServerHook(s *Session, pk packet.Packet) packet.Packet {
	switch p := pk.(type) {
	case *packet.CreativeContent:
		// The creative inventory lists every placeable block together with its
		// runtime ID: that is how "diamond_ore" is turned into the numbers the
		// chunk data uses on THIS server.
		s.mu.Lock()
		b := &s.bm
		added := 0
		for _, it := range p.Items {
			st := it.Item
			if st.BlockRuntimeID == 0 || st.ItemType.NetworkID == 0 {
				continue
			}
			name := bmNorm(s.itemNames[st.ItemType.NetworkID])
			if name == "" {
				continue
			}
			rid := uint32(st.BlockRuntimeID)
			dup := false
			for _, e := range b.blockRIDs[name] {
				if e == rid {
					dup = true
					break
				}
			}
			if !dup {
				b.blockRIDs[name] = append(b.blockRIDs[name], rid)
				added++
			}
		}
		log.Printf("[baritone] creative inventory: %d block ids for %d names", added, len(b.blockRIDs))
		s.mu.Unlock()

	case *packet.AddItemActor:
		s.mu.Lock()
		s.bmAddDrop(p.EntityRuntimeID, p.EntityUniqueID, p.Position, s.itemNames[p.Item.Stack.ItemType.NetworkID])
		s.mu.Unlock()

	case *packet.AddActor:
		// some servers spawn item drops as plain actors
		if p.EntityType == "minecraft:item" {
			s.mu.Lock()
			s.bmAddDrop(p.EntityRuntimeID, p.EntityUniqueID, p.Position, "")
			s.mu.Unlock()
		}

	case *packet.TakeItemActor:
		s.mu.Lock()
		if _, ok := s.bm.drops[p.ItemEntityRuntimeID]; ok {
			delete(s.bm.drops, p.ItemEntityRuntimeID)
			if p.TakerEntityRuntimeID == s.RuntimeID {
				s.bm.picked++
				s.bm.pickedVein++
			}
		}
		s.mu.Unlock()

	case *packet.RemoveActor:
		s.mu.Lock()
		for id, d := range s.bm.drops {
			if d.uniq == p.EntityUniqueID || id == uint64(p.EntityUniqueID) {
				delete(s.bm.drops, id)
			}
		}
		s.mu.Unlock()

	case *packet.MoveActorAbsolute:
		s.mu.Lock()
		if d, ok := s.bm.drops[p.EntityRuntimeID]; ok {
			d.pos = p.Position
		}
		s.mu.Unlock()

	case *packet.MoveActorDelta:
		s.mu.Lock()
		if d, ok := s.bm.drops[p.EntityRuntimeID]; ok {
			if x, ok := p.PositionX.Value(); ok {
				d.pos[0] = x
			}
			if y, ok := p.PositionY.Value(); ok {
				d.pos[1] = y
			}
			if z, ok := p.PositionZ.Value(); ok {
				d.pos[2] = z
			}
		}
		s.mu.Unlock()

	case *packet.UpdateAttributes:
		if p.EntityRuntimeID == s.RuntimeID {
			for _, a := range p.Attributes {
				if a.Name == "minecraft:player.hunger" {
					s.mu.Lock()
					s.bm.hunger, s.bm.hungerKnown = a.Value, true
					s.mu.Unlock()
				}
			}
		}

	case *packet.ChangeDimension:
		s.mu.Lock()
		s.bm.drops = map[uint64]*bmDrop{}
		if s.bm.active {
			s.bmStop("Baritone stopped: the dimension changed.")
		}
		s.mu.Unlock()
	}
	return pk
}

func bmClientHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := &s.bm
	b.lastYaw, b.lastPitch = p.Yaw, p.Pitch // the real camera, before we touch it
	if !b.active {
		return pk
	}
	b.tick++
	s.bmTick(p)
	return pk
}

// bmNoteGiveUp is called by the miner when the server never let it break a
// block. Block types that fail again and again (liquids, unbreakable blocks)
// go on the avoid list so the walker doesn't stand on / dig next to them.
func (s *Session) bmNoteGiveUp(pos [3]int32, rid uint32) {
	b := &s.bm
	if !b.active || rid == 16706 || b.rids[rid] || b.avoid[rid] {
		return
	}
	if s.mine.timeouts[rid]+1 < 2 {
		return
	}
	c := s.cellOfFeet()
	if floor, has := s.world.Block(c[0], c[1]-1, c[2]); has && floor == rid {
		return // we are standing on it, so it is plainly solid ground
	}
	b.avoid[rid] = true
	s.bmInvalidate()
	log.Printf("[baritone] block id %d refused to break twice (at %v) - avoiding it", rid, pos)
}

// ---------------------------------------------------------------------------
// the per-tick state machine (s.mu held)
// ---------------------------------------------------------------------------

func (s *Session) bmTick(p *packet.PlayerAuthInput) {
	b := &s.bm
	if s.grade.active {
		s.bmStop("Baritone stopped: the grade miner was started.")
		return
	}
	s.mine.on = true // the miner does the breaking
	if b.phase != bmEat && s.bmNeedFood() && !s.mine.hasTarget && !s.grade.hasForce {
		s.bmBeginEat()
		if !b.active {
			return
		}
	}
	switch b.phase {
	case bmEat:
		s.bmEatTick(p)
	case bmScan:
		s.bmScanTick()
	case bmWork:
		s.bmWorkTick(p)
	case bmCollect:
		s.bmCollectTick(p)
	}
}

// bmAddDrop remembers a dropped item. s.mu held.
func (s *Session) bmAddDrop(rid uint64, uniq int64, pos mgl32.Vec3, name string) {
	b := &s.bm
	d := &bmDrop{pos: pos, name: name, uniq: uniq}
	pc := [3]float64{float64(pos[0]), float64(pos[1]), float64(pos[2])}
	for _, o := range b.veinOrig {
		if dist(pc, center(o)) <= 1.8 {
			d.fromVein = true
			break
		}
	}
	b.drops[rid] = d
	if b.active {
		log.Printf("[baritone] item drop %q at %.1f %.1f %.1f (from the vein: %v)", name, pos[0], pos[1], pos[2], d.fromVein)
	}
}

// bmInvalidate forgets the cached scan so lava / gravel are looked up again.
func (s *Session) bmInvalidate() {
	b := &s.bm
	b.lastOres, b.lastScan = nil, time.Time{}
	if b.active && b.phase != bmScan {
		s.bmHazardScan()
	}
}

// bmHazardIDs are the block ids we keep our distance from.
func (b *bmState) hazardIDs() []uint32 {
	if b.clearance <= 0 {
		return nil
	}
	seen := map[uint32]bool{}
	var out []uint32
	add := func(id uint32) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for id := range b.avoid {
		add(id)
	}
	for _, n := range []string{"gravel", "lava", "flowing_lava"} {
		for _, id := range b.blockRIDs[n] {
			add(id)
		}
	}
	return out
}

// bmHazardScan rebuilds the lava / gravel map in the background.
func (s *Session) bmHazardScan() {
	b := &s.bm
	ids := b.hazardIDs()
	if len(ids) == 0 {
		b.hz = nil
		return
	}
	gen := b.gen
	w := s.world
	go func() {
		hz := newBMHazards(w.scanFor(ids))
		s.mu.Lock()
		if s.bm.gen == gen && s.bm.active {
			s.bm.hz = hz
		}
		s.mu.Unlock()
	}()
}

func (s *Session) bmCmdClearance(args []string) {
	b := &s.bm
	if len(args) == 0 {
		s.Reply(fmt.Sprintf("Keeping %d blocks away from lava / gravel. Usage: /.baritonemine clearance <0-20>", b.clearance))
		return
	}
	var n int
	if _, err := fmt.Sscanf(args[0], "%d", &n); err != nil || n < 0 || n > 20 {
		s.Err("Give a number from 0 (off) to 20.")
		return
	}
	b.clearance = n
	s.bmInvalidate()
	if b.active {
		s.bmHazardScan()
	}
	s.Reply(fmt.Sprintf("Clearance from lava / gravel: %d block(s).", n))
}

// ---- scanning ----

// scanFor lists every block in the loaded sub-chunks whose runtime ID is in rids.
func (w *World) scanFor(rids []uint32) [][3]int32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out [][3]int32
	for key, sc := range w.subs {
		x0, y0, z0 := key[0]<<4, key[1]<<4, key[2]<<4
		for i, v := range sc {
			hit := false
			for _, r := range rids {
				if v == r {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
			out = append(out, [3]int32{x0 + int32(i>>8), y0 + int32(i&15), z0 + int32((i>>4)&15)})
		}
	}
	return out
}

// ridShare is the fraction of the loaded, non-air blocks that have this ID.
func (w *World) ridShare(rid, air uint32) float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	var hit, total int
	for _, sc := range w.subs {
		for _, v := range sc {
			if v == airSentinel || v == air {
				continue
			}
			total++
			if v == rid {
				hit++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(hit) / float64(total)
}

func (s *Session) bmScanTick() {
	b := &s.bm
	now := time.Now()

	// Right after a vein: reuse the last scan (minus what we mined) instead of
	// waiting for a new one. A fresh scan still happens every bmScanReuse.
	if !b.scanReady && !b.scanning && len(b.lastOres) > 0 && now.Sub(b.lastScan) < bmScanReuse {
		fresh := b.lastOres[:0:0]
		for _, o := range b.lastOres {
			if id, has := s.world.Block(o[0], o[1], o[2]); has && b.rids[id] {
				fresh = append(fresh, o)
			}
		}
		b.lastOres = fresh
		if len(fresh) > 0 {
			b.scanOres, b.scanReady = fresh, true
		}
	}
	if b.scanReady {
		b.scanReady = false
		if s.bmPickVein() {
			return
		}
		b.lastOres = nil // nothing usable left: scan again
		b.scanTries++
		b.nextScan = now.Add(bmScanEvery)
		if b.scanTries >= bmScanGiveUp {
			s.bmStop(fmt.Sprintf("No more %s found in the loaded chunks. %s", b.label, s.bmSummary()))
		}
		return
	}
	if b.scanning || now.Before(b.nextScan) {
		return
	}
	if _, ok := s.world.Air(); !ok || s.world.subCount() == 0 {
		b.nextScan = now.Add(time.Second)
		if now.Sub(b.startedAt) > 30*time.Second {
			s.bmStop("Baritone stopped: no world data received from the server (see /.mine status).")
		}
		return
	}

	b.scanning = true
	gen := b.gen
	rids := b.ridList()
	w := s.world
	hazIDs := b.hazardIDs()
	go func() {
		ores := w.scanFor(rids)
		var hz *bmHazards
		if len(hazIDs) > 0 {
			hz = newBMHazards(w.scanFor(hazIDs))
		}
		s.mu.Lock()
		if s.bm.gen == gen {
			s.bm.hz = hz
			s.bm.scanOres = ores
			s.bm.lastOres, s.bm.lastScan = ores, time.Now()
			s.bm.scanReady = true
		}
		s.bm.scanning = false
		s.mu.Unlock()
	}()
}

var bmNeigh26 = func() [][3]int32 {
	var out [][3]int32
	for dx := int32(-1); dx <= 1; dx++ {
		for dy := int32(-1); dy <= 1; dy++ {
			for dz := int32(-1); dz <= 1; dz++ {
				if dx != 0 || dy != 0 || dz != 0 {
					out = append(out, [3]int32{dx, dy, dz})
				}
			}
		}
	}
	return out
}()

var bmNeigh6 = [][3]int32{{1, 0, 0}, {-1, 0, 0}, {0, 1, 0}, {0, -1, 0}, {0, 0, 1}, {0, 0, -1}}

// bmPickVein picks the nearest ore block from the scan and flood-fills its vein.
func (s *Session) bmPickVein() bool {
	b := &s.bm
	m := &s.mine
	ores := b.scanOres
	b.scanOres = nil

	set := make(map[[3]int32]bool, len(ores))
	skippedZone := 0
	for _, o := range ores {
		if b.bad[o] || m.blacklist[o] || s.isIgnoredBlock(o[0], o[1], o[2], 0) {
			continue
		}
		if b.clearance > 0 && b.hz.near(o[0], o[1], o[2], int32(b.clearance)) {
			skippedZone++
			continue
		}
		set[o] = true
	}
	if len(set) == 0 {
		if skippedZone > 0 {
			log.Printf("[baritone] %d ore block(s) skipped: within %d blocks of lava / gravel", skippedZone, b.clearance)
		}
		return false
	}

	f := s.feetPos()
	air, _ := s.world.Air()

	// Group the ore blocks into veins, then pick the best one: close, big and
	// open to a cave beats far, tiny and buried.
	seen := make(map[[3]int32]bool, len(set))
	var vein map[[3]int32]bool
	var best [3]int32
	bestScore := math.MaxFloat64
	for start := range set {
		if seen[start] {
			continue
		}
		comp := map[[3]int32]bool{start: true}
		seen[start] = true
		stack := [][3]int32{start}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, d := range bmNeigh26 {
				n := [3]int32{cur[0] + d[0], cur[1] + d[1], cur[2] + d[2]}
				if set[n] && !comp[n] {
					comp[n] = true
					seen[n] = true
					stack = append(stack, n)
				}
			}
		}
		nearest, nearD := start, math.MaxFloat64
		exposed := false
		for o := range comp {
			dx := float64(o[0]) + 0.5 - f[0]
			dz := float64(o[2]) + 0.5 - f[2]
			dy := (float64(o[1]) + 0.5 - f[1]) * 1.5 // digging up / down is slower than walking
			if d := math.Sqrt(dx*dx + dy*dy + dz*dz); d < nearD {
				nearD, nearest = d, o
			}
			if !exposed {
				for _, nb := range bmNeigh6 {
					if id, has := s.world.Block(o[0]+nb[0], o[1]+nb[1], o[2]+nb[2]); has && isAirID(id, air) {
						exposed = true
						break
					}
				}
			}
		}
		score := nearD - 2.5*float64(min(len(comp), 10))
		if exposed {
			score -= 6
		}
		if score < bestScore {
			bestScore, best, vein = score, nearest, comp
		}
	}

	b.vein = vein
	b.veinOrig = b.veinOrig[:0]
	for p := range vein {
		b.veinOrig = append(b.veinOrig, p)
	}
	b.veinMined = 0
	b.pickedVein = 0
	b.phase = bmWork
	b.idle, b.reachStuck = 0, 0
	b.scanTries = 0
	b.progressAt = time.Now()
	m.hasLast = false

	real := math.Sqrt(math.Pow(float64(best[0])+0.5-f[0], 2) + math.Pow(float64(best[1])+0.5-f[1], 2) + math.Pow(float64(best[2])+0.5-f[2], 2))
	log.Printf("[baritone] vein of %d at %v (%.0f blocks away)", len(vein), best, real)
	return true
}

// ---- the vein ----

// bmRefreshVein drops mined blocks from the vein and (optionally) adds ore
// blocks next to it that just became visible.
func (s *Session) bmRefreshVein(expand bool) {
	b := &s.bm
	m := &s.mine
	removed := false
	for pos := range b.vein {
		id, has := s.world.Block(pos[0], pos[1], pos[2])
		if !has {
			continue
		}
		switch {
		case !b.rids[id]: // it is gone (mined, or changed)
			delete(b.vein, pos)
			b.veinMined++
			b.ores++
			removed = true
		case b.bad[pos] || m.blacklist[pos]:
			delete(b.vein, pos)
			b.bad[pos] = true
			removed = true
		}
	}
	if expand {
		cur := make([][3]int32, 0, len(b.vein))
		for pos := range b.vein {
			cur = append(cur, pos)
		}
		for _, pos := range cur {
			for _, d := range bmNeigh26 {
				n := [3]int32{pos[0] + d[0], pos[1] + d[1], pos[2] + d[2]}
				if b.vein[n] || b.bad[n] || m.blacklist[n] {
					continue
				}
				if b.clearance > 0 && b.hz.near(n[0], n[1], n[2], int32(b.clearance)) {
					continue // too close to lava / gravel
				}
				if id, has := s.world.Block(n[0], n[1], n[2]); has && b.rids[id] {
					b.vein[n] = true
					b.veinOrig = append(b.veinOrig, n)
				}
			}
		}
	}
	if removed {
		b.progressAt = time.Now()
	}
}

func (s *Session) bmVeinDone() {
	b := &s.bm
	b.veins++
	s.navCancel()
	s.grade.hasForce = false
	b.phase = bmCollect
	b.afterCollect = bmScan
	b.collectAt = time.Now().Add(350 * time.Millisecond) // the drops need a moment to show up
	b.hasCurDrop = false
	b.skipDrop = map[uint64]bool{}
	b.dropTries = 0
}

func (s *Session) bmWorkTick(p *packet.PlayerAuthInput) {
	b := &s.bm
	g := &s.grade
	m := &s.mine

	if _, ok := s.world.Air(); !ok {
		return
	}
	s.bmRefreshVein(b.tick%40 == 0)
	if len(b.vein) == 0 {
		s.bmVeinDone()
		return
	}

	if time.Since(b.progressAt) > bmStuckLimit {
		for pos := range b.vein {
			b.bad[pos] = true
		}
		b.vein = map[[3]int32]bool{}
		s.navCancel()
		b.phase = bmScan
		b.scanReady = false
		b.nextScan = time.Time{}
		return
	}

	// An obstruction the walker is mining.
	if g.hasForce {
		switch {
		case !s.blockSolid(g.force):
			g.hasForce = false
			g.forceWait = 0
		case m.blacklist[g.force]:
			// The server never let us break it: plan a route around it.
			s.navCancel()
			b.idle = 2
			return
		}
	}

	if m.hasTarget { // mining right now
		b.idle = 0
		b.reachStuck = 0
		if g.nav.active && !g.hasForce {
			s.navCancel() // a vein block came into reach: mine it instead of walking on
		}
		return
	}

	if g.nav.active {
		s.navStep(p)
		if g.nav.done || g.nav.failed {
			g.nav.done, g.nav.failed = false, false
		}
		return
	}

	// Nothing left in reach from here: first pick up what the vein dropped
	// (a diamond lying next to us), then walk on.
	if air, ok := s.world.Air(); ok {
		eye := [3]float64{float64(s.pos[0]), float64(s.pos[1]), float64(s.pos[2])}
		if _, _, _, found := s.bmPickTarget(eye, air); !found {
			if _, _, ok := s.bmNextDrop(7); ok {
				b.phase = bmCollect
				b.afterCollect = bmWork
				b.collectAt = time.Now().Add(200 * time.Millisecond)
				b.hasCurDrop = false
				return
			}
		}
	}
	b.idle = 0
	s.bmPlan()
}

// bmPickTarget chooses the vein block the miner should break now (in reach and
// in line of sight), the one next to the last mined block first.
func (s *Session) bmPickTarget(eye [3]float64, air uint32) (pos [3]int32, rid uint32, face int32, found bool) {
	b := &s.bm
	m := &s.mine
	feet := [3]float64{eye[0], eye[1] - eyeHeight, eye[2]}
	type cand struct {
		pos [3]int32
		rid uint32
		d   float64
		key float64
	}
	var cands []cand
	for p := range b.vein {
		if b.bad[p] || m.blacklist[p] || (underFeet(p, feet) && !s.bmSafeBelow(p)) {
			continue
		}
		id, has := s.world.Block(p[0], p[1], p[2])
		if !has || !b.rids[id] {
			continue
		}
		d := dist(eye, center(p))
		if d > m.reach {
			continue
		}
		key := d
		if m.hasLast {
			key = dist(center(m.last), center(p)) + 0.001*d
		}
		cands = append(cands, cand{p, id, d, key})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].key < cands[j].key })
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

// bmSafeBelow: mining the block under our feet is fine when solid, safe
// ground lies under it (we drop one block into the hole).
func (s *Session) bmSafeBelow(p [3]int32) bool {
	b := &s.bm
	air, ok := s.world.Air()
	if !ok {
		return false
	}
	id, has := s.world.Block(p[0], p[1]-1, p[2])
	if !has || isAirID(id, air) || b.avoid[id] {
		return false
	}
	return !(b.clearance > 0 && b.hz.near(p[0], p[1]-1, p[2], int32(b.clearance)))
}

// bmFindTarget replaces findTarget while /.baritonemine is running: the
// obstruction the walker wants gone, or a block of the vein.
func (s *Session) bmFindTarget(eye [3]float64) (pos [3]int32, rid uint32, face int32, found bool) {
	g := &s.grade
	m := &s.mine
	b := &s.bm
	if s.world.subCount() == 0 {
		return
	}
	air, ok := s.world.Air()
	if !ok {
		return
	}
	if g.hasForce {
		id, has := s.world.Block(g.force[0], g.force[1], g.force[2])
		if has && !isAirID(id, air) && !m.blacklist[g.force] && dist(eye, center(g.force)) <= m.reach+0.35 {
			c := center(g.force)
			f := faceFor(eye[0]-c[0], eye[1]-c[1], eye[2]-c[2])
			if vf, vis := s.visibleFace(eye, g.force, air); vis {
				f = vf
			}
			return g.force, id, f, true
		}
		return
	}
	if b.phase == bmWork {
		return s.bmPickTarget(eye, air)
	}
	return
}

// bmEnv builds the path finder for open-world digging between two cells.
func (s *Session) bmEnv(a, z [3]int32, marginXZ, marginY int32) *planEnv {
	b := &s.bm
	m := &s.mine
	air, _ := s.world.Air()
	e := &planEnv{s: s, air: air, allowBreak: true, dig: true}
	if b.clearance > 0 && b.hz.near(a[0], a[1], a[2], int32(b.clearance)) {
		e.noClear = true // we are already inside a zone: let us walk out of it
	}
	for i := 0; i < 3; i++ {
		lo, hi := a[i], z[i]
		if lo > hi {
			lo, hi = hi, lo
		}
		mg := marginXZ
		if i == 1 {
			mg = marginY
		}
		e.lo[i], e.hi[i] = lo-mg, hi+mg
	}
	cache := map[[3]int32]bool{}
	e.breakOK = func(x, y, zz int32) bool {
		pos := [3]int32{x, y, zz}
		if v, ok := cache[pos]; ok {
			return v
		}
		ok := func() bool {
			if m.blacklist[pos] || b.bad[pos] {
				return false
			}
			id, has := s.world.Block(x, y, zz)
			if !has || isAirID(id, air) || b.avoid[id] || s.isIgnoredBlock(x, y, zz, id) {
				return false
			}
			if !e.noClear && b.clearance > 0 && b.hz.near(x, y, zz, int32(b.clearance)) {
				return false
			}
			// never open a wall to something we must stay away from
			for _, o := range bmNeigh6 {
				if nid, nh := s.world.Block(x+o[0], y+o[1], zz+o[2]); nh && b.avoid[nid] {
					return false
				}
			}
			return true
		}()
		cache[pos] = ok
		return ok
	}
	return e
}

func cellOfPoint(x, y, z float64) [3]int32 {
	return [3]int32{int32(math.Floor(x)), int32(math.Floor(y)), int32(math.Floor(z))}
}

// bmPlan runs when nothing is in reach: walk (and tunnel) towards the nearest
// block of the vein.
func (s *Session) bmPlan() {
	b := &s.bm
	m := &s.mine
	air, ok := s.world.Air()
	if !ok {
		return
	}
	s.learnWalkThrough()
	eye := [3]float64{float64(s.pos[0]), float64(s.pos[1]), float64(s.pos[2])}

	// Something is already in reach: the miner takes it. If it never does,
	// give that block up after a while.
	if bp, _, _, found := s.bmPickTarget(eye, air); found {
		b.reachStuck++
		if b.reachStuck >= 30 {
			b.reachStuck = 0
			b.bad[bp] = true
			log.Printf("[baritone] %v is in reach but never gets mined - skipping it", bp)
		}
		return
	}
	b.reachStuck = 0

	ref := eye // walking distance is what costs time, not distance to the last block
	var t [3]int32
	bestD := math.MaxFloat64
	for p := range b.vein {
		if b.bad[p] || m.blacklist[p] {
			continue
		}
		if d := dist(ref, center(p)); d < bestD {
			bestD, t = d, p
		}
	}
	if bestD == math.MaxFloat64 {
		return // the refresh ends this vein next tick
	}

	start := s.cellOfFeet()
	sc := center(start)
	tc := center(t)
	far := dist(sc, tc) > bmFarDist
	reachG := m.reach - 0.7
	tries := b.planTry[t]

	var goal func([3]int32) bool
	var h func([3]int32) float64
	var env *planEnv
	if far {
		step := bmHop
		switch {
		case tries == 1:
			step = 8
		case tries >= 2:
			step = 5
		}
		d := dist(sc, tc)
		wp := [3]float64{sc[0] + (tc[0]-sc[0])/d*step, sc[1] + (tc[1]-sc[1])/d*step, sc[2] + (tc[2]-sc[2])/d*step}
		env = s.bmEnv(start, cellOfPoint(wp[0], wp[1], wp[2]), 10, 8)
		goal = func(c [3]int32) bool { return dist(center(c), wp) <= 3.5 }
		h = func(c [3]int32) float64 {
			v := dist(center(c), wp) - 3.5
			if v < 0 {
				return 0
			}
			return v * bmHeuristic
		}
	} else {
		env = s.bmEnv(start, t, 10, 8)
		goal = func(c [3]int32) bool {
			if c[0] == t[0] && c[2] == t[2] && c[1] <= t[1]+1 {
				return false // never stand on / in the target
			}
			e := [3]float64{float64(c[0]) + 0.5, float64(c[1]) + eyeHeight, float64(c[2]) + 0.5}
			d := dist(e, tc)
			if d > reachG {
				return false
			}
			if d < 1.6 {
				return true
			}
			_, vis := s.visibleFace(e, t, air)
			return vis
		}
		h = func(c [3]int32) float64 {
			e := [3]float64{float64(c[0]) + 0.5, float64(c[1]) + eyeHeight, float64(c[2]) + 0.5}
			v := dist(e, tc) - reachG
			if v < 0 {
				return 0
			}
			return v * bmHeuristic
		}
	}

	path, br, found := env.search(start, goal, h, bmMaxNodes)
	if !found {
		b.planTry[t]++
		if far && b.planTry[t] < 3 {
			log.Printf("[baritone] no route for hop #%d towards %v - trying a shorter hop", b.planTry[t], t)
			return
		}
		if far {
			// The whole vein is out of reach: skip all of it.
			for p := range b.vein {
				b.bad[p] = true
			}
		} else {
			b.bad[t] = true
			log.Printf("[baritone] no route to %v - skipping that block", t)
		}
		if bad := b.bad[t]; bad && len(b.vein) <= 1 {
			s.debugNav(start)
		}
		return
	}
	if len(path) == 0 {
		b.bad[t] = true // we are where we should be, yet it can't be mined
		log.Printf("[baritone] already in position for %v but it can't be mined - skipping it", t)
		return
	}
	log.Printf("[baritone] route to %v: %d steps (far=%v)", t, len(path), far)
	s.navBegin(path, br, false, 0, 0)
}

// ---- collecting the drops ----

var bmJunkWords = []string{"cobblestone", "cobbled_deepslate", "dirt", "gravel", "sand", "granite", "diorite",
	"andesite", "tuff", "netherrack", "flint", "clay", "calcite", "basalt", "blackstone", "dripstone", "moss", "mud"}

// bmIsJunk: items that come from tunnelling, not from the vein.
func bmIsJunk(name string) bool {
	n := bmNorm(name)
	if n == "" {
		return false
	}
	if n == "stone" || n == "deepslate" {
		return true
	}
	for _, j := range bmJunkWords {
		if strings.Contains(n, j) {
			return true
		}
	}
	return false
}

// bmNextDrop is the nearest wanted item near the vein.
func (s *Session) bmNextDrop(maxFromPlayer float64) (id uint64, d *bmDrop, ok bool) {
	b := &s.bm
	f := s.feetPos()
	bestD := math.MaxFloat64
	for did, dr := range b.drops {
		if b.skipDrop[did] {
			continue
		}
		pc := [3]float64{float64(dr.pos[0]), float64(dr.pos[1]), float64(dr.pos[2])}
		dd := dist(f, pc)
		if maxFromPlayer > 0 && dd > maxFromPlayer {
			continue
		}
		if !dr.fromVein { // otherwise only what is plainly not tunnelling junk
			if dr.name == "" || bmIsJunk(dr.name) {
				continue
			}
			near := false
			for _, o := range b.veinOrig {
				if dist(pc, center(o)) <= bmDropRadius {
					near = true
					break
				}
			}
			if !near {
				continue
			}
		}
		if dd < bestD {
			bestD, id, d, ok = dd, did, dr, true
		}
	}
	return
}

func (s *Session) bmCollectDone() {
	b := &s.bm
	s.navCancel()
	if b.afterCollect == bmWork && len(b.vein) > 0 {
		b.phase = bmWork
		b.afterCollect = bmScan
		b.hasCurDrop = false
		b.progressAt = time.Now()
		return
	}
	b.phase = bmScan
	b.scanReady = false
	b.nextScan = time.Time{}
	b.vein = map[[3]int32]bool{}
	b.veinOrig = nil
	b.hasCurDrop = false
	b.skipDrop = map[uint64]bool{}
}

func (s *Session) bmCollectTick(p *packet.PlayerAuthInput) {
	b := &s.bm
	g := &s.grade
	now := time.Now()
	if now.Before(b.collectAt) {
		return
	}
	if g.nav.active {
		s.navStep(p)
		if g.nav.done || g.nav.failed {
			g.nav.done, g.nav.failed = false, false
		}
		return
	}

	id, dr, ok := s.bmNextDrop(0)
	if !ok {
		s.bmCollectDone()
		return
	}
	if !b.hasCurDrop || b.curDrop != id {
		b.curDrop, b.hasCurDrop, b.dropSince, b.dropTries = id, true, now, 0
	}
	b.dropTries++
	if now.Sub(b.dropSince) > bmDropTimeout || b.dropTries > 6 {
		b.skipDrop[id] = true
		b.hasCurDrop = false
		log.Printf("[baritone] giving up on drop %d (%s) at %.1f %.1f %.1f", id, dr.name, dr.pos[0], dr.pos[1], dr.pos[2])
		return
	}

	ix, iy, iz := float64(dr.pos[0]), float64(dr.pos[1]), float64(dr.pos[2])
	start := s.cellOfFeet()
	env := s.bmEnv(start, cellOfPoint(ix, iy, iz), 12, 8)
	env.allowBreak, env.dig = false, false // the vein's cave is already open
	goal := func(c [3]int32) bool {
		return math.Abs(float64(c[0])+0.5-ix) <= 1.0 && math.Abs(float64(c[2])+0.5-iz) <= 1.0 &&
			float64(c[1]) >= iy-1.3 && float64(c[1]) <= iy+0.7
	}
	h := func(c [3]int32) float64 {
		return math.Hypot(float64(c[0])+0.5-ix, float64(c[2])+0.5-iz) + 0.5*math.Abs(float64(c[1])-iy)
	}
	path, br, found := env.search(start, goal, h, 20000)
	if !found {
		b.skipDrop[id] = true
		b.hasCurDrop = false
		log.Printf("[baritone] no route to drop %d (%s) - skipping it", id, dr.name)
		return
	}
	s.navBegin(path, br, true, ix, iz)
}

// ---------------------------------------------------------------------------
// eating
// ---------------------------------------------------------------------------

// Best first. Anything not listed is never eaten (golden apples, chorus fruit,
// raw chicken, rotten flesh, pufferfish, spider eyes ... are left alone).
var bmFoodRank = []string{"cooked_beef", "cooked_porkchop", "cooked_mutton", "cooked_salmon", "cooked_chicken",
	"cooked_rabbit", "cooked_cod", "pumpkin_pie", "bread", "baked_potato", "rabbit_stew", "mushroom_stew",
	"beetroot_soup", "golden_carrot", "carrot", "apple", "melon_slice", "sweet_berries", "glow_berries",
	"cookie", "dried_kelp", "beetroot", "potato", "beef", "porkchop", "mutton", "salmon", "cod"}

func (s *Session) bmItemID(it protocol.ItemInstance) string {
	if it.Stack.ItemType.NetworkID == 0 || it.Stack.Count == 0 {
		return ""
	}
	return bmNorm(s.itemNames[it.Stack.ItemType.NetworkID])
}

// bmFoodSlot is the hotbar slot with the best food (-1 if none).
func (s *Session) bmFoodSlot() int {
	best, bestRank := -1, len(bmFoodRank)
	for i := 0; i < 9; i++ {
		id := s.bmItemID(s.inv.slots[i])
		if id == "" {
			continue
		}
		for r, f := range bmFoodRank {
			if id == f && r < bestRank {
				best, bestRank = i, r
			}
		}
	}
	return best
}

// bmHotbarList names the hotbar items for messages / debugging.
func (s *Session) bmHotbarList() string {
	var parts []string
	for i := 0; i < 9; i++ {
		n := s.itemName(s.inv.slots[i])
		if n == "" {
			n = "-"
		}
		parts = append(parts, fmt.Sprintf("%d:%s", i+1, strings.TrimPrefix(n, "minecraft:")))
	}
	return strings.Join(parts, " ")
}

func (s *Session) bmFoodCount() int {
	n := 0
	for i := 0; i < 9; i++ {
		id := s.bmItemID(s.inv.slots[i])
		for _, f := range bmFoodRank {
			if id == f {
				n += int(s.inv.slots[i].Stack.Count)
				break
			}
		}
	}
	return n
}

func (s *Session) bmNeedFood() bool {
	b := &s.bm
	return b.hungerKnown && b.hunger <= b.hungerAt && time.Since(b.lastEat) > 1500*time.Millisecond
}

func (s *Session) bmCmdHunger(args []string) {
	b := &s.bm
	if len(args) == 0 {
		s.Reply(fmt.Sprintf("Eating at hunger <= %.0f (of 20). Usage: /.baritonemine hunger <1-19>", b.hungerAt))
		return
	}
	var n int
	if _, err := fmt.Sscanf(args[0], "%d", &n); err != nil || n < 1 || n > 19 {
		s.Err("Give a number from 1 to 19.")
		return
	}
	b.hungerAt = float32(n)
	s.Reply(fmt.Sprintf("Will eat when the hunger bar is at or below %d/20.", n))
}

func (s *Session) bmBeginEat() {
	b := &s.bm
	slot := s.bmFoodSlot()
	if slot < 0 {
		s.bmStop(fmt.Sprintf("No food in your hotbar and hunger is %.0f/20 - stopped. %s", b.hunger, s.bmSummary()))
		return
	}
	b.toolSlot = s.findPickaxe()
	if b.toolSlot < 0 {
		b.toolSlot = s.inv.held
	}
	if b.phase != bmEat {
		b.prevPhase = b.phase
	}
	b.phase = bmEat
	b.eatStage, b.eatSlot, b.eatTries = 0, slot, 0
	b.eatAt = time.Time{}
	s.navCancel()
	s.grade.hasForce = false
	log.Printf("[baritone] hunger %.0f - eating %s from slot %d", b.hunger, s.bmItemID(s.inv.slots[slot]), slot)
}

// bmEatTick: select the food, start using it, finish, check it worked, and go
// back to the pickaxe. One step at a time, the player stands still.
func (s *Session) bmEatTick(p *packet.PlayerAuthInput) {
	b := &s.bm
	now := time.Now()
	if now.Before(b.eatAt) {
		return
	}
	item := s.inv.slots[b.eatSlot%36]
	switch b.eatStage {
	case 0: // switch to the food
		if s.bmItemID(item) == "" {
			s.bmBeginEat() // the stack ran out: find another
			return
		}
		s.selectHotbar(b.eatSlot)
		b.eatBefore, b.eatCount, b.eatName = b.hunger, item.Stack.Count, s.bmItemID(item)
		b.eatStage = 1
		b.eatAt = now.Add(250 * time.Millisecond)

	case 1: // start eating
		pos := mgl32.Vec3{p.Position[0], p.Position[1], p.Position[2]}
		use := protocol.UseItemTransactionData{
			ActionType:       protocol.UseItemActionClickAir,
			TriggerType:      protocol.TriggerTypePlayerInput,
			HotBarSlot:       int32(b.eatSlot),
			HeldItem:         item,
			Position:         pos,
			ClickedPosition:  mgl32.Vec3{},
			ClientPrediction: protocol.ClientPredictionSuccess,
		}
		cp := use
		s.WriteServer(&packet.InventoryTransaction{TransactionData: &cp})
		// servers with server-authoritative item use read it from the input packet
		p.InputData.Set(packet.InputFlagPerformItemInteraction)
		p.InputData.Set(packet.InputFlagStartUsingItem)
		p.ItemInteractionData = protocol.Option(use)
		dur := 1750 * time.Millisecond
		if b.eatName == "dried_kelp" {
			dur = 950 * time.Millisecond
		}
		b.eatStage = 2
		b.eatAt = now.Add(dur)

	case 2: // finished chewing
		s.WriteServer(&packet.InventoryTransaction{
			TransactionData: &protocol.ReleaseItemTransactionData{
				ActionType:   protocol.ReleaseItemActionRelease,
				HotBarSlot:   int32(b.eatSlot),
				HeldItem:     item,
				HeadPosition: mgl32.Vec3{p.Position[0], p.Position[1], p.Position[2]},
			},
		})
		b.eatStage = 3
		b.eatAt = now.Add(600 * time.Millisecond)

	case 3: // did it work?
		worked := b.hunger > b.eatBefore+0.01 || item.Stack.Count < b.eatCount || s.bmItemID(item) != b.eatName
		if !worked {
			b.eatTries++
			if b.eatTries >= 3 {
				s.bmStop("Eating doesn't seem to work on this server (hunger didn't change) - stopped.")
				return
			}
			b.eatStage = 0
			return
		}
		b.eaten++
		b.lastEat = now
		b.progressAt = now
		s.selectHotbar(b.toolSlot)
		b.phase = b.prevPhase
		b.idle = 0
	}
}
