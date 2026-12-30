package modules

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// Grade miner:  /.mine grade <letter>  then  /.mine
// ---------------------------------------------------------------------------

type gradePhase int

const (
	gpIdle        gradePhase = iota
	gpMenuTP                 // book menu: pressing "Teleport to Mine <grade>"
	gpCheckMine              // polling (1s x 5) whether we are in range of the mine
	gpPrep                   // pickaxe check, load mine data, scan
	gpMining                 // mining layer by layer
	gpRepairSpawn            // /spawn sent to repair
	gpRepairWalk             // walking to the repair man
	gpRepairTalk             // clicking the NPC / answering the dialogue
)

const defaultSellSlots = 18 // autosell when this many of the 36 slots are used

type gradeState struct {
	grade     string
	auto      bool   // no grade chosen: the mine is detected after the portal
	label     string // name shown in the HUD ("Mine" / "Mine U")
	autosell  bool
	sellMode  string // "command" (/sell) or "menu" (book + Sell All Blocks button)
	ms        menuSell
	sellAt    int           // autosell when this many slots (1-34) are used
	sellSnap  *sellSnapshot // inventory before a sale, to tell what was sold
	skipCheck bool          // /.mine skip: no 3 second "are you mining right now" wait
	repair    bool
	repairAt  int // repair when durability <= this percent

	active     bool
	phase      gradePhase
	def        MineDef
	hasDef     bool
	off        int   // slab Y = (TopY/BottomY value) + off
	slabY      int32 // block layer being mined
	layersDone int
	tick       int
	phaseStart time.Time
	nextCheck  time.Time
	checks     int
	prepStep   int
	savedTele  bool
	bookPin    int       // /.mine book <slot>: the menu book's hotbar slot (-1 = find it)
	pickPin    int       // /.mine pickaxe <slot>: the pickaxe's hotbar slot (-1 = find it)
	tpAt       time.Time // the server last teleported us far away (a mine reset does that)
	tpMineTick int       // the miner's tick at that moment
	lastReset  time.Time
	fov        int        // /.mine fov: the miner only works inside this cone (degrees)
	fovDir     [3]float64 // heading of the cone
	fovSet     bool
	dugIn      bool                // the block under our feet was mined first
	digFeet    float64             // feet height when that began
	broken     map[[3]int32]uint32 // blocks we mined -> what they were (put back into our picture of the world after a reset)
	lastPos    [3]float32
	lastPosOK  bool
	outSince   time.Time // since when we are outside the mine while mining
	topBase    int       // fewest solid blocks seen in the top layer since we left it
	topBaseSet bool
	blClear    time.Time // last time the "can't mine this block" list was emptied
	badSince   time.Time // since when the surroundings are not usable
	noPick     int       // seconds in a row without a pickaxe in the hotbar
	roam       bool      // /.mine 360: mine everything around, walk on when nothing is in reach
	savedReach float64   // the miner's reach before 360 changed it
	roamWait   time.Time
	idle       int
	allowFloor bool
	skipped    int
	fail       map[[3]int32]int
	fellMsg    bool
	noPath     int
	sprinting  bool
	ladderRID  map[uint32]bool // block types of the ladder: never mined
	prepWait   time.Time       // do nothing until this moment (3s after the portal)
	entering   bool            // walking straight into the mine, ignoring blocks
	reachStuck int
	passRID    map[uint32]bool // thin blocks we stand in (carpet...) = walkable

	force     [3]int32 // obstruction the miner must break (set by the walker)
	hasForce  bool
	forceWait int

	pickSlot        int
	nextSell        time.Time
	nextRepairCheck time.Time
	repairFails     int
	lowReads        int // consecutive low-durability readings (a repair needs 3)
	durWarned       bool

	awaitForm   bool
	formHandled bool
	formAt      time.Time
	talkTries   int
	nextTalk    time.Time

	nav navState
}

func newGradeState() gradeState {
	return gradeState{sellMode: "command", sellAt: defaultSellSlots, repairAt: 20, bookPin: -1, pickPin: -1, fov: defaultFOV, fail: map[[3]int32]int{}, passRID: map[uint32]bool{}, ladderRID: map[uint32]bool{}}
}

// invState mirrors the player's inventory (window 0) from server packets.
type invState struct {
	slots   [36]protocol.ItemInstance
	held    int
	cursor  protocol.ItemInstance                   // the item on the cursor (inventory screen)
	pending map[int32][]protocol.StackRequestAction // item moves waiting for the server's answer
	stamp   [36]time.Time                           // when each slot was last updated
}

// Raw sends a chat line exactly as given (no colour wrapper).
func (s *Session) Raw(msg string) {
	if s.hud.isHidden() {
		return
	}
	if msg == "" {
		msg = " " // the protocol rejects empty messages
	}
	_ = s.Client.WritePacket(&packet.Text{TextType: packet.TextTypeRaw, Message: msg})
}

// SetItems stores the server's item table (network ID -> name) for pickaxe detection.
func SetItems(s *Session, items []protocol.ItemEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range items {
		s.itemNames[int32(it.RuntimeID)] = it.Name
	}
}

func init() {
	RegisterClientHook(gradeClientHook)
	RegisterServerHook(gradeServerHook)
}

// ---- commands (called from runMine with s.mu held) ----

func (s *Session) gradeCmdGrade(args []string) {
	g := &s.grade
	if len(args) == 0 {
		if g.grade == "" {
			s.Err("No grade selected. Use /.mine grade <letter>")
		} else {
			s.Reply("Selected grade: §f" + g.grade)
		}
		return
	}
	a := strings.ToUpper(strings.TrimSpace(args[0]))
	if len(a) != 1 || a[0] < 'A' || a[0] > 'Z' {
		s.Err("Usage: /.mine grade <letter>   (e.g. /.mine grade U)")
		return
	}
	g.grade = a
	if _, ok := lookupMine(a); !ok {
		s.Err(fmt.Sprintf("Grade %s selected, but there are no mine coordinates for it yet (add it to mines.json).", a))
		return
	}
	s.Good("Grade " + a + " selected")
	s.NotifyText("§b§lGrade " + a + " §r§8» §aselected")
}

