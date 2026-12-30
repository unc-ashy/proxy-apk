package modules

import (
	"sync"
	"encoding/json"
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

// PlayerAuthInput.Position is the EYE position (feet + 1.62).
const eyeHeight = 1.62

// mineState is the auto-miner. Works on any profile (own server or Lifeboat).
type mineState struct {
	on        bool
	abort     bool
	hasTarget bool
	target    [3]int32
	targetRID uint32
	face      int32
	tick      int
	startTick int // tick at which StartBreak is sent (a couple of ticks after aiming)
	started   bool
	predicted bool
	rejected  bool // server re-sent the unchanged block after our break attempt
	retries   int
	retryBase int // hold time before the first retry (restored if we give up)
	yaw       float32
	pitch     float32
	predictAt int // default ticks to hold a block before confirming the break
	reach     float64
	mined     int
	blacklist map[[3]int32]bool
	// skipRID holds block types the miner gave up on automatically (the server
	// never let us break them). There is no manual skip command any more.
	skipRID map[uint32]bool
	// noStand remembers (until the given tick) far blocks that had no hover
	// spot, so the flyer doesn't retry the same one forever.
	noStand  map[[3]int32]int
	timeouts map[uint32]int

	unbreakable map[uint32]bool // block types the server says can not be broken (learned, kept for the whole session)
	zeroBreak   map[uint32]int  // how often the server answered "break time: never" for a type
	// breakTicks is learned per block type: every time the server refuses a
	// break we hold that block type longer next time.
	breakTicks  map[uint32]int
	predictTick int
	lastReq     int // last tick we sent SubChunkRequest
	warned      bool
	dimension   int32

	// tele: FlyLB mode — grants MayFly+Flying (already flying, no double-jump)
	// and applies sink/heartbeat on PlayerAuthInput. ON by default.
	tele bool
	// Camera/mining still uses small MovePlayer for aim; fly itself does NOT teleport.
	lastTele int
	tpWait   bool
	tpPos    mgl32.Vec3
	teleTick int
	// FlyLB spoof state
	flySinkOffset float32
	flyBeatCount  int
	flyBeatNext   int
	flyGranted    bool // client currently has our injected fly abilities
	flyAirborne   bool // tracking StartFlying/StopFlying like FlyLB flightState
	flyTarget     [3]float64
	hasFlyTarget  bool
	flyPos        mgl32.Vec3
	hasFlyPos     bool
	// Block-type filter (/.mine block form). When filterOn, only these RIDs.
	filterOn   bool
	filterRIDs map[uint32]bool
	// Labels selected in the form (for display / learning).
	filterLabels map[string]bool
	learnQueue   []string // label IDs waiting for a crosshair RID sample
	// adjacent: after breaking a block, mine the block NEXT to it (ON by default).
	adjacent bool
	hasLast  bool
	last     [3]int32
	// camera: also snap YOUR camera onto the block (OFF by default; experimental, re-sent every
	// tick so the client can't drift away). The head sent to the server and
	// other players always aims at the block either way.
	camera bool
	// Teleports we sent the client to turn its camera. The client answers each
	// with a HandledTeleport flag that the real server never asked for (it would
	// kick us), so the proxy strips that flag again.
	pendingTP   int
	pendingAt   time.Time
	lastAimTick int
	// camMode is how the camera is turned: "reset" (default), "rotation" or
	// "teleport" (teleport got players kicked on Lifeboat).
	camMode string
	// Smooth camera aim (see smoothAim): the yaw/pitch we last forced.
	camYaw, camPitch float32
	camTick          int

	// /.timer: extra input ticks per tick while mining (1 = off)
	timer    float64
	timerAcc float64
}

func newMineState() mineState {
	return mineState{
		timer:        1,
		predictAt:    30, // 1.5s default; auto-raised per block type when the server refuses
		reach:        4.5,
		tele:         true, // auto FlyLB when no block in range
		adjacent:     true,
		camera:       true, // always lock camera (reset mode)
		camMode:      "reset",
		blacklist:    map[[3]int32]bool{},
		skipRID:      map[uint32]bool{16706: true}, // bedrock (user-reported)
		filterRIDs:   map[uint32]bool{},
		filterLabels: map[string]bool{},
		noStand:      map[[3]int32]int{},
		timeouts:     map[uint32]int{},
		breakTicks:   map[uint32]int{},
	}
}

// rawBreakTicks is the hold time without /.timer.
func (m *mineState) rawBreakTicks(rid uint32) int {
	if n, ok := m.breakTicks[rid]; ok && n > 0 {
		return n // exact value announced by the server, or raised after a refusal
	}
	return m.predictAt
}

// breakTicksFor is how many of OUR ticks a block is held for. With /.timer the
// proxy feeds the server extra input ticks, so the same break takes fewer.
func (m *mineState) breakTicksFor(rid uint32) int {
	n := m.rawBreakTicks(rid)
	if m.timer > 1 {
		n = int(math.Ceil(float64(n) / m.timer))
		if n < 1 {
			n = 1
		}
	}
	return n
}

// sendClientCrack shows the vanilla break animation on the local client.
// After fly, the server often skips LevelEvents; without these the cracks vanish.
func (s *Session) sendClientCrackStart(pos [3]int32, holdTicks int) {
	if holdTicks < 1 {
		holdTicks = 1
	}
	data := 65535 / holdTicks
	if data < 1 {
		data = 1
	}
	_ = s.Client.WritePacket(&packet.LevelEvent{
		EventType: levelEventStartBlockCracking,
		Position:  mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5},
		EventData: int32(data),
	})
}

func (s *Session) sendClientCrack(pos [3]int32, age, holdTicks int) {
	if holdTicks < 1 {
		holdTicks = 1
	}
	// Stage 0..9 for the crack overlay
	stage := age * 9 / holdTicks
	if stage > 9 {
		stage = 9
	}
	if stage < 0 {
		stage = 0
	}
	_ = s.Client.WritePacket(&packet.LevelEvent{
		EventType: levelEventBlockCracking,
		Position:  mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5},
		EventData: int32(stage),
	})
}

func (s *Session) sendClientCrackStop(pos [3]int32) {
	_ = s.Client.WritePacket(&packet.LevelEvent{
		EventType: levelEventStopBlockCracking,
		Position:  mgl32.Vec3{float32(pos[0]) + 0.5, float32(pos[1]) + 0.5, float32(pos[2]) + 0.5},
	})
}

// levelEventStartBlockCracking is sent by the server when a break starts.
// EventData = 65535 / (ticks needed to break), so we can read the real
// break time instead of guessing.
const (
	levelEventStartBlockCracking = 3600
	levelEventBlockCracking      = 3601
	levelEventStopBlockCracking  = 3602
)

// onCrackStart is called from the server hook (no locks held by the caller).
func (s *Session) onCrackStart(pos [3]int32, data int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.mine
	if !m.on || !m.hasTarget || m.target != pos {
		return
	}
	if data == 0 && (s.grade.active || s.bm.active) {
		// A break time of "never" = unbreakable (bedrock, a barrier ...). Twice in
		// a row and the whole type is skipped, for the rest of the session.
		if m.zeroBreak == nil {
			m.zeroBreak = map[uint32]int{}
		}
		if m.unbreakable == nil {
			m.unbreakable = map[uint32]bool{}
		}
		m.zeroBreak[m.targetRID]++
		if m.zeroBreak[m.targetRID] >= 2 {
			m.unbreakable[m.targetRID] = true
			log.Printf("[mine] block type %d at %v can not be broken (the server's break time is 'never') - skipping that type", m.targetRID, pos)
			m.blacklist[pos] = true
			s.sendPlayerAction(protocol.PlayerActionAbortBreak, m.target, m.face)
			m.hasTarget = false
		}
		return
	}
	if data <= 0 {
		return
	}
	ticks := 65535/int(data) + 1 // +1 tick safety margin against rounding
	if ticks < 1 {
		ticks = 1
	}
	if ticks > 600 {
		ticks = 600
	}
	if old := m.breakTicks[m.targetRID]; old != ticks {
		log.Printf("[mine] server break time for rid=%d = %d ticks (data=%d)", m.targetRID, ticks, data)
	}
	m.breakTicks[m.targetRID] = ticks
}