func (s *Session) gradeCmdRepair(args []string) {
	g := &s.grade
	detail := func() string { return strconv.Itoa(g.repairAt) + "%" }
	if len(args) == 0 {
		state := "OFF"
		if g.repair {
			state = "ON"
		}
		s.Reply(fmt.Sprintf("AutoRepair is %s (repairs at %d%% durability)", state, g.repairAt))
		return
	}
	switch strings.ToLower(args[0]) {
	case "on":
		g.repair = true
		g.repairFails = 0
		s.Toggled("AutoRepair", detail(), true)
	case "off":
		g.repair = false
		s.Toggled("AutoRepair", "", false)
	case "durability", "dur":
		if len(args) < 2 {
			s.Err("Usage: /.mine autorepair durability <10-50>")
			return
		}
		n, ok := parseRange(args[1], 10, 50)
		if !ok {
			s.Err("Durability must be 10% to 50%")
			return
		}
		g.repairAt = n
		g.repairFails = 0
		s.Reply(fmt.Sprintf("AutoRepair durability: %d%%", n))
		if g.repair {
			s.Refresh("AutoRepair", detail())
		}
	default:
		s.Err("Usage: /.mine autorepair on|off | durability <10-50>")
	}
}

// gradeCmdSkip: /.mine skip [on|off] - skip the 3 second check that waits to
// see whether YOU are mining right now.
func (s *Session) gradeCmdSkip(args []string) {
	g := &s.grade
	on := !g.skipCheck
	if len(args) > 0 {
		switch strings.ToLower(args[0]) {
		case "on":
			on = true
		case "off":
			on = false
		}
	}
	g.skipCheck = on
	if on {
		s.Good("Mine skip ON (the 3 second check is skipped)")
	} else {
		s.Err("Mine skip OFF (the 3 second check is kept)")
	}
}

// gradeToggle is /.mine: start the grade miner, or stop it if it is running.
func (s *Session) gradeToggle() {
	g := &s.grade
	if g.active {
		s.gradeStop(true, fmt.Sprintf("Mining stopped (%d blocks mined)", s.mine.mined))
		return
	}
	if s.bm.active {
		s.Err("Stop /.baritonemine first (/.baritonemine stop).")
		return
	}
	if g.grade == "" {
		s.Err("Select your grade first: /.mine grade <A-Z>")
		return
	}
	const auto = false
	def, ok := lookupMine(g.grade)
	if !ok {
		s.Err(fmt.Sprintf("No mine coordinates are set for grade %s yet (add it to mines.json).", g.grade))
		return
	}
	m := &s.mine
	if m.on { // stop the free miner first
		if m.hasTarget {
			m.abort = true
		}
		m.on = false
		s.revokeFlyLB()
	}
	if s.cmdTpl == nil {
		s.Err("Can't send server commands yet - run any command once and try again.")
		return
	}
	g.auto = auto
	g.def, g.hasDef = def, true
	g.label = "Mine ≤" + g.grade
	g.active = true
	g.layersDone, g.skipped, g.idle = 0, 0, 0
	g.fail = map[[3]int32]int{}
	g.allowFloor, g.fellMsg, g.durWarned = false, false, false
	g.noPath, g.reachStuck = 0, 0
	g.prepWait, g.entering = time.Time{}, false
	g.repairFails = 0
	g.awaitForm, g.formHandled = false, false
	g.savedTele = m.tele
	m.tele = false // we walk, we do not fly
	m.hasTarget = false
	m.abort = false
	m.mined = 0
	s.navCancel()
	log.Printf("[grade] start grade=%s", g.grade)
	s.Notify(g.label, true)
	s.gradeTravel()
	if g.active { // (a missing menu book stops it right away)
		s.Good("Mine ON")
	}
}

// gradeStop stops everything. s.mu must be held.
func (s *Session) gradeStop(notify bool, msg string) {
	g := &s.grade
	m := &s.mine
	if !g.active {
		return
	}
	g.active = false
	g.phase = gpIdle
	g.awaitForm = false
	s.menuSellCancel()
	s.navCancel()
	if m.on {
		m.on = false
		if m.hasTarget {
			m.abort = true
		}
	}
	m.tele = g.savedTele
	if g.roam {
		m.reach = g.savedReach
		g.roam = false
	}
	log.Printf("[grade] stop: %s", msg)
	if msg != "" {
		s.Reply(msg)
	}
	if notify {
		s.Notify(g.label, false)
	}
	if g.auto {
		g.hasDef = false // detect the mine again next time
	}
}

func (s *Session) gradeFail(msg string) {
	s.Err(msg)
	s.gradeStop(true, "")
}

// ---- location / travel ----

func atSpawn(f [3]float64) bool {
	return math.Hypot(f[0]-spawnPos[0], f[2]-spawnPos[2]) <= spawnRadius && math.Abs(f[1]-spawnPos[1]) <= 4
}

func (s *Session) feetPos() [3]float64 {
	return [3]float64{float64(s.pos[0]), float64(s.pos[1]) - eyeHeight, float64(s.pos[2])}
}

func (s *Session) gradeNearMine() bool {
	g := &s.grade
	if !g.hasDef {
		return false
	}
	f := s.feetPos()
	return g.def.distTo(f[0], f[1], f[2]) <= nearMineRange
}

// sendCommand sends a command to the server as the player (re-using the
// origin of the last command the real client sent, so it is always valid).
func (s *Session) sendCommand(line string) {
	if s.cmdTpl == nil {
		return
	}
	cp := *s.cmdTpl
	cp.CommandLine = line
	s.WriteServer(&cp)
}

// gradeDetectMine is used when no grade was chosen: once the player stands
// within range of one of the known mines, that mine becomes the target. It
// returns true when a mine is known (chosen or detected).
func (s *Session) gradeDetectMine() bool {
	g := &s.grade
	if g.hasDef {
		return true
	}
	if !g.auto {
		return false
	}
	f := s.feetPos()
	var best MineDef
	bestD := math.MaxFloat64
	for _, d := range loadAllMines() {
		if dist := d.distTo(f[0], f[1], f[2]); dist <= nearMineRange && dist < bestD {
			best, bestD = d, dist
		}
	}
	if bestD == math.MaxFloat64 {
		return false
	}
	g.def, g.hasDef = best, true
	log.Printf("[grade] detected your mine: grade %s", best.Grade)
	return true
}

// gradeTravel gets the player into the mine: already there = go on, otherwise
// open the menu book and press "Teleport to Mine <grade>".
func (s *Session) gradeTravel() {
	g := &s.grade
	g.phaseStart = time.Now()
	if s.gradeNearMine() {
		s.gradeArrived()
		return
	}
	s.menuTeleportStart()
}

// ---- the per-tick state machine ----

func gradeClientHook(s *Session, pk packet.Packet) packet.Packet {
	if me, ok := pk.(*packet.MobEquipment); ok {
		s.mu.Lock()
		s.inv.held = int(me.HotBarSlot)
		if me.WindowID == 0 && me.HotBarSlot < 9 {
			s.invSet(int(me.HotBarSlot), me.NewItem) // the client's own view of that slot
		}
		s.mu.Unlock()
		return pk
	}
	if rq, ok := pk.(*packet.ItemStackRequest); ok {
		s.mu.Lock()
		s.recordStackRequests(rq)
		s.mu.Unlock()
		return pk
	}
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grade.sprinting && !s.grade.nav.active {
		p.InputData.Set(packet.InputFlagStopSprinting)
		s.grade.sprinting = false
	}
	if !s.grade.active {
		return pk
	}
	// During the 3 second wait at the mine: if YOU mine a block, the
	// auto-miner does not take over.
	if s.grade.phase == gpPrep && time.Now().Before(s.grade.prepWait) && playerIsBreaking(p) {
		s.gradeStop(true, "You mined a block yourself - the auto-miner did not start.")
		return pk
	}
	if g := &s.grade; true {
		// a position that jumps many blocks in one tick = the server teleported us
		cur := [3]float32{p.Position[0], p.Position[1], p.Position[2]}
		if g.lastPosOK {
			dx, dy, dz := float64(cur[0]-g.lastPos[0]), float64(cur[1]-g.lastPos[1]), float64(cur[2]-g.lastPos[2])
			if dx*dx+dy*dy+dz*dz > 36 {
				g.tpAt, g.tpMineTick = time.Now(), s.mine.tick
			}
		}
		g.lastPos, g.lastPosOK = cur, true
	}
	s.grade.tick++
	s.gradeTick(p)
	return pk
}

func (s *Session) gradeTick(p *packet.PlayerAuthInput) {
	g := &s.grade
	switch g.phase {
	case gpMenuTP:
		s.menuSellTick(p)

	case gpCheckMine:
		if s.gradeDetectMine() && s.gradeNearMine() {
			s.gradeArrived()
			return
		}
		if time.Now().After(g.nextCheck) {
			g.checks++
			if g.checks >= 5 {
				s.gradeFail("Unable to start mining. Please make sure you're in the grade you've selected.")
				return
			}
			g.nextCheck = time.Now().Add(time.Second)
		}

	case gpPrep:
		s.gradePrep()

	case gpMining:
		s.gradeMiningTick(p)

	case gpRepairSpawn, gpRepairWalk, gpRepairTalk:
		s.gradeRepairTick(p)
	}
}

// ---- preparation: pickaxe, world data, scan ----

// gradeArrived: we are at the mine. Wait 3 seconds (the teleport / chunks need
// a moment, and if YOU mine a block meanwhile the auto-miner does not take
// over) before doing anything else. /.mine skip turns the wait off.
func (s *Session) gradeArrived() {
	g := &s.grade
	g.phase, g.prepStep, g.phaseStart = gpPrep, 0, time.Now()
	g.prepWait = time.Now()
	if !g.skipCheck {
		g.prepWait = time.Now().Add(3 * time.Second)
	}
}

// insideMine: are the player's feet inside the mining area?
func (s *Session) insideMine() bool {
	g := &s.grade
	f := s.feetPos()
	x0, x1, z0, z1 := g.def.bounds()
	return f[0] >= float64(x0) && f[0] < float64(x1)+1 &&
		f[2] >= float64(z0) && f[2] < float64(z1)+1 &&
		f[1] <= float64(g.def.TopY)+0.6 && f[1] >= float64(g.def.BottomY)-1
}

func (s *Session) gradePrep() {
	g := &s.grade
	if time.Now().Before(g.prepWait) {
		return
	}
	switch g.prepStep {
	case 0:
		slot := s.findPickaxe()
		if slot < 0 {
			if time.Since(g.prepWait) < 5*time.Second {
				return // the inventory may still be arriving: look again next tick
			}
			s.gradeFail("No Picaxe was found in any of the hotbar slots. Hotbar as I see it: " + s.bmHotbarList() + "  (/.mine pickaxe shows more)")
			return
		}
		g.pickSlot = slot
		if s.inv.held != slot {
			s.selectHotbar(slot)
		}
		s.requestNearbySubChunks(s.pos)
		g.prepStep, g.phaseStart = 1, time.Now()

	case 1:
		_, _, unknown, _ := s.mineStats(g.def, -1)
		okSurr, why := s.surroundings()
		if (unknown > 0 || !okSurr) && time.Since(g.phaseStart) < 15*time.Second {
			if g.tick%60 == 0 {
				s.requestNearbySubChunks(s.pos)
				if !okSurr {
					log.Printf("[grade] waiting for the surroundings: %s", why)
				}
			}
			return
		}
		if !okSurr {
			s.gradeFail("The blocks around you did not load (" + why + "). Try again in a moment.")
			return
		}
		g.prepStep = 2

	case 2:
		d := g.def
		s.learnLadderRIDs()
		topSolid, _, _ := s.slabCounts(d, int32(d.TopY))
		if topSolid >= 3 {
			g.off = 0 // the Y values are block layers
		} else {
			g.off = -1 // the Y values are standing heights; blocks are one lower
		}
		log.Printf("[grade] calibrate: top-slab solids=%d -> offset %d", topSolid, g.off)

		top, bottom := int32(d.TopY+g.off), int32(d.BottomY+g.off)
		start := int32(math.MinInt32)
		for y := top; y >= bottom; y-- {
			if len(s.slabRemaining(d, y)) > 0 {
				start = y
				break
			}
		}
		if start == int32(math.MinInt32) {
			s.gradeStop(true, "This mine is already completely mined!")
			return
		}
		g.slabY = start
		g.layersDone = int(top - start)
		g.allowFloor = false
		g.fail = map[[3]int32]int{}
		g.idle = 0
		g.phase = gpMining
		switch {
		case s.onSlabLanding():
			s.gradeEnableMiner()
		case s.gradeEnterPlan():
			// walking / climbing down to the blocks; the miner starts when we land
		case s.insideMine():
			s.gradeEnableMiner()
		default:
			// Could not plan a route: walk straight to the top of the ladder,
			// ignoring every block in the way. The miner stays off until we
			// are inside.
			lx, lz := d.ladder()
			s.navBegin([][3]int32{{lx, int32(d.TopY), lz}}, nil, false, 0, 0)
			g.entering = true
		}
	}
}