// sendAim rotates the REAL client's camera to the current target.
func (s *Session) sendAim(eyePos mgl32.Vec3, yaw, pitch float32) {
	_ = s.Client.WritePacket(&packet.MovePlayer{
		EntityRuntimeID: s.RuntimeID,
		Position:        eyePos,
		Pitch:           pitch,
		Yaw:             yaw,
		HeadYaw:         yaw,
		Mode:            packet.MoveModeRotation, // NOT teleport: teleport makes the client send HandledTeleport and the server kicks
	})
}

func onOff(b bool) string {
	if b {
		return "ON"
	}
	return "OFF"
}

// mineUsage lists the /.mine options with their current values.
func mineUsage(s *Session) []string {
	g := &s.grade
	gr := g.grade
	if gr == "" {
		gr = "none"
	}
	return []string{
		"/.mine on|off  - the auto-miner (now " + onOff(g.active) + ")",
		"/.mine 360 [A-Z]  - mine every block within 5 blocks, only inside the area of your mine (corners + ladder), walk on when nothing is in reach, forever (stop: /.mine off)",
		"/.mine grade <A-Z>  - your mine (now " + gr + ")",
		"/.mine skip  - skip the 3 second \"are you mining right now\" check (now " + onOff(g.skipCheck) + ")",
		fmt.Sprintf("/.mine fov <30-120>  - the miner only aims at and breaks blocks in this view; it turns to the next blocks when none are left in it (now %d)", g.fov),
		"/.mine book <1-9|auto>  - hotbar slot of the menu book if it isn't found by itself",
		"/.mine pickaxe <1-9|auto>  - hotbar slot of the pickaxe if it isn't found by itself",
		"/.mine autosell on|off|command|menu  - sell when the inventory fills (now " + sellStatus(g) + ")",
		fmt.Sprintf("/.mine autosell inventory <1-34>  - slots used that trigger a sale (now %d)", g.sellAt),
		"/.mine autorepair on|off  - repair the pickaxe (now " + onOff(g.repair) + ")",
		fmt.Sprintf("/.mine autorepair durability <10-50>  - repair at this durability (now %d%%)", g.repairAt),
	}
}

// forceCamera snaps the client camera using MoveModeReset only.
func (s *Session) forceCamera(eyePos mgl32.Vec3, yaw, pitch float32) {
	// Always MoveModeReset — rotation/teleport modes are unreliable or kick.
	_ = s.Client.WritePacket(&packet.MovePlayer{
		EntityRuntimeID: s.RuntimeID,
		Position:        eyePos,
		Pitch:           pitch,
		Yaw:             yaw,
		HeadYaw:         yaw,
		Mode:            packet.MoveModeReset,
	})
}

// angleDiff is the smallest absolute difference between two yaw angles.
func angleDiff(a, b float32) float64 {
	d := math.Mod(float64(a-b), 360)
	if d > 180 {
		d -= 360
	} else if d < -180 {
		d += 360
	}
	return math.Abs(d)
}

// aimCamera forces the camera onto yaw/pitch when the client's own reported
// look direction (clientYaw/clientPitch) is more than ~1 degree off.
func (s *Session) aimCamera(eyePos mgl32.Vec3, clientYaw, clientPitch, yaw, pitch float32) {
	m := &s.mine
	// Camera lock is always on (reset mode only).
	if m.tick-m.lastAimTick < 10 {
		return
	}
	if angleDiff(clientYaw, yaw) > 3.0 || math.Abs(float64(clientPitch-pitch)) > 3.0 {
		s.forceCamera(eyePos, yaw, pitch)
		m.lastAimTick = m.tick
	}
}

func init() {
	Register(Command{
		Name:        ".mine",
		Description: "Auto-mine nearest blocks",
		Usage: [][]Param{
			{},
			{Lit("on")},
			{Lit("off")},
			{Lit("360")},
			{Lit("360"), StrArg("A-Z")},
			{Lit("grade"), StrArg("A-Z")},
			{Lit("skip")},
			{Lit("haste"), Lit("client")},
			{Lit("haste"), Lit("server")},
			{Lit("haste"), Lit("off")},
			{Lit("fov"), IntArg("30-120")},
			{Lit("book"), StrArg("1-9|auto")},
			{Lit("pickaxe"), StrArg("1-9|auto")},
			{Lit("autosell"), Lit("on")},
			{Lit("autosell"), Lit("off")},
			{Lit("autosell"), Lit("menu")},
			{Lit("autosell"), Lit("command")},
			{Lit("autosell"), Lit("inventory"), IntArg("1-34")},
			{Lit("autorepair"), Lit("on")},
			{Lit("autorepair"), Lit("off")},
			{Lit("autorepair"), Lit("durability"), IntArg("10-50")},
		},
		Run: runMine,
	})
	RegisterClientHook(mineClientHook)
	RegisterServerHook(mineServerHook)
}

// mineServerHook only logs: if the server moves or corrects the player shortly
// after one of our teleports, it rejected the teleport (rubber-banding), and the
// console says so instead of mining silently stopping.
func mineServerHook(s *Session, pk packet.Packet) packet.Packet {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.mine

	// FlyLB: keep MayFly|Flying when the server pushes ability updates.
	if ab, ok := pk.(*packet.UpdateAbilities); ok {
		s.patchServerAbilities(ab)
		return pk
	}

	if !m.on || m.teleTick == 0 || m.tick-m.teleTick > 100 {
		return pk
	}
	if mp, ok := pk.(*packet.MovePlayer); ok {
		if mp.EntityRuntimeID == s.RuntimeID {
			log.Printf("[mine] SERVER moved you %d ticks after the teleport: mode=%d pos=%.1f,%.1f,%.1f (teleport rejected?)",
				m.tick-m.teleTick, mp.Mode, mp.Position[0], mp.Position[1], mp.Position[2])
		}
	} else if n := fmt.Sprintf("%T", pk); strings.Contains(n, "CorrectPlayerMovePrediction") {
		log.Printf("[mine] SERVER corrected your position %d ticks after the teleport (%s) - teleport rejected", m.tick-m.teleTick, n)
	}
	return pk
}

// SetDimension tells the miner which dimension the player spawned in.
func SetDimension(s *Session, dim int32) {
	s.mu.Lock()
	s.mine.dimension = dim
	s.mu.Unlock()
}

func runMine(c *Context) {
	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch arg {
	case "":
		c.ReplyLines(mineUsage(c.Session))
	case "on":
		if c.grade.active {
			c.Reply("The auto-miner is already running.")
			break
		}
		c.gradeToggle()
	case "360":
		if c.grade.active {
			c.Reply("The auto-miner is already running. Stop it first: /.mine off")
			break
		}
		c.mineRoamStart(c.Args[1:])
	case "off":
		if c.grade.active {
			c.gradeStop(true, "")
			c.Err(fmt.Sprintf("Mine OFF (%d blocks mined)", c.mine.mined))
		} else {
			c.Reply("The auto-miner is not running.")
		}
	case "haste":
		c.mineCmdHaste(c.Args[1:])
	case "grade":
		c.gradeCmdGrade(c.Args[1:])
	case "skip":
		c.gradeCmdSkip(c.Args[1:])
	case "fov":
		c.gradeCmdFov(c.Args[1:])
	case "book", "pickaxe":
		c.gradeCmdPin(arg, c.Args[1:])
	case "autosell":
		c.gradeCmdAutosell(c.Args[1:])
	case "autorepair":
		c.gradeCmdRepair(c.Args[1:])
	default:
		c.ReplyLines(mineUsage(c.Session))
	}
}

func blockAction(action int32, pos [3]int32, face int32) protocol.PlayerBlockAction {
	return protocol.PlayerBlockAction{Action: action, BlockPos: protocol.BlockPos(pos), Face: face}
}

func addBlockActions(p *packet.PlayerAuthInput, acts []protocol.PlayerBlockAction) {
	cur, _ := p.BlockActions.Value()
	p.BlockActions = protocol.Option(append(cur, acts...))
}

// requestNearbySubChunks asks the server for block data around the player.
// Modern servers often only send block data after a SubChunkRequest.
func (s *Session) requestNearbySubChunks(pos [3]float32) {
	if s.Server == nil || !s.world.needsRequests() {
		return
	}
	cx := int32(math.Floor(float64(pos[0]))) >> 4
	cy := int32(math.Floor(float64(pos[1]))) >> 4
	cz := int32(math.Floor(float64(pos[2]))) >> 4

	var offsets []protocol.SubChunkOffset
	// 3x5x3 neighbourhood around the player (enough for mining reach).
	for dx := int8(-1); dx <= 1; dx++ {
		for dy := int8(-2); dy <= 2; dy++ {
			for dz := int8(-1); dz <= 1; dz++ {
				offsets = append(offsets, protocol.SubChunkOffset{dx, dy, dz})
			}
		}
	}
	pk := &packet.SubChunkRequest{
		Dimension: s.mine.dimension,
		Position:  protocol.SubChunkPos{cx, cy, cz},
		Offsets:   offsets,
	}
	s.WriteServer(pk)
	log.Printf("[mine] SubChunkRequest center=(%d,%d,%d) offsets=%d dim=%d", cx, cy, cz, len(offsets), s.mine.dimension)
}

// sendPlayerAction sends a classic PlayerAction to the server (non-auth break path).
func (s *Session) sendPlayerAction(action int32, pos [3]int32, face int32) {
	s.WriteServer(&packet.PlayerAction{
		EntityRuntimeID: s.RuntimeID,
		ActionType:      action,
		BlockPosition:   protocol.BlockPos(pos),
		ResultPosition:  protocol.BlockPos(pos),
		BlockFace:       face,
	})
}

// sendBreakTransaction sends UseItemActionBreakBlock – used by some servers
// instead of (or in addition to) auth-input block actions.
func (s *Session) sendBreakTransaction(pos [3]int32, face int32, rid uint32, playerPos mgl32.Vec3) {
	s.WriteServer(&packet.InventoryTransaction{
		TransactionData: &protocol.UseItemTransactionData{
			ActionType:       protocol.UseItemActionBreakBlock,
			TriggerType:      protocol.TriggerTypePlayerInput,
			BlockPosition:    protocol.BlockPos(pos),
			BlockFace:        face,
			HotBarSlot:       int32(s.inv.held),
			HeldItem:         s.inv.slots[s.inv.held%36],
			Position:         playerPos,
			ClickedPosition:  mgl32.Vec3{0.5, 0.5, 0.5},
			BlockRuntimeID:   rid,
			ClientPrediction: protocol.ClientPredictionSuccess,
		},
	})
}

func mineClientHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.PlayerAuthInput)
	if !ok {
		return pk
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pos = [3]float32{p.Position[0], p.Position[1], p.Position[2]}
	m := &s.mine
	clientYaw, clientPitch := p.Yaw, p.Pitch // what the player's camera really is

	// Swallow the HandledTeleport acknowledgement for teleports WE sent.
	if m.pendingTP > 0 {
		if time.Since(m.pendingAt) > time.Second {
			m.pendingTP = 0
			if m.tpWait {
				m.tpWait = false
				log.Printf("[mine] WARNING: the client never acknowledged the teleport (it may have ignored it)")
			}
		} else if p.InputData.Load(packet.InputFlagHandledTeleport) {
			p.InputData.Unset(packet.InputFlagHandledTeleport)
			m.pendingTP--
			m.tpWait = false
			log.Printf("[mine] client acknowledged the teleport (stripped HandledTeleport), client pos=%.1f,%.1f,%.1f",
				p.Position[0], p.Position[1], p.Position[2])
		} else if m.tpWait {
			p.Position = m.tpPos // client hasn't caught up yet: keep telling the server the new position
		}
	}
	s.pos = [3]float32{p.Position[0], p.Position[1], p.Position[2]}

	// Fly/noclip only while tpfly or mine path-fly. Sink is NOT applied here
	// (teleStep/tpFlyStep apply path-safe flags after moving).
	minePath := m.on && m.tele && !m.hasTarget && !s.tpFlyOn
	if m.flyGranted && !s.tpFlyOn && !minePath {
		s.revokeFlyLB()
	}

	if !m.on {
		if m.abort {
			m.abort = false
			p.InputData.Set(packet.InputFlagPerformBlockActions)
			addBlockActions(p, []protocol.PlayerBlockAction{blockAction(protocol.PlayerActionAbortBreak, m.target, m.face)})
			s.sendPlayerAction(protocol.PlayerActionAbortBreak, m.target, m.face)
			log.Printf("[mine] sent AbortBreak pos=%v", m.target)
		}
		return pk
	}
	if s.grade.active && s.grade.ms.stage != 0 && s.grade.ms.stage != menuStageFind {
		return pk // auto-sell (menu) is holding the book: pause until it is done
	}
	// Learn block RIDs for /.mine block labels from crosshair (look direction).
	if len(m.learnQueue) > 0 {
		s.learnBlockFromLook(p)
	}
	m.tick++

	subs := s.world.subCount()

	// Ask for sub-chunks often while the world is empty, otherwise every ~2s.
	every := 40
	if subs == 0 {
		every = 20
	}
	if m.tick-m.lastReq >= every {
		m.lastReq = m.tick
		s.requestNearbySubChunks(s.pos)
	}
	if subs == 0 && !m.warned && m.tick >= 60 {
		m.warned = true
	}

	// Position IS the eye position.
	eye := [3]float64{float64(p.Position[0]), float64(p.Position[1]), float64(p.Position[2])}

	var actions []protocol.PlayerBlockAction

	// retry restarts the current block with a longer hold time, or gives up on it.
	retry := func(reason string) {
		actions = append(actions, blockAction(protocol.PlayerActionAbortBreak, m.target, m.face))
		s.sendPlayerAction(protocol.PlayerActionAbortBreak, m.target, m.face)
		m.retries++
		if m.retries == 1 {
			m.retryBase = m.rawBreakTicks(m.targetRID)
		}
		if m.retries > 2 {
			// Can't break this block: skip it automatically and move on.
			m.blacklist[m.target] = true
			s.bmNoteGiveUp(m.target, m.targetRID)
			m.timeouts[m.targetRID]++
			m.breakTicks[m.targetRID] = m.retryBase // don't keep the inflated hold time
			// Failures right after a teleport don't count towards skipping the type:
			// the server may just not have accepted the new position yet.
			recentTele := m.teleTick != 0 && m.tick-m.teleTick <= 100
			// The server teleporting us (a mine reset) makes breaks fail for a
			// while too, and the auto-miner must never write off the mine's own
			// block type because of that.
			limit := 3
			if s.grade.active || s.bm.active {
				limit = 12
				if s.grade.tpMineTick != 0 && m.tick-s.grade.tpMineTick <= 400 {
					recentTele = true
				}
			}
			if m.timeouts[m.targetRID] >= limit && !recentTele {
				// Three blocks of this type in a row failed: skip the whole type.
				if !m.skipRID[m.targetRID] {
				}
				m.skipRID[m.targetRID] = true
				log.Printf("[mine] auto-skip block type rid=%d after %d failed blocks", m.targetRID, m.timeouts[m.targetRID])
			}
			log.Printf("[mine] GIVE UP pos=%v rid=%d (%s) - auto-skipped", m.target, m.targetRID, reason)
			m.hasTarget = false
			return
		}
		recentFly := m.teleTick != 0 && m.tick-m.teleTick <= 80
		next := m.rawBreakTicks(m.targetRID)
		if !recentFly {
			next = next*8/5 + 10
			if next > 400 {
				next = 400
			}
			m.breakTicks[m.targetRID] = next
		} else {
			// After fly: keep normal speed, just settle again.
			delete(m.breakTicks, m.targetRID)
			next = m.predictAt
		}
		m.started, m.predicted, m.rejected = false, false, false
		m.startTick = m.tick + 4
		log.Printf("[mine] RETRY #%d pos=%v rid=%d (%s) – holding %d ticks now", m.retries, m.target, m.targetRID, reason, next)
	}

	if m.hasTarget {
		rid, has := s.world.Block(m.target[0], m.target[1], m.target[2])
		age := m.tick - m.startTick
		d := dist(eye, center(m.target))

		switch {
		case has && rid != m.targetRID && !m.rejected:
			s.sendClientCrackStop(m.target)
			m.mined++
			m.timeouts[m.targetRID] = 0
			s.grade.noteBroken(m.target, m.targetRID)
			log.Printf("[mine] BROKE pos=%v oldRid=%d newRid=%d mined=%d age=%d", m.target, m.targetRID, rid, m.mined, age)
			m.last, m.hasLast = m.target, true
			m.hasTarget = false

		case d > m.reach+1.0:
			actions = append(actions, blockAction(protocol.PlayerActionAbortBreak, m.target, m.face))
			s.sendPlayerAction(protocol.PlayerActionAbortBreak, m.target, m.face)
			log.Printf("[mine] abort out-of-reach pos=%v dist=%.2f", m.target, d)
			m.hasTarget = false

		case m.rejected:
			retry("server refused")

		case m.predicted && m.tick-m.predictTick > 30:
			retry("no response")
		}
	}

	if !m.hasTarget {
		pos, rid, face, found := s.findTarget(eye)
		if found {
			// In reach — stop fly and mine.
			if m.flyGranted {
				s.revokeFlyLB()
				log.Printf("[mine] in range – FlyLB OFF, mining")
			}
			m.hasFlyTarget = false
			c := center(pos)
			m.target, m.targetRID, m.face, m.hasTarget = pos, rid, face, true
			m.started, m.predicted, m.rejected, m.retries = false, false, false, 0
			// After fly, wait a bit for the server to accept the new position.
			settle := 2
			if s.bm.active || s.grade.active {
				settle = 0 // mine continuously
			}
			if m.teleTick != 0 && m.tick-m.teleTick <= 40 {
				settle = 6
				// Drop inflated hold times from mid-fly failures.
				delete(m.breakTicks, rid)
			}
			m.startTick = m.tick + settle
			m.lastAimTick = -1000 // snap the camera right away
			m.yaw, m.pitch = aimAt(eye, c)
			log.Printf("[mine] TARGET pos=%v rid=%d face=%d dist=%.2f settle=%d hold=%d",
				pos, rid, face, dist(eye, c), settle, m.breakTicksFor(rid))
		} else if m.tele {
			// Nothing in range — auto-activate FlyLB and move to nearest ore.
			if !m.flyGranted {
				s.grantFlyLB()
				log.Printf("[mine] out of range – FlyLB ON")
			}
			flying := s.teleStep(p, eye)
			if !flying && m.tick%40 == 0 {
				air, airKnown := s.world.Air()
				log.Printf("[mine] no reachable block  eye=%.1f,%.1f,%.1f subs=%d air=%d(known=%v)",
					eye[0], eye[1], eye[2], subs, air, airKnown)
			}
		} else if m.tick%40 == 0 {
			air, airKnown := s.world.Air()
			log.Printf("[mine] no reachable block  eye=%.1f,%.1f,%.1f subs=%d air=%d(known=%v)",
				eye[0], eye[1], eye[2], subs, air, airKnown)
		}
	}

	if m.hasTarget {
		// The player's HEAD (what the server and other players see, and what the
		// break is validated against) always aims at the block. Recomputed every
		// tick so it keeps tracking the block while the player moves.
		m.yaw, m.pitch = aimAt(eye, center(m.target))
		p.Yaw, p.Pitch, p.HeadYaw = m.yaw, m.pitch, m.yaw
		p.InteractPitch, p.InteractYaw = m.pitch, m.yaw

		age := m.tick - m.startTick
		// Also force YOUR camera onto the block, every tick (/.mine camera
		// toggles it). Your own head is not visible in first person, so this
		// is what makes the aim visible to you.
		// Only lock the camera while standing on the ground. In the air the
		// camera reset would put you back to last tick's position every tick,
		// which makes a fall stutter on the spot.
		if p.InputData.Load(packet.InputFlagVerticalCollision) {
			s.smoothAim(p.Position, clientYaw, clientPitch, m.yaw, m.pitch)
		}
		if age >= 0 {
			// Swing the pickaxe while breaking (other players see it too).
			if !m.predicted && age%4 == 0 {
				s.swingArm()
			}
			if !m.started {
				hold := m.breakTicksFor(m.targetRID)
				actions = append(actions,
					blockAction(protocol.PlayerActionStartBreak, m.target, m.face),
					blockAction(protocol.PlayerActionCrackBreak, m.target, m.face),
				)
				s.sendPlayerAction(protocol.PlayerActionStartBreak, m.target, m.face)
				s.sendClientCrackStart(m.target, hold)
				s.sendClientCrack(m.target, 0, hold)
				m.started = true
				log.Printf("[mine] StartBreak pos=%v face=%d rid=%d hold=%d", m.target, m.face, m.targetRID, hold)
			} else if !m.predicted {
				hold := m.breakTicksFor(m.targetRID)
				actions = append(actions,
					blockAction(protocol.PlayerActionContinueDestroyBlock, m.target, m.face),
					blockAction(protocol.PlayerActionCrackBreak, m.target, m.face),
				)
				// Keep cracks visible on the client every tick after fly (server may not echo).
				s.sendClientCrack(m.target, age, hold)
				if age%3 == 0 {
					s.sendPlayerAction(protocol.PlayerActionCrackBreak, m.target, m.face)
				}
			}
			if !m.predicted && age >= m.breakTicksFor(m.targetRID) {
				actions = append(actions, blockAction(protocol.PlayerActionPredictDestroyBlock, m.target, m.face))
				s.sendPlayerAction(protocol.PlayerActionStopBreak, m.target, m.face)
				s.sendPlayerAction(protocol.PlayerActionPredictDestroyBlock, m.target, m.face)
				s.sendBreakTransaction(m.target, m.face, m.targetRID, p.Position)
				m.predicted = true
				m.predictTick = m.tick
				// Hide the server round-trip: remove the block on the client now.
				// If the server refuses, it re-sends the real block anyway.
				if air, known := s.world.Air(); known {
					_ = s.Client.WritePacket(&packet.UpdateBlock{
						Position:          protocol.BlockPos(m.target),
						NewBlockRuntimeID: air,
						Flags:             3, // neighbours | network
						Layer:             0,
					})
					// /.baritonemine: carry on with the next block right away
					// instead of waiting for the server's answer. If the server
					// refuses, it re-sends the block and the vein is found again.
					if s.bm.active || s.grade.active {
						s.world.setBlock(m.target[0], m.target[1], m.target[2], air)
					}
				}
				log.Printf("[mine] PredictDestroy+StopBreak+BreakTx pos=%v age=%d rid=%d", m.target, age, m.targetRID)
			}
		}
	}

	if len(actions) > 0 {
		p.InputData.Set(packet.InputFlagPerformBlockActions)
		addBlockActions(p, actions)
	}
	return pk
}