// learnLadderRIDs reads the block types of the ladder column and marks them
// as never-mine, so the ladder is never touched, wherever it stands. A type
// that also makes up the mine itself (many blocks) is not learned.
func (s *Session) learnLadderRIDs() {
	g := &s.grade
	d := g.def
	air, ok := s.world.Air()
	if !ok {
		return
	}
	cand := map[uint32]bool{}
	for y := d.BottomY - 1; y <= d.TopY+1; y++ {
		for _, r := range d.ladderRects() {
			for x := r[0]; x <= r[1]; x++ {
				for z := r[2]; z <= r[3]; z++ {
					if id, has := s.world.Block(x, int32(y), z); has && !isAirID(id, air) {
						cand[id] = true
					}
				}
			}
		}
	}
	if len(cand) == 0 {
		return
	}
	x0, x1, z0, z1 := d.bounds()
	count := map[uint32]int{}
	for y := d.BottomY - 1; y <= d.TopY+1; y++ {
		for x := x0; x <= x1; x++ {
			for z := z0; z <= z1; z++ {
				if d.onLadderXZ(x, z) {
					continue
				}
				if id, has := s.world.Block(x, int32(y), z); has && cand[id] {
					count[id]++
				}
			}
		}
	}
	for id := range cand {
		if count[id] > 30 {
			log.Printf("[grade] ladder column holds block type %d which is also part of the mine - not skipping it", id)
			continue
		}
		g.ladderRID[id] = true
		s.mine.skipRID[id] = true
		log.Printf("[grade] ladder block type %d will never be mined", id)
	}
}

// slabCounts counts the blocks of one horizontal layer (ladder column excluded).
func (s *Session) slabCounts(d MineDef, y int32) (solid, air, unknown int) {
	a, ok := s.world.Air()
	x0, x1, z0, z1 := d.bounds()
	for x := x0; x <= x1; x++ {
		for z := z0; z <= z1; z++ {
			if d.onLadderXZ(x, z) {
				continue
			}
			id, has := s.world.Block(x, y, z)
			switch {
			case !ok || !has:
				unknown++
			case isAirID(id, a):
				air++
			case s.isIgnoredBlock(x, y, z, id):
				// bedrock etc.: not part of the count
			default:
				solid++
			}
		}
	}
	return
}

// mineStats totals all layers. total is the number of blocks the mine should have.
func (s *Session) mineStats(d MineDef, off int) (solid, air, unknown, total int) {
	for sy := d.TopY + off; sy >= d.BottomY+off; sy-- {
		a, b, c := s.slabCounts(d, int32(sy))
		solid += a
		air += b
		unknown += c
	}
	total = d.cellsPerLayer() * d.layers()
	return
}

// slabRemaining lists the minable blocks still in a layer.
func (s *Session) slabRemaining(d MineDef, y int32) [][3]int32 {
	m := &s.mine
	a, ok := s.world.Air()
	if !ok {
		return nil
	}
	x0, x1, z0, z1 := d.bounds()
	var out [][3]int32
	for x := x0; x <= x1; x++ {
		for z := z0; z <= z1; z++ {
			if d.onLadderXZ(x, z) {
				continue
			}
			id, has := s.world.Block(x, y, z)
			if !has || isAirID(id, a) {
				continue
			}
			bp := [3]int32{x, y, z}
			if s.isIgnoredBlock(x, y, z, id) || m.blacklist[bp] {
				continue
			}
			out = append(out, bp)
		}
	}
	return out
}

func (s *Session) gradeEnableMiner() {
	m := &s.mine
	m.on = true
	m.abort = false
	m.hasTarget = false
	m.hasLast = false
	m.tpWait = false
	m.warned = false
	m.blacklist = map[[3]int32]bool{}
	m.skipRID = map[uint32]bool{16706: true}
	for id := range s.grade.ladderRID {
		m.skipRID[id] = true
	}
	m.noStand = map[[3]int32]int{}
	m.timeouts = map[uint32]int{}
	m.lastReq = m.tick
	s.requestNearbySubChunks(s.pos)
}

func (s *Session) gradeDisableMiner() {
	m := &s.mine
	if m.on {
		m.on = false
		if m.hasTarget {
			m.abort = true
		}
	}
}

// ---- mining ----