// findTarget picks a block to break in priority order:
//  1. block at HEAD (eye cell) if solid & wanted — player stuck inside
//  2. block at LEGS/feet cell if solid & wanted
//  3. blocks AROUND (nearest), never the floor under feet while standing on it
//
// When path-flying, only returns a target once in reach so fly can turn off.
func (s *Session) findTarget(eye [3]float64) (pos [3]int32, rid uint32, face int32, found bool) {
	if s.bm.active {
		return s.bmFindTarget(eye)
	}
	if s.grade.active && !s.grade.roam {
		return s.gradeFindTarget(eye)
	}
	m := &s.mine
	if s.world.subCount() == 0 {
		return
	}
	air, airKnown := s.world.Air()
	if !airKnown {
		return
	}

	feetY := eye[1] - eyeHeight
	headPos := [3]int32{int32(math.Floor(eye[0])), int32(math.Floor(eye[1])), int32(math.Floor(eye[2]))}
	// (+0.001: the eye height is a float32 minus 1.62, so feet that stand on a
	// block can come out as 6.9999999 - that must still be the cell above the
	// block, not the block itself)
	legsPos := [3]int32{int32(math.Floor(eye[0])), int32(math.Floor(feetY + 0.001)), int32(math.Floor(eye[2]))}
	// Block the player is standing on (one below feet).
	floorPos := [3]int32{legsPos[0], legsPos[1] - 1, legsPos[2]}

	accept := func(bp [3]int32, allowInside bool) bool {
		id, has := s.world.Block(bp[0], bp[1], bp[2])
		if !has || isAirID(id, air) || m.skipRID[id] {
			return false
		}
		if s.isIgnoredBlock(bp[0], bp[1], bp[2], id) || !s.wantsBlock(id) {
			return false
		}
		if m.blacklist[bp] {
			return false
		}
		d := dist(eye, center(bp))
		if d > m.reach+0.35 {
			return false
		}
		if allowInside || d < 1.6 {
			pos, rid = bp, id
			face = faceFor(eye[0]-center(bp)[0], eye[1]-center(bp)[1], eye[2]-center(bp)[2])
			found = true
			return true
		}
		if f, ok := s.visibleFace(eye, bp, air); ok {
			pos, rid, face, found = bp, id, f, true
			return true
		}
		return false
	}
	// 0) /.mine 360: the block under our feet first (we drop in), then the ones near us
	if s.grade.roam && s.grade.active && !s.grade.dugIn {
		if p, id, f, ok := s.digUnder(eye, air, floorPos); ok {
			return p, id, f, true
		}
	}
	// 1) HEAD cell
	if accept(headPos, true) {
		log.Printf("[mine] priority HEAD pos=%v rid=%d", pos, rid)
		return
	}
	// 2) LEGS cell (body inside solid)
	if accept(legsPos, true) {
		log.Printf("[mine] priority LEGS pos=%v rid=%d", pos, rid)
		return
	}

	// 3) Around — nearest, skip floor under feet while standing on it
	bx, by, bz := headPos[0], headPos[1], headPos[2]
	r := int32(math.Ceil(m.reach))
	type cand struct {
		pos [3]int32
		rid uint32
		d   float64
	}
	var cands []cand
	for x := bx - r; x <= bx+r; x++ {
		for y := by - r; y <= by+r; y++ {
			for z := bz - r; z <= bz+r; z++ {
				bp := [3]int32{x, y, z}
				if bp == headPos || bp == legsPos {
					continue
				}
				id, has := s.world.Block(x, y, z)
				if !has || isAirID(id, air) || m.skipRID[id] {
					continue
				}
				if s.isIgnoredBlock(x, y, z, id) || !s.wantsBlock(id) {
					continue
				}
				if m.blacklist[bp] {
					continue
				}
				// Do NOT mine the floor under the player (standing support).
				if bp == floorPos {
					continue
				}
				if float64(y)+1 <= feetY+0.2 &&
					float64(x)+1 > eye[0]-0.35 && float64(x) < eye[0]+0.35 &&
					float64(z)+1 > eye[2]-0.35 && float64(z) < eye[2]+0.35 {
					continue
				}
				d := dist(eye, center(bp))
				if d > m.reach {
					continue
				}
				cands = append(cands, cand{bp, id, d})
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].d < cands[j].d })
	if s.fovOn() { // only the blocks in view (the view turns when none can be hit)
		keep := s.fovSelect(eye, air, len(cands), func(i int) [3]int32 { return cands[i].pos })
		in := make([]cand, 0, len(keep))
		for _, i := range keep {
			in = append(in, cands[i])
		}
		cands = in
	}
	if m.adjacent && m.hasLast {
		for _, c := range cands {
			if abs32(c.pos[0]-m.last[0])+abs32(c.pos[1]-m.last[1])+abs32(c.pos[2]-m.last[2]) != 1 {
				continue
			}
			if f, ok := s.visibleFace(eye, c.pos, air); ok {
				return c.pos, c.rid, f, true
			}
		}
	}
	for _, c := range cands {
		if f, ok := s.visibleFace(eye, c.pos, air); ok {
			return c.pos, c.rid, f, true
		}
	}
	// Last resort: overlapping neighbours without LOS (phased inside walls).
	for _, c := range cands {
		if c.d < 1.8 {
			f := faceFor(eye[0]-center(c.pos)[0], eye[1]-center(c.pos)[1], eye[2]-center(c.pos)[2])
			return c.pos, c.rid, f, true
		}
	}
	return
}

// isIgnoredBlock skips bedrock (and similar unbreakable floor/ceiling layers).
// Overworld: Y <= -60. Nether: Y <= 0 or Y >= 127. Always skip known skipRIDs.
func (s *Session) isIgnoredBlock(x, y, z int32, rid uint32) bool {
	m := &s.mine
	// /.mine 360 only works inside the area of its mine: everything outside is
	// "unbreakable" for it (never targeted, never dug through)
	if s.grade.roam && s.grade.hasDef && !s.inRoamArea(x, y, z) {
		return true
	}
	// Hardcoded bedrock runtime ID reported by the server on this network.
	if rid == 16706 {
		return true
	}
	if m.skipRID[rid] || m.unbreakable[rid] {
		return true
	}
	switch m.dimension {
	case 1: // nether
		if y <= 0 || y >= 127 {
			return true
		}
	default: // overworld / end — bottom bedrock layer in 1.18+
		if y <= -60 {
			return true
		}
	}
	return false
}

// wantsBlock is true if the miner is allowed to target this runtime ID.
// Filter only applies after at least one RID has been learned from the form.
func (s *Session) wantsBlock(rid uint32) bool {
	if s.grade.active {
		return true // the grade miner mines everything in its layer
	}
	m := &s.mine
	if len(m.filterRIDs) == 0 {
		return true // no active filter → any non-ignored block
	}
	return m.filterRIDs[rid]
}

// teleStep flies toward the nearest minable block using a stable path position.
// No MovePlayer teleports. No Y-sink while pathing (that caused vertical glitches).
func (s *Session) teleStep(p *packet.PlayerAuthInput, eye [3]float64) bool {
	m := &s.mine
	const flySpeed = 0.55

	air, airKnown := s.world.Air()
	if !airKnown || s.world.subCount() == 0 {
		return false
	}
	if !m.flyGranted {
		s.grantFlyLB()
		m.flyPos = p.Position
		m.hasFlyPos = true
	}
	if !m.hasFlyPos {
		m.flyPos = p.Position
		m.hasFlyPos = true
	}
	// Authoritative eye — ignore client rubber-band.
	eye = [3]float64{float64(m.flyPos[0]), float64(m.flyPos[1]), float64(m.flyPos[2])}

	needNew := !m.hasFlyTarget
	if m.hasFlyTarget && dist(eye, m.flyTarget) < 0.5 {
		needNew = true
	}
	if needNew || m.tick-m.lastTele >= 30 {
		hover, ok := s.pickFlyHover(eye, air)
		if !ok {
			if m.tick%40 == 0 {
				log.Printf("[mine] fly: no target near eye=%.1f,%.1f,%.1f", eye[0], eye[1], eye[2])
			}
			m.hasFlyTarget = false
			return false
		}
		m.flyTarget = hover
		m.hasFlyTarget = true
		log.Printf("[mine] fly hover=%.1f,%.1f,%.1f from=%.1f,%.1f,%.1f",
			hover[0], hover[1], hover[2], eye[0], eye[1], eye[2])
	}
	m.lastTele = m.tick

	tx := m.flyTarget[0] - eye[0]
	ty := m.flyTarget[1] - eye[1]
	tz := m.flyTarget[2] - eye[2]
	d := math.Sqrt(tx*tx + ty*ty + tz*tz)
	if d < 0.45 {
		// Reached hover above the ore — turn fly OFF; next ticks mine head/legs/around.
		m.hasFlyTarget = false
		if m.flyGranted {
			s.revokeFlyLB()
			log.Printf("[mine] arrived at hover – FlyLB OFF")
		}
		return false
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
	m.teleTick = m.tick
	if m.tick%15 == 0 {
		log.Printf("[mine] fly step -> %.1f,%.1f,%.1f dist=%.2f", nx, ny, nz, d)
	}
	return true
}

// pickFlyHover chooses a phase-hover point at the nearest wanted block.
// Priority: same feet-Y vein first, then nearest other Y. No air required
// (NoClip phases through solid). Stops only when a wanted block is in reach.
func (s *Session) pickFlyHover(eye [3]float64, air uint32) ([3]float64, bool) {
	feetY := int32(math.Floor(eye[1] - eyeHeight))
	cands := s.farBlocks(eye, air, 80)
	if len(cands) == 0 {
		return [3]float64{}, false
	}

	score := func(tgt [3]int32) (sameY bool, d float64) {
		c := center(tgt)
		d = dist(eye, c)
		sameY = tgt[1] == feetY || tgt[1] == feetY-1 || tgt[1] == feetY+1
		return sameY, d
	}

	var best [3]int32
	bestD := math.MaxFloat64
	foundSame, foundAny := false, false
	for _, tgt := range cands {
		rid, has := s.world.Block(tgt[0], tgt[1], tgt[2])
		if !has || s.isIgnoredBlock(tgt[0], tgt[1], tgt[2], rid) || !s.wantsBlock(rid) {
			continue
		}
		same, d := score(tgt)
		if same {
			if !foundSame || d < bestD {
				bestD, best, foundSame, foundAny = d, tgt, true, true
			}
		} else if !foundSame {
			if !foundAny || d < bestD {
				bestD, best, foundAny = d, tgt, true
			}
		}
	}
	if !foundAny {
		return [3]float64{}, false
	}

	// Stand ON TOP of the ore so a minable block is under the player after fly stops.
	// Eye = block top + eyeHeight (feet on the ore surface).
	c := center(best)
	hover := [3]float64{c[0], float64(best[1]) + 1.0 + eyeHeight, c[2]}
	return hover, true
}

// FlyLB constants (nebula FlyLB / sinkRamp / groundBeat).
const (
	flyLBSinkSeed   = float32(0.2)
	flyLBSinkStep   = 0.012
	flyLBSinkMax    = float32(0.44)
	flyLBSinkJitter = 0.1
	flyLBHeartbeat  = 40                  // ticks between ground claims
	flyLBFlySpeed   = float32(0.05 * 0.9) // ~0.9× base like FlyLB default speed slider
)

// grantFlyLB sends UpdateAbilities with MayFly|Flying already on so the client
// can fly immediately — no double-jump required.
func (s *Session) grantFlyLB() {
	m := &s.mine
	flags := uint32(protocol.AbilityMayFly | protocol.AbilityFlying |
		protocol.AbilityNoClip |
		protocol.AbilityFlySpeed | protocol.AbilityVerticalFlySpeed |
		protocol.AbilityWalkSpeed)
	// Values bits mark which of those abilities are *enabled* (true).
	values := uint32(protocol.AbilityMayFly | protocol.AbilityFlying | protocol.AbilityNoClip)
	pk := &packet.UpdateAbilities{
		AbilityData: protocol.AbilityData{
			EntityUniqueID:     int64(s.RuntimeID),
			PlayerPermissions:  1, // member
			CommandPermissions: 0,
			Layers: []protocol.AbilityLayer{{
				Type:             protocol.AbilityLayerTypeBase,
				Abilities:        flags,
				Values:           values,
				FlySpeed:         flyLBFlySpeed,
				VerticalFlySpeed: protocol.AbilityBaseVerticalFlySpeed,
				WalkSpeed:        protocol.AbilityBaseWalkSpeed,
			}},
		},
	}
	_ = s.Client.WritePacket(pk)
	m.flyGranted = true
	m.flySinkOffset = flyLBSinkSeed
	m.flyBeatCount, m.flyBeatNext = 0, 0
	m.flyAirborne = true // already flying — skip double-jump
	log.Printf("[mine] FlyLB abilities granted (MayFly+Flying, no double-jump)")
}

// revokeFlyLB turns off fly/noclip on the client and clears local fly state.
func (s *Session) revokeFlyLB() {
	m := &s.mine
	if m.flyGranted {
		// Strip MayFly / Flying / NoClip so the client is not left in creative flight.
		pk := &packet.UpdateAbilities{
			AbilityData: protocol.AbilityData{
				EntityUniqueID:     int64(s.RuntimeID),
				PlayerPermissions:  1,
				CommandPermissions: 0,
				Layers: []protocol.AbilityLayer{{
					Type:             protocol.AbilityLayerTypeBase,
					Abilities:        uint32(protocol.AbilityFlySpeed | protocol.AbilityWalkSpeed | protocol.AbilityVerticalFlySpeed),
					Values:           0, // none enabled
					FlySpeed:         protocol.AbilityBaseFlySpeed,
					VerticalFlySpeed: protocol.AbilityBaseVerticalFlySpeed,
					WalkSpeed:        protocol.AbilityBaseWalkSpeed,
				}},
			},
		}
		_ = s.Client.WritePacket(pk)
		log.Printf("[mine] FlyLB abilities REVOKED")
	}
	m.flyGranted = false
	m.flyAirborne = false
	m.flySinkOffset = flyLBSinkSeed
	m.flyBeatCount, m.flyBeatNext = 0, 0
	m.hasFlyTarget = false
	m.hasFlyPos = false
}

// applyFlyLBPath: flying flags only while following a path (no Y-sink).
func (s *Session) applyFlyLBPath(p *packet.PlayerAuthInput) {
	m := &s.mine
	m.flyAirborne = true
	p.InputData.Set(packet.InputFlagStartFlying)
	p.InputData.Unset(packet.InputFlagStopFlying)
}

// applyFlyLB is free-fly spoof (sink + heartbeat). Not used during path flight.
func (s *Session) applyFlyLB(p *packet.PlayerAuthInput) {
	m := &s.mine
	if !m.tele {
		return
	}

	// Track Start/Stop flying like FlyLB flightState — but we start airborne
	// after grant so double-jump is not required.
	if p.InputData.Load(packet.InputFlagStartFlying) {
		m.flyAirborne = true
	}
	if p.InputData.Load(packet.InputFlagStopFlying) {
		m.flyAirborne = false
		m.flySinkOffset = flyLBSinkSeed
		m.flyBeatCount, m.flyBeatNext = 0, 0
		return
	}
	if !m.flyAirborne && m.flyGranted {
		// Keep treating as flying so sink/heartbeat stay active without double-jump.
		m.flyAirborne = true
		p.InputData.Set(packet.InputFlagStartFlying)
	}
	if !m.flyAirborne {
		return
	}

	clientGround := p.InputData.Load(packet.InputFlagVerticalCollision)
	if clientGround {
		m.flySinkOffset = flyLBSinkSeed
		m.flyBeatCount, m.flyBeatNext = 0, 0
		return
	}

	// --- sinkRamp (Bypass always on in FlyLB) ---
	if m.flySinkOffset < flyLBSinkSeed {
		m.flySinkOffset = flyLBSinkSeed
	}
	sunk := p.Position[1] - m.flySinkOffset
	p.Position[1] = sunk
	j := 1 - flyLBSinkJitter + float64(m.tick%7)/6.0*2*flyLBSinkJitter
	m.flySinkOffset += float32(flyLBSinkStep * j)
	if m.flySinkOffset >= flyLBSinkMax {
		m.flySinkOffset = flyLBSinkSeed
	}

	// --- groundBeat (Heartbeat) ---
	if m.flyBeatNext <= 0 {
		m.flyBeatNext = flyLBHeartbeat*8/10 + (m.tick%5)*(flyLBHeartbeat*4/10)/4
		if m.flyBeatNext < 1 {
			m.flyBeatNext = flyLBHeartbeat
		}
	}
	m.flyBeatCount++
	if m.flyBeatCount >= m.flyBeatNext {
		m.flyBeatCount = 0
		m.flyBeatNext = 0
		p.InputData.Set(packet.InputFlagVerticalCollision)
	}
}

// patchServerAbilities re-adds MayFly|Flying into a server UpdateAbilities so
// the server cannot strip our fly (FlyLB OnReceivePacket behaviour).
func (s *Session) patchServerAbilities(pk *packet.UpdateAbilities) {
	m := &s.mine
	if !m.flyGranted {
		return
	}
	want := uint32(protocol.AbilityMayFly | protocol.AbilityFlying | protocol.AbilityNoClip)
	if len(pk.AbilityData.Layers) == 0 {
		pk.AbilityData.Layers = []protocol.AbilityLayer{{
			Type:             protocol.AbilityLayerTypeBase,
			Abilities:        want | uint32(protocol.AbilityFlySpeed|protocol.AbilityVerticalFlySpeed|protocol.AbilityWalkSpeed),
			Values:           want,
			FlySpeed:         flyLBFlySpeed,
			VerticalFlySpeed: protocol.AbilityBaseVerticalFlySpeed,
			WalkSpeed:        protocol.AbilityBaseWalkSpeed,
		}}
		return
	}
	for i := range pk.AbilityData.Layers {
		layer := &pk.AbilityData.Layers[i]
		layer.Abilities |= want | uint32(protocol.AbilityFlySpeed|protocol.AbilityVerticalFlySpeed)
		layer.Values |= want
		if layer.FlySpeed == 0 {
			layer.FlySpeed = flyLBFlySpeed
		}
	}
	m.flyGranted = true
	m.flyAirborne = true
}

// farBlocks returns up to max minable blocks within 100 blocks of the eye,
// nearest first. Only scans LOADED subchunks (not a full 100³ empty loop).
func (s *Session) farBlocks(eye [3]float64, air uint32, max int) [][3]int32 {
	m := &s.mine
	const radius = 100.0
	feetY := eye[1] - eyeHeight
	type fb struct {
		pos [3]int32
		d   float64
	}
	exposed := func(x, y, z int32) bool {
		for _, o := range [6][3]int32{{1, 0, 0}, {-1, 0, 0}, {0, 1, 0}, {0, -1, 0}, {0, 0, 1}, {0, 0, -1}} {
			if id, has := s.world.Block(x+o[0], y+o[1], z+o[2]); has && isAirID(id, air) {
				return true
			}
		}
		return false
	}

	var list []fb
	// Iterate loaded sub-chunks only.
	s.world.mu.Lock()
	subs := make([][3]int32, 0, len(s.world.subs))
	for k := range s.world.subs {
		subs = append(subs, k)
	}
	s.world.mu.Unlock()

	for _, key := range subs {
		// Subchunk world bounds
		x0, y0, z0 := key[0]<<4, key[1]<<4, key[2]<<4
		// Skip subchunk if its centre is beyond radius+16
		cx := float64(x0) + 8
		cy := float64(y0) + 8
		cz := float64(z0) + 8
		if (cx-eye[0])*(cx-eye[0])+(cy-eye[1])*(cy-eye[1])+(cz-eye[2])*(cz-eye[2]) > (radius+16)*(radius+16) {
			continue
		}
		for ly := int32(0); ly < 16; ly++ {
			for lx := int32(0); lx < 16; lx++ {
				for lz := int32(0); lz < 16; lz++ {
					x, y, z := x0+lx, y0+ly, z0+lz
					id, has := s.world.Block(x, y, z)
					if !has || isAirID(id, air) || s.isIgnoredBlock(x, y, z, id) {
						continue
					}
					if !s.wantsBlock(id) {
						continue
					}
					bp := [3]int32{x, y, z}
					if m.blacklist[bp] {
						continue
					}
					if until, ok := m.noStand[bp]; ok {
						if m.tick < until {
							continue
						}
						delete(m.noStand, bp)
					}
					if float64(y)+1 <= feetY+0.25 &&
						float64(x)+1 > eye[0]-0.3 && float64(x) < eye[0]+0.3 &&
						float64(z)+1 > eye[2]-0.3 && float64(z) < eye[2]+0.3 {
						continue
					}
					d := dist(eye, center(bp))
					if d > radius {
						continue
					}
					if !exposed(x, y, z) {
						continue
					}
					list = append(list, fb{bp, d})
				}
			}
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].d < list[j].d })
	if len(list) > max {
		list = list[:max]
	}
	out := make([][3]int32, len(list))
	for i, f := range list {
		out[i] = f.pos
	}
	return out
}