func (s *Session) gradeMiningTick(p *packet.PlayerAuthInput) {
	g := &s.grade
	m := &s.mine

	if g.ms.stage != 0 { // menu action in progress: the miner waits (not while it is only looking for the book)
		s.menuSellTick(p)
		if g.ms.stage != menuStageFind {
			return
		}
	}
	if g.tick%20 == 0 {
		if !s.gradeWorldWatch() {
			return
		}
		s.gradeServices()
		if g.phase != gpMining || g.ms.stage != 0 {
			return
		}
	}

	if g.entering {
		s.navStep(p)
		n := &g.nav
		if n.done || n.failed || !n.active {
			n.done, n.failed = false, false
			g.entering = false
			s.navCancel()
			s.gradeEnableMiner()
		}
		return
	}

	if g.hasForce && !s.blockSolid(g.force) {
		g.hasForce = false
		g.forceWait = 0
	}

	if m.hasTarget {
		g.idle = 0
		if g.nav.active && !g.hasForce {
			s.navCancel() // a block came into reach: mine it instead of walking on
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

	g.idle++
	if g.idle < 2 { // the miner runs right after us: one tick is enough to see if it found something
		return
	}
	g.idle = 0
	s.gradePlan()
}

// underFeet: is this block (part of) what the player is standing on?
func underFeet(b [3]int32, feet [3]float64) bool {
	return float64(b[1])+1 <= feet[1]+0.2 &&
		float64(b[0])+1 > feet[0]-0.35 && float64(b[0]) < feet[0]+0.35 &&
		float64(b[2])+1 > feet[2]-0.35 && float64(b[2]) < feet[2]+0.35
}

// gradePlan runs when nothing is in reach: finish the layer, or walk to a
// spot from which the next block can be mined.
func (s *Session) gradePlan() {
	g := &s.grade
	m := &s.mine
	if g.roam {
		s.roamPlan()
		return
	}
	air, ok := s.world.Air()
	if !ok {
		return
	}
	s.learnWalkThrough()
	rem := s.slabRemaining(g.def, g.slabY)
	if len(rem) == 0 {
		s.gradeLayerDone()
		return
	}
	if s.gradeStepOffLadder() { // never mine standing on the ladder
		return
	}

	feet := s.feetPos()

	eye := [3]float64{float64(s.pos[0]), float64(s.pos[1]), float64(s.pos[2])}
	var others [][3]int32
	for _, b := range rem {
		if !underFeet(b, feet) {
			others = append(others, b)
		}
	}
	if len(others) == 0 {
		// only the block under our feet is left: mine it (we drop one layer)
		g.allowFloor = true
		return
	}
	g.allowFloor = false

	// Only walk when NOTHING is in reach. If blocks are in reach but the
	// miner can't hit them (no line of sight), skip the nearest one after a
	// while instead of walking away.
	reachN, nearest, nearD := 0, [3]int32{}, 1e9
	for _, b := range others {
		if d := dist(eye, center(b)); d <= m.reach {
			reachN++
			if d < nearD {
				nearD, nearest = d, b
			}
		}
	}
	if reachN > 0 {
		g.reachStuck++
		if g.reachStuck >= 8 {
			g.reachStuck = 0
			m.blacklist[nearest] = true
			g.skipped++
			log.Printf("[grade] block %v is in reach but can't be hit - skipping it", nearest)
		}
		return
	}
	g.reachStuck = 0

	ref := eye
	if m.hasLast {
		ref = center(m.last) // keep going from the last mined block
	}
	sort.Slice(others, func(i, j int) bool {
		return dist(ref, center(others[i])) < dist(ref, center(others[j]))
	})
	t := others[0]
	tc := center(t)

	start := s.cellOfFeet()
	x0, x1, z0, z1 := g.def.bounds()
	env := &planEnv{s: s, air: air, def: &g.def, allowBreak: true}
	env.lo = [3]int32{minI32(x0, start[0]) - 3, int32(g.def.BottomY+g.off) - 4, minI32(z0, start[2]) - 3}
	env.hi = [3]int32{maxI32(x1, start[0]) + 3, int32(g.def.TopY+g.off) + 8, maxI32(z1, start[2]) + 3}

	reach := m.reach - 0.7
	failed := g.fail[t] > 0
	goal := func(c [3]int32) bool {
		if failed && c == start {
			return false
		}
		if c[0] == t[0] && c[2] == t[2] {
			return false // never stand on the target
		}
		e := [3]float64{float64(c[0]) + 0.5, float64(c[1]) + eyeHeight, float64(c[2]) + 0.5}
		return dist(e, tc) <= reach
	}
	h := func(c [3]int32) float64 {
		e := [3]float64{float64(c[0]) + 0.5, float64(c[1]) + 0.5, float64(c[2]) + 0.5}
		v := dist(e, tc) - reach
		if v < 0 {
			return 0
		}
		return v
	}

	g.fail[t]++

	// Don't walk just far enough to reach ONE block (that means a tiny step
	// after every few blocks). Walk to the standing spot near the target from
	// which the most remaining blocks are in reach, so the miner can then mine
	// continuously.
	var path [][3]int32
	var br map[int][][3]int32
	found := false
	if !failed {
		for _, spot := range s.gradeBestSpots(env, others, t, start, feet) {
			spot := spot
			p2, b2, ok2 := env.search(start, func(c [3]int32) bool { return c == spot }, func(c [3]int32) float64 {
				return dist([3]float64{float64(c[0]), float64(c[1]), float64(c[2])}, [3]float64{float64(spot[0]), float64(spot[1]), float64(spot[2])})
			}, 6000)
			if ok2 {
				path, br, found = p2, b2, true
				break
			}
		}
	}
	if !found {
		path, br, found = env.search(start, goal, h, 15000)
	}
	if !found {
		g.noPath++
		if g.noPath == 1 {
			s.debugNav(start)
		}
		if g.noPath >= 4 {
			s.gradeFail("Stuck: I can't find a way from here to the mine blocks. Check the console for the surroundings and tell me what is around you.")
			return
		}
		m.blacklist[t] = true
		g.skipped++
		log.Printf("[grade] no path to block %v - skipping it", t)
		return
	}
	g.noPath = 0
	if g.fail[t] >= 6 {
		m.blacklist[t] = true
		g.skipped++
		log.Printf("[grade] could not mine block %v after several tries - skipping it", t)
	}
	if len(path) == 0 {
		return
	}
	s.navBegin(path, br, false, 0, 0)
}

// gradeBestSpots lists standing cells (on top of the current layer, near the
// target block) ordered by how many remaining blocks they have in reach, best
// first. Only cells that need no digging are offered.
func (s *Session) gradeBestSpots(env *planEnv, others [][3]int32, t, start [3]int32, feet [3]float64) [][3]int32 {
	g := &s.grade
	m := &s.mine
	standY := g.slabY + 1
	reach := m.reach - 0.3
	type spot struct {
		c     [3]int32
		score float64
	}
	var spots []spot
	const radius = 6
	for x := t[0] - radius; x <= t[0]+radius; x++ {
		for z := t[2] - radius; z <= t[2]+radius; z++ {
			if g.def.onLadderXZ(x, z) {
				continue
			}
			ok, brk := env.standable(x, standY, z)
			if !ok || len(brk) > 0 {
				continue
			}
			eye := [3]float64{float64(x) + 0.5, float64(standY) + eyeHeight, float64(z) + 0.5}
			n := 0
			for _, b := range others {
				if b[0] == x && b[2] == z {
					continue // that is the block we would stand on
				}
				if dist(eye, center(b)) <= reach {
					n++
				}
			}
			if n == 0 {
				continue
			}
			walk := math.Hypot(float64(x)+0.5-feet[0], float64(z)+0.5-feet[2])
			spots = append(spots, spot{[3]int32{x, standY, z}, float64(n) - 0.25*walk})
		}
	}
	sort.Slice(spots, func(i, j int) bool { return spots[i].score > spots[j].score })
	if len(spots) > 4 {
		spots = spots[:4]
	}
	out := make([][3]int32, len(spots))
	for i, sp := range spots {
		out[i] = sp.c
	}
	return out
}

func minI32(a, b int32) int32 {
	if a < b {
		return a
	}
	return b
}

func maxI32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

func (s *Session) gradeLayerDone() {
	g := &s.grade
	m := &s.mine
	g.resetView() // the next layer: first the block under us again
	g.layersDone++
	layers := g.def.layers()
	solid, air, _, total := s.mineStats(g.def, g.off)
	pct := 0
	if total > 0 {
		pct = air * 100 / total
	}
	if pct > 100 {
		pct = 100
	}
	_ = solid
	s.NotifyText(fmt.Sprintf("§b§lLayer %d/%d §r§8» §a%d%% mined", g.layersDone, layers, pct))

	g.slabY--
	g.allowFloor = false
	g.fail = map[[3]int32]int{}
	m.blacklist = map[[3]int32]bool{}
	if g.slabY < int32(g.def.BottomY+g.off) {
		msg := "The whole mine is mined!"
		if g.skipped > 0 {
			msg += fmt.Sprintf(" (%d blocks could not be reached/broken)", g.skipped)
		}
		s.gradeStop(true, msg)
	}
}

// ---- autosell / repair ----

func (s *Session) invUsed() int {
	n := 0
	for i := 0; i < 36; i++ {
		st := s.inv.slots[i].Stack
		if st.ItemType.NetworkID != 0 && st.Count > 0 {
			n++
		}
	}
	return n
}

func (s *Session) itemName(it protocol.ItemInstance) string {
	if it.Stack.ItemType.NetworkID == 0 {
		return ""
	}
	name := strings.ToLower(s.itemNames[it.Stack.ItemType.NetworkID])
	if disp, ok := it.Stack.NBTData["display"].(map[string]interface{}); ok {
		if n, ok := disp["Name"].(string); ok {
			name += " " + strings.ToLower(stripColors(n))
		}
	}
	return name
}

// invSlotOffset maps a container to its first slot in the 36-slot player
// inventory (0-8 hotbar, 9-35 main inventory).
func invSlotOffset(containerID byte) int {
	if containerID == protocol.ContainerInventory {
		return 9
	}
	return 0
}

// selectHotbar makes the player hold the given hotbar slot.
func (s *Session) selectHotbar(slot int) {
	if slot < 0 || slot > 8 {
		return
	}
	mp := &packet.MobEquipment{
		EntityRuntimeID: s.RuntimeID,
		NewItem:         s.inv.slots[slot],
		InventorySlot:   byte(slot),
		HotBarSlot:      byte(slot),
		WindowID:        0,
	}
	_ = s.Client.WritePacket(mp)
	s.WriteServer(mp)
	s.inv.held = slot
}

var maxDurability = map[string]int{
	"wooden": 59, "stone": 131, "golden": 32, "iron": 250, "copper": 190,
	"diamond": 1561, "netherite": 2031,
}

func (s *Session) gradeServices() {
	g := &s.grade
	now := time.Now()

	if s.gradeCheckReset(now) { // the mine was reset: start again from the first layer
		return
	}
	s.gradeEquipment()
	s.gradeSweep(now)
	s.sellReportTick(now)
	if g.autosell && g.ms.stage == 0 && !g.entering && now.After(g.nextSell) {
		if s.invUsed() >= g.sellAt {
			s.sellSnapshotNow()
			if g.sellMode == "menu" {
				s.menuSellStart()
			} else {
				g.nextSell = now.Add(10 * time.Second)
				s.sendCommand("/sell")
			}
		}
	}

	if g.repair && g.repairFails < 2 && now.After(g.nextRepairCheck) {
		g.nextRepairCheck = now.Add(2 * time.Second)
		g.lowReads++ // undone below unless this reading is low
		if slot := s.findPickaxe(); slot >= 0 {
			g.pickSlot = slot
			if d, ok := s.durability(slot); ok && d.pct <= g.repairAt {
				// a repair needs 3 low readings in a row (6 s), so one odd number does nothing
				if g.lowReads >= 3 {
					g.lowReads = 0
					log.Printf("[grade] repair: damage %d of %d = %d%%", d.dmg, d.max, d.pct)
					s.gradeStartRepair(d.pct)
				}
			} else {
				g.lowReads = 0
			}
		} else {
			g.lowReads = 0
		}
	}
}

func (s *Session) gradeStartRepair(pct int) {
	g := &s.grade
	log.Printf("[grade] pickaxe at %d%% (limit %d%%): repairing", pct, g.repairAt)
	s.gradeDisableMiner()
	s.navCancel()
	g.phase = gpRepairSpawn
	g.phaseStart = time.Now()
	s.sendCommand("/spawn")
}

func (s *Session) repairAbort(msg string) {
	g := &s.grade
	s.Err(msg)
	g.awaitForm = false
	g.repairFails++
	s.navCancel()
	s.gradeTravel()
}

func (s *Session) repairFinish() {
	g := &s.grade
	g.awaitForm = false
	pct, ok := s.durabilityPct(g.pickSlot)
	if ok && pct <= g.repairAt && !s.inv.stamp[g.pickSlot].After(g.formAt) {
		// The server never sent the pickaxe again, so this is the OLD reading.
		s.invMarkRepaired(g.pickSlot)
		g.repairFails = 0
		s.Good("Pickaxe repaired")
	} else if ok && pct <= g.repairAt {
		g.repairFails++
		s.Err(fmt.Sprintf("The pickaxe is still at %d%% durability - the repair may not have worked.", pct))
	} else {
		g.repairFails = 0
		if ok {
			s.Good(fmt.Sprintf("Pickaxe repaired (%d%%)", pct))
		}
	}
	s.gradeTravel()
}

func (s *Session) gradeRepairTick(p *packet.PlayerAuthInput) {
	g := &s.grade
	switch g.phase {
	case gpRepairSpawn:
		if atSpawn(s.feetPos()) {
			s.navToPoint(repairStand[0], repairStand[1], repairStand[2])
			g.phase = gpRepairWalk
			g.phaseStart = time.Now()
			return
		}
		if time.Since(g.phaseStart) > 15*time.Second {
			s.repairAbort("Could not reach spawn for the repair.")
		}

	case gpRepairWalk:
		s.navStep(p)
		n := &g.nav
		if n.failed {
			n.failed = false
			s.repairAbort("Could not walk to the repair man.")
			return
		}
		if n.done {
			n.done = false
			s.selectHotbar(g.pickSlot) // hold the pickaxe
			g.phase = gpRepairTalk
			g.phaseStart = time.Now()
			g.talkTries = 0
			g.nextTalk = time.Now().Add(600 * time.Millisecond)
			g.awaitForm, g.formHandled = true, false
		}

	case gpRepairTalk:
		// face the NPC while we talk to it
		eye := [3]float64{float64(p.Position[0]), float64(p.Position[1]), float64(p.Position[2])}
		yaw, pitch := aimAt(eye, [3]float64{repairNPC[0], repairNPC[1] + 1.0, repairNPC[2]})
		p.Yaw, p.Pitch, p.HeadYaw = yaw, pitch, yaw

		if g.formHandled {
			if time.Since(g.formAt) > 2*time.Second {
				s.repairFinish()
			}
			return
		}
		if time.Now().After(g.nextTalk) {
			if g.talkTries >= 4 {
				s.repairAbort("The repair man did not open a dialogue.")
				return
			}
			attack := g.talkTries%2 == 1 // alternate right-click / hit
			if !s.repairInteract(attack) {
				s.repairAbort("Repair man NPC not found nearby (is it loaded? try /.npcs).")
				return
			}
			g.talkTries++
			g.nextTalk = time.Now().Add(2 * time.Second)
		}
	}
}

// findEntityNear returns the entity closest to (x, z) within r blocks.
func (s *Session) findEntityNear(x, z, r float64) (uint64, bool) {
	best, bestD, found := uint64(0), r, false
	for id, e := range s.ents {
		if id == s.RuntimeID {
			continue
		}
		d := math.Hypot(float64(e.pos[0])-x, float64(e.pos[2])-z)
		if d <= bestD {
			best, bestD, found = id, d, true
		}
	}
	return best, found
}

// repairInteract clicks (or hits) the repair man while holding the pickaxe.
func (s *Session) repairInteract(attack bool) bool {
	g := &s.grade
	id, ok := s.findEntityNear(repairNPC[0], repairNPC[2], 1.6)
	if !ok {
		return false
	}
	act := int32(protocol.UseItemOnEntityActionInteract)
	if attack {
		act = int32(protocol.UseItemOnEntityActionAttack)
	}
	s.swingArm()
	s.WriteServer(&packet.InventoryTransaction{
		TransactionData: &protocol.UseItemOnEntityTransactionData{
			TargetEntityRuntimeID: id,
			ActionType:            act,
			HotBarSlot:            int32(g.pickSlot),
			HeldItem:              s.inv.slots[g.pickSlot],
			Position:              mgl32.Vec3{s.pos[0], s.pos[1], s.pos[2]},
			ClickedPosition:       mgl32.Vec3{},
		},
	})
	log.Printf("[grade] repair: clicked NPC id=%d attack=%v try=%d", id, attack, g.talkTries+1)
	return true
}

// repairFormResponse picks the "Yes" answer of a dialogue form.
func repairFormResponse(data []byte) ([]byte, bool) {
	var f map[string]interface{}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, false
	}
	str := func(v interface{}) string {
		s, _ := v.(string)
		return strings.ToLower(strings.TrimSpace(stripColors(s)))
	}
	t, _ := f["type"].(string)
	switch t {
	case "modal":
		b1, b2 := str(f["button1"]), str(f["button2"])
		if looksYes(b1) || !looksYes(b2) {
			return []byte("true"), true
		}
		return []byte("false"), true
	case "form":
		buttons, _ := f["buttons"].([]interface{})
		for i, b := range buttons {
			bm, _ := b.(map[string]interface{})
			if looksYes(str(bm["text"])) {
				return []byte(strconv.Itoa(i)), true
			}
		}
	}
	return nil, false
}

func looksYes(t string) bool {
	if t == "ok" {
		return true
	}
	for _, w := range []string{"yes", "confirm", "accept", "repair", "proceed", "agree"} {
		if strings.Contains(t, w) {
			return true
		}
	}
	return false
}

// ---- server -> client: inventory, entities, dialogue ----

type entInfo struct {
	pos  mgl32.Vec3
	kind string
	uniq int64
}

func gradeServerHook(s *Session, pk packet.Packet) packet.Packet {
	switch p := pk.(type) {
	case *packet.InventoryContent:
		if p.WindowID == 0 {
			s.mu.Lock()
			// The server may send the hotbar and the main inventory as
			// separate containers: the main inventory's 27 slots are
			// inventory slots 9..35, not 0..26.
			off := invSlotOffset(p.Container.ContainerID)
			for i, it := range p.Content {
				s.invSet(off+i, it)
			}
			s.mu.Unlock()
		}

	case *packet.InventorySlot:
		if p.WindowID == 0 {
			off := 0
			if c, ok := p.Container.Value(); ok {
				off = invSlotOffset(c.ContainerID)
			}
			if slot := off + int(p.Slot); slot < 36 {
				s.mu.Lock()
				s.invSet(slot, p.NewItem)
				s.mu.Unlock()
			}
		}

	case *packet.MobEquipment:
		if p.EntityRuntimeID == s.RuntimeID {
			s.mu.Lock()
			s.inv.held = int(p.HotBarSlot)
			s.mu.Unlock()
		}

	case *packet.ItemStackResponse:
		s.mu.Lock()
		s.applyStackResponses(p)
		s.mu.Unlock()

	case *packet.AddActor:
		s.mu.Lock()
		s.ents[p.EntityRuntimeID] = &entInfo{pos: p.Position, kind: p.EntityType, uniq: p.EntityUniqueID}
		s.mu.Unlock()

	case *packet.AddPlayer:
		s.mu.Lock()
		s.ents[p.EntityRuntimeID] = &entInfo{pos: p.Position, kind: "player:" + p.Username, uniq: p.AbilityData.EntityUniqueID}
		s.mu.Unlock()

	case *packet.RemoveActor:
		s.mu.Lock()
		for id, e := range s.ents {
			if e.uniq == p.EntityUniqueID || id == uint64(p.EntityUniqueID) {
				delete(s.ents, id)
			}
		}
		s.mu.Unlock()

	case *packet.MoveActorAbsolute:
		s.mu.Lock()
		if e, ok := s.ents[p.EntityRuntimeID]; ok {
			e.pos = p.Position
		}
		if p.EntityRuntimeID == s.RuntimeID {
			s.grade.nav.hasPos = false
		}
		s.mu.Unlock()

	case *packet.MoveActorDelta:
		s.mu.Lock()
		if e, ok := s.ents[p.EntityRuntimeID]; ok {
			if x, ok := p.PositionX.Value(); ok {
				e.pos[0] = x
			}
			if y, ok := p.PositionY.Value(); ok {
				e.pos[1] = y
			}
			if z, ok := p.PositionZ.Value(); ok {
				e.pos[2] = z
			}
		}
		s.mu.Unlock()

	case *packet.MovePlayer:
		s.mu.Lock()
		if p.EntityRuntimeID == s.RuntimeID {
			s.grade.nav.hasPos = false // the server moved us: re-read our position
			dx, dy, dz := float64(p.Position[0]-s.pos[0]), float64(p.Position[1]-s.pos[1]), float64(p.Position[2]-s.pos[2])
			if s.grade.active && s.pos != [3]float32{} && dx*dx+dy*dy+dz*dz > 25 {
				s.grade.tpAt, s.grade.tpMineTick = time.Now(), s.mine.tick // teleported far away
			}
		} else if e, ok := s.ents[p.EntityRuntimeID]; ok {
			e.pos = p.Position
		}
		s.mu.Unlock()

	case *packet.ModalFormRequest:
		s.mu.Lock()
		g := &s.grade
		if s.menuSellForm(p) {
			s.mu.Unlock()
			return nil // the player never sees the menu
		}
		if g.active && g.awaitForm && g.phase == gpRepairTalk && !g.formHandled {
			resp, ok := repairFormResponse(p.FormData)
			if ok {
				s.WriteServer(&packet.ModalFormResponse{FormID: p.FormID, ResponseData: protocol.Option(resp)})
				g.formHandled = true
				g.formAt = time.Now()
				log.Printf("[grade] repair: answered dialogue with %s", string(resp))
				s.mu.Unlock()
				return nil // the player never sees this dialogue
			}
			g.awaitForm = false
			s.Err("Auto-repair: couldn't find a Yes button in the dialogue (see console).")
			log.Printf("[grade] repair: unknown dialogue form: %s", string(p.FormData))
		}
		s.mu.Unlock()
	}
	return pk
}

// ---- /.npcs : debug list of the entities the proxy has seen ----

func init() {
	Register(Command{
		Name:        ".npcs",
		Description: "List nearby entities (NPC debug)",
		Usage:       [][]Param{{}},
		Run:         runNPCs,
	})
}

func runNPCs(c *Context) {
	type row struct {
		id   uint64
		kind string
		d    float64
		pos  mgl32.Vec3
	}
	c.mu.Lock()
	counts := map[string]int{}
	var rows []row
	for id, e := range c.ents {
		counts[e.kind]++
		d := math.Sqrt(math.Pow(float64(e.pos[0]-c.pos[0]), 2) + math.Pow(float64(e.pos[1]-c.pos[1]), 2) + math.Pow(float64(e.pos[2]-c.pos[2]), 2))
		rows = append(rows, row{id, e.kind, d, e.pos})
	}
	total := len(c.ents)
	c.mu.Unlock()

	sort.Slice(rows, func(i, j int) bool { return rows[i].d < rows[j].d })
	c.Reply(fmt.Sprintf("Entities received from the server: §f%d", total))
	kinds := make([]string, 0, len(counts))
	for k := range counts {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		if strings.HasPrefix(k, "player:") {
			continue
		}
		c.Reply(fmt.Sprintf(" §f%s §7x%d", k, counts[k]))
	}
	for i, r := range rows {
		if i >= 8 {
			break
		}
		c.Reply(fmt.Sprintf("§7%.1fm  §f%s  §7(%.1f %.1f %.1f)", r.d, r.kind, r.pos[0], r.pos[1], r.pos[2]))
		log.Printf("[npcs] %.1fm %s id=%d pos=%.1f,%.1f,%.1f", r.d, r.kind, r.id, r.pos[0], r.pos[1], r.pos[2])
	}
}

// playerIsBreaking reports whether this input from the real client starts or
// continues breaking a block. (The proxy's own mining never goes through the
// client hook, so this only ever sees the player's own actions.)
func playerIsBreaking(p *packet.PlayerAuthInput) bool {
	acts, ok := p.BlockActions.Value()
	if !ok {
		return false
	}
	for _, a := range acts {
		if a.Action == protocol.PlayerActionStartBreak || a.Action == protocol.PlayerActionCrackBreak {
			return true
		}
	}
	return false
}