// visibleFace walks from the eye to the block centre. It succeeds only when
// every cell on the way is air, i.e. nothing blocks the view, and returns the
// face of the block that the line enters through.
func (s *Session) visibleFace(eye [3]float64, tgt [3]int32, air uint32) (int32, bool) {
	c := center(tgt)
	total := dist(eye, c)
	if total < 0.5 {
		return 0, false
	}
	dir := [3]float64{(c[0] - eye[0]) / total, (c[1] - eye[1]) / total, (c[2] - eye[2]) / total}
	cell := func(t float64) [3]int32 {
		return [3]int32{
			int32(math.Floor(eye[0] + dir[0]*t)),
			int32(math.Floor(eye[1] + dir[1]*t)),
			int32(math.Floor(eye[2] + dir[2]*t)),
		}
	}
	prev := cell(0)
	for t := 0.0; t < total; t += 0.05 {
		cur := cell(t)
		if cur == prev {
			continue
		}
		if cur == tgt {
			dx, dy, dz := prev[0]-tgt[0], prev[1]-tgt[1], prev[2]-tgt[2]
			if abs32(dx)+abs32(dy)+abs32(dz) == 1 { // clean face-to-face step
				return faceFor(float64(dx), float64(dy), float64(dz)), true
			}
			return faceFor(eye[0]-c[0], eye[1]-c[1], eye[2]-c[2]), true
		}
		id, has := s.world.Block(cur[0], cur[1], cur[2])
		if !has || !isAirID(id, air) {
			return 0, false // something solid (or unknown) is in the way
		}
		prev = cur
	}
	return 0, false
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

func center(p [3]int32) [3]float64 {
	return [3]float64{float64(p[0]) + 0.5, float64(p[1]) + 0.5, float64(p[2]) + 0.5}
}

func dist(a, b [3]float64) float64 {
	return math.Sqrt((a[0]-b[0])*(a[0]-b[0]) + (a[1]-b[1])*(a[1]-b[1]) + (a[2]-b[2])*(a[2]-b[2]))
}

func aimAt(eye, target [3]float64) (yaw, pitch float32) {
	dx, dy, dz := target[0]-eye[0], target[1]-eye[1], target[2]-eye[2]
	yaw = float32(math.Atan2(-dx, dz) * 180 / math.Pi)
	pitch = float32(-math.Atan2(dy, math.Hypot(dx, dz)) * 180 / math.Pi)
	return
}

// faceFor returns the Bedrock block face (0=down 1=up 2=north 3=south 4=west
// 5=east) that points along the given offset (from the block towards the viewer).
func faceFor(ex, ey, ez float64) int32 {
	ax, ay, az := math.Abs(ex), math.Abs(ey), math.Abs(ez)
	switch {
	case ay >= ax && ay >= az:
		if ey > 0 {
			return 1
		}
		return 0
	case ax >= az:
		if ex > 0 {
			return 5
		}
		return 4
	default:
		if ez > 0 {
			return 3
		}
		return 2
	}
}

// ---- /.mine block form + RID learning ----

const mineBlockFormID uint32 = 0x4D424C4B // "MBLK"

var mineBlockPresets = []struct {
	Label string
	ID    string
}{
	{"Diamond Ore", "diamond_ore"},
	{"Deepslate Diamond Ore", "deepslate_diamond_ore"},
	{"Diamond Block", "diamond_block"},
	{"Emerald Ore", "emerald_ore"},
	{"Deepslate Emerald Ore", "deepslate_emerald_ore"},
	{"Emerald Block", "emerald_block"},
	{"Gold Ore", "gold_ore"},
	{"Deepslate Gold Ore", "deepslate_gold_ore"},
	{"Iron Ore", "iron_ore"},
	{"Deepslate Iron Ore", "deepslate_iron_ore"},
	{"Copper Ore", "copper_ore"},
	{"Deepslate Copper Ore", "deepslate_copper_ore"},
	{"Coal Ore", "coal_ore"},
	{"Deepslate Coal Ore", "deepslate_coal_ore"},
	{"Lapis Ore", "lapis_ore"},
	{"Deepslate Lapis Ore", "deepslate_lapis_ore"},
	{"Redstone Ore", "redstone_ore"},
	{"Deepslate Redstone Ore", "deepslate_redstone_ore"},
	{"Ancient Debris", "ancient_debris"},
	{"Nether Quartz Ore", "quartz_ore"},
	{"Nether Gold Ore", "nether_gold_ore"},
	{"Amethyst Block", "amethyst_block"},
}

func init() {
	RegisterForm(mineBlockFormID, handleMineBlockForm)
}

func sendMineBlockForm(s *Session) {
	s.mu.Lock()
	selected := map[string]bool{}
	for k, v := range s.mine.filterLabels {
		selected[k] = v
	}
	s.mu.Unlock()

	content := make([]any, 0, len(mineBlockPresets)+1)
	content = append(content, map[string]any{
		"type": "label",
		"text": "Toggle blocks to mine. After saving, LOOK at each ore once to register it.\nAll off = mine everything except bedrock.",
	})
	for _, pr := range mineBlockPresets {
		content = append(content, map[string]any{
			"type":    "toggle",
			"text":    pr.Label,
			"default": selected[pr.ID],
		})
	}
	form := map[string]any{
		"type":    "custom_form",
		"title":   Aqua + "Mine Blocks",
		"content": content,
	}
	data, err := json.Marshal(form)
	if err != nil {
		return
	}
	_ = s.Client.WritePacket(&packet.ModalFormRequest{FormID: mineBlockFormID, FormData: data})
}

func handleMineBlockForm(s *Session, data []byte) {
	var raw []any
	if err := json.Unmarshal(data, &raw); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.mine
	if m.filterLabels == nil {
		m.filterLabels = map[string]bool{}
	}
	m.filterLabels = map[string]bool{}
	m.filterRIDs = map[uint32]bool{}
	m.learnQueue = nil
	on := 0
	for i, pr := range mineBlockPresets {
		idx := i + 1
		if idx >= len(raw) {
			break
		}
		val, _ := raw[idx].(bool)
		if !val {
			continue
		}
		m.filterLabels[pr.ID] = true
		m.learnQueue = append(m.learnQueue, pr.ID)
		on++
	}
	m.filterOn = on > 0
	if !m.filterOn {
		return
	}
	s.Notify("Mine Filter", true)
}

func (s *Session) learnBlockFromLook(p *packet.PlayerAuthInput) {
	m := &s.mine
	if len(m.learnQueue) == 0 {
		return
	}
	air, ok := s.world.Air()
	if !ok {
		return
	}
	yaw := float64(p.Yaw) * math.Pi / 180
	pitch := float64(p.Pitch) * math.Pi / 180
	dx := -math.Sin(yaw) * math.Cos(pitch)
	dy := -math.Sin(pitch)
	dz := math.Cos(yaw) * math.Cos(pitch)
	ex, ey, ez := float64(p.Position[0]), float64(p.Position[1]), float64(p.Position[2])
	for t := 0.5; t <= 6.0; t += 0.25 {
		x := int32(math.Floor(ex + dx*t))
		y := int32(math.Floor(ey + dy*t))
		z := int32(math.Floor(ez + dz*t))
		rid, has := s.world.Block(x, y, z)
		if !has || isAirID(rid, air) || s.isIgnoredBlock(x, y, z, rid) {
			continue
		}
		label := m.learnQueue[0]
		m.learnQueue = m.learnQueue[1:]
		m.filterRIDs[rid] = true
		log.Printf("[mine] learned label=%s rid=%d at %d,%d,%d", label, rid, x, y, z)
		if len(m.learnQueue) == 0 {
		}
		return
	}
}

func sellStatus(g *gradeState) string {
	if !g.autosell {
		return "off"
	}
	return g.sellMode
}

// ---- Haste test: /.mine haste client|server|off (own server profile only) ----
//
// While AutoMine runs, repeats: remove haste, remove fatigue, add Haste V,
// remove haste, remove fatigue. 6 cycles every 20 ms = 75 packets per tick.
// client = sent to your game only, server = sent to the server only.

type hasteReal struct {
	pk packet.MobEffect
	at time.Time
}

type hasteState struct {
	mu   sync.Mutex
	stop chan struct{}
	real map[int32]hasteReal // effects the server really gave you
}

var hasteStates sync.Map // *Session -> *hasteState

func hasteOf(s *Session) *hasteState {
	v, _ := hasteStates.LoadOrStore(s, &hasteState{real: map[int32]hasteReal{}})
	return v.(*hasteState)
}

// mineCmdHaste is called with s.mu held.
func (s *Session) mineCmdHaste(args []string) {
	mode := ""
	if len(args) > 0 {
		mode = strings.ToLower(args[0])
	}
	if mode != "client" && mode != "server" && mode != "off" {
		s.Reply("Usage: /.mine haste client|server|off")
		return
	}
	if !s.Own {
		s.Err("The haste test only works on your own server profile.")
		return
	}
	h := hasteOf(s)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stop != nil {
		close(h.stop)
		h.stop = nil
	}
	if mode != "off" {
		h.stop = make(chan struct{})
		go s.hasteLoop(h, mode == "server", h.stop)
	}
	s.Reply("Mine haste test: " + mode)
}

func (s *Session) hasteLoop(h *hasteState, toServer bool, stop chan struct{}) {
	send := func(pk packet.MobEffect) error {
		pk.EntityRuntimeID = s.RuntimeID
		if toServer {
			return s.Server.WritePacket(&pk)
		}
		return s.Client.WritePacket(&pk)
	}
	remove := func(effect int32) packet.MobEffect {
		return packet.MobEffect{Operation: packet.MobEffectRemove, EffectType: effect}
	}
	cycle := []packet.MobEffect{
		remove(3), remove(4),
		{Operation: packet.MobEffectAdd, EffectType: 3, Amplifier: 4, Duration: math.MaxInt32},
		remove(3), remove(4),
	}
	restore := func() {
		_ = send(remove(3))
		if toServer {
			return // the server owns its real effects
		}
		_ = send(remove(4))
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, r := range h.real {
			pk := r.pk
			if pk.Duration > 0 && pk.Duration < math.MaxInt32 {
				pk.Duration -= int32(time.Since(r.at) / (50 * time.Millisecond))
				if pk.Duration <= 0 {
					continue
				}
			}
			pk.Operation = packet.MobEffectAdd
			_ = send(pk)
		}
	}

	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	running := false
	for {
		select {
		case <-stop:
			if running {
				restore()
			}
			return
		case <-t.C:
		}
		s.mu.Lock()
		mining := s.grade.active
		s.mu.Unlock()
		if !mining {
			if running {
				restore()
				running = false
			}
			continue
		}
		running = true
		for i := 0; i < 6; i++ {
			for _, pk := range cycle {
				if send(pk) != nil {
					hasteStates.Delete(s) // disconnected
					return
				}
			}
		}
	}
}

// hasteServerHook remembers the real haste and fatigue effects.
func hasteServerHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.MobEffect)
	if !ok || p.EntityRuntimeID != s.RuntimeID || (p.EffectType != 3 && p.EffectType != 4) {
		return pk
	}
	h := hasteOf(s)
	h.mu.Lock()
	defer h.mu.Unlock()
	if p.Operation == packet.MobEffectRemove {
		delete(h.real, p.EffectType)
	} else {
		h.real[p.EffectType] = hasteReal{*p, time.Now()}
	}
	return pk
}

func init() { RegisterServerHook(hasteServerHook) }