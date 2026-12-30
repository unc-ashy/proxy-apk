package modules

import (
	"fmt"
	"log"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// airSentinel marks "this cell is air" for sub-chunks the server told us are
// completely empty (SuccessAllAir) before we know the real air runtime ID.
const airSentinel = math.MaxUint32

func isAirID(id, air uint32) bool { return id == airSentinel || id == air }

type colTopInfo struct {
	sy  int32
	rid uint32
	air bool
}

// worldStats is shown by /.mine status so it is obvious *why* the world is empty.
type worldStats struct {
	lcFull, lcRequest, lcCached, lcFail, lcEmpty int
	scPackets, scCached                          int
	scResults                                    map[int]int
}

// World is a minimal block store built from the chunk packets the server sends.
type World struct {
	mu       sync.Mutex
	subs     map[[3]int32]*[4096]uint32
	airSubs  map[[3]int32]bool       // sub-chunks that are entirely air (no array stored)
	uniSubs  map[[3]int32]uint32     // palette ID of uniform sub-chunks (mostly air)
	colTop   map[[2]int32]colTopInfo // highest known sub-chunk of every chunk column
	l1       map[[3]int32]uint32     // uniform layer-1 (water layer) value per sub-chunk = air evidence
	fullCol  map[[2]int32]bool       // columns that came in one full LevelChunk (everything above its top is sky)
	burst    updateBurst             // how many block changes arrived in the last moments (a mine reset is a burst)
	learned  uint32
	hasLearn bool
	st       worldStats
}

func newWorld() *World {
	return &World{
		subs:    map[[3]int32]*[4096]uint32{},
		airSubs: map[[3]int32]bool{},
		uniSubs: map[[3]int32]uint32{},
		colTop:  map[[2]int32]colTopInfo{},
		l1:      map[[3]int32]uint32{},
		fullCol: map[[2]int32]bool{},
		st:      worldStats{scResults: map[int]int{}},
	}
}

func (w *World) clear() {
	w.mu.Lock()
	w.subs = map[[3]int32]*[4096]uint32{}
	w.airSubs = map[[3]int32]bool{}
	w.uniSubs = map[[3]int32]uint32{}
	w.colTop = map[[2]int32]colTopInfo{}
	w.l1 = map[[3]int32]uint32{}
	w.fullCol = map[[2]int32]bool{}
	w.hasLearn = false
	w.mu.Unlock()
}

// dropColumn forgets everything stored for one chunk column. A full LevelChunk
// is the truth for the whole column, so what was stored before (sub-chunks that
// the new chunk no longer has, e.g. blocks above a reset mine) must not stay.
func (w *World) dropColumn(cx, cz int32) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for sy := int32(-8); sy <= 40; sy++ {
		k := [3]int32{cx, sy, cz}
		delete(w.subs, k)
		delete(w.airSubs, k)
		delete(w.uniSubs, k)
		delete(w.l1, k)
	}
	delete(w.colTop, [2]int32{cx, cz})
	delete(w.fullCol, [2]int32{cx, cz})
}

func (w *World) markFullColumn(cx, cz int32) {
	w.mu.Lock()
	w.fullCol[[2]int32{cx, cz}] = true
	w.mu.Unlock()
}

// updateBurst counts block changes per 2 second window, so that a mass change
// (the mine being reset) shows up in the console with the packet type that
// carried it.
type updateBurst struct {
	start                 time.Time
	updateBlock, subBlock int
	synced, chunks        int
	logged                bool
}

func (w *World) noteChange(kind string, n int) {
	w.mu.Lock()
	b := &w.burst
	now := time.Now()
	if now.Sub(b.start) > 2*time.Second {
		*b = updateBurst{start: now}
	}
	switch kind {
	case "UpdateBlock":
		b.updateBlock += n
	case "UpdateSubChunkBlocks":
		b.subBlock += n
	case "UpdateBlockSynced":
		b.synced += n
	case "LevelChunk":
		b.chunks += n
	}
	total := b.updateBlock + b.subBlock + b.synced
	if total >= 300 && !b.logged {
		b.logged = true
		log.Printf("[world] mass block change: UpdateBlock=%d UpdateSubChunkBlocks=%d UpdateBlockSynced=%d LevelChunk=%d in 2s (the mine was reset?)",
			b.updateBlock, b.subBlock, b.synced, b.chunks)
	}
	w.mu.Unlock()
}

// subCount returns how many sub-chunks are currently stored.
func (w *World) subCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.subs) + len(w.airSubs)
}

func (w *World) setSub(sx, sy, sz int32, sc *subChunk) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := [3]int32{sx, sy, sz}
	if sc.allAir {
		delete(w.subs, key)
		delete(w.uniSubs, key)
		w.airSubs[key] = true
	} else {
		delete(w.airSubs, key)
		w.subs[key] = sc.blocks
		if sc.uniform {
			w.uniSubs[key] = sc.uniRID
		} else {
			delete(w.uniSubs, key)
		}
	}
	if sc.hasL1 {
		w.l1[key] = sc.l1Air
	}
	ck := [2]int32{sx, sz}
	if cur, ok := w.colTop[ck]; !ok || sy >= cur.sy {
		if sc.allAir {
			w.colTop[ck] = colTopInfo{sy: sy, air: true}
		} else {
			w.colTop[ck] = colTopInfo{sy: sy, rid: sc.blocks[15]} // top voxel of the highest sub-chunk
		}
	}
}

func subIndex(x, y, z int32) int { return int(x&15)<<8 | int(z&15)<<4 | int(y&15) }

func (w *World) Block(x, y, z int32) (uint32, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := [3]int32{x >> 4, y >> 4, z >> 4}
	if sc, ok := w.subs[key]; ok {
		return sc[subIndex(x, y, z)], true
	}
	if w.airSubs[key] {
		return airSentinel, true
	}
	// The server only sends a column up to its highest non-empty sub-chunk;
	// everything above that is empty sky. (A mine whose top layer is the
	// highest thing in the column would otherwise have "unknown" blocks above
	// it, and the miner could not see - or walk through - any of them.)
	ck := [2]int32{key[0], key[2]}
	if top, ok := w.colTop[ck]; ok && w.fullCol[ck] && key[1] > top.sy && key[1] < 24 {
		return airSentinel, true
	}
	return 0, false
}

func (w *World) setBlock(x, y, z int32, rid uint32) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := [3]int32{x >> 4, y >> 4, z >> 4}
	if sc, ok := w.subs[key]; ok {
		sc[subIndex(x, y, z)] = rid
		return
	}
	if w.airSubs[key] { // materialise the empty sub-chunk so we can store the change
		sc := new([4096]uint32)
		for i := range sc {
			sc[i] = airSentinel
		}
		sc[subIndex(x, y, z)] = rid
		delete(w.airSubs, key)
		w.subs[key] = sc
	}
}

// learnAir is used only when no uniform sub-chunk has been seen yet.
func (w *World) learnAir(rid uint32) {
	w.mu.Lock()
	if len(w.uniSubs) == 0 && len(w.l1) == 0 && !w.hasLearn {
		w.learned, w.hasLearn = rid, true
	}
	w.mu.Unlock()
}

// Air returns the runtime ID believed to be air. known=false means we have no
// evidence yet; callers must NOT guess (the old "assume 0" made the miner
// target air).
func (w *World) Air() (uint32, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hasLearn {
		return w.learned, true
	}
	pick := func(count map[uint32]int) (uint32, bool) {
		best, bestN := uint32(0), 0
		for rid, n := range count {
			if n > bestN || (n == bestN && rid < best) {
				best, bestN = rid, n
			}
		}
		return best, bestN > 0
	}
	count := map[uint32]int{}
	for _, rid := range w.l1 {
		count[rid]++
	}
	if rid, ok := pick(count); ok {
		return rid, true
	}
	count = map[uint32]int{}
	for _, rid := range w.uniSubs {
		count[rid]++
	}
	if rid, ok := pick(count); ok {
		return rid, true
	}
	count = map[uint32]int{}
	for _, c := range w.colTop {
		if !c.air {
			count[c.rid]++
		}
	}
	return pick(count)
}

// needsRequests is false once the server is sending full chunks on its own
// (Lifeboat does) – then SubChunkRequests are pointless and just spam.
func (w *World) needsRequests() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.st.lcFull == 0 || w.st.lcRequest > 0
}

func (w *World) noteLevelChunk(kind string) {
	w.mu.Lock()
	switch kind {
	case "full":
		w.st.lcFull++
	case "request":
		w.st.lcRequest++
	case "cached":
		w.st.lcCached++
	case "fail":
		w.st.lcFail++
	case "empty":
		w.st.lcEmpty++
	}
	w.mu.Unlock()
}

func (w *World) noteSubChunk(results map[int]int, cached bool) {
	w.mu.Lock()
	w.st.scPackets++
	if cached {
		w.st.scCached++
	}
	for k, v := range results {
		w.st.scResults[k] += v
	}
	w.mu.Unlock()
}

var subChunkResultNames = map[int]string{
	0: "undefined", 1: "success", 2: "chunk-not-found", 3: "invalid-dimension",
	4: "player-not-found", 5: "y-out-of-bounds", 6: "success-all-air",
}

func describeResults(res map[int]int) string {
	keys := make([]int, 0, len(res))
	for k := range res {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := ""
	for _, k := range keys {
		name, ok := subChunkResultNames[k]
		if !ok {
			name = fmt.Sprintf("result%d", k)
		}
		if out != "" {
			out += " "
		}
		out += fmt.Sprintf("%s=%d", name, res[k])
	}
	if out == "" {
		out = "none"
	}
	return out
}

// statsLine summarises everything the world loader has seen (for /.mine status).
func (w *World) statsLine() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return fmt.Sprintf("levelchunk: full=%d request-mode=%d cached=%d empty=%d parse-fail=%d | subchunk pkts=%d cached=%d results[%s]",
		w.st.lcFull, w.st.lcRequest, w.st.lcCached, w.st.lcEmpty, w.st.lcFail,
		w.st.scPackets, w.st.scCached, describeResults(w.st.scResults))
}

// ---- sub-chunk decoding (network format) ----

type bytesReader struct {
	b   []byte
	i   int
	bad bool
}

func (r *bytesReader) readByte() byte {
	if r.i >= len(r.b) {
		r.bad = true
		return 0
	}
	v := r.b[r.i]
	r.i++
	return v
}

func (r *bytesReader) readU32() uint32 {
	if r.i+4 > len(r.b) {
		r.bad = true
		return 0
	}
	v := uint32(r.b[r.i]) | uint32(r.b[r.i+1])<<8 | uint32(r.b[r.i+2])<<16 | uint32(r.b[r.i+3])<<24
	r.i += 4
	return v
}

func (r *bytesReader) readVarint32() int32 {
	var u uint32
	for shift := uint(0); shift < 35; shift += 7 {
		b := r.readByte()
		if r.bad {
			return 0
		}
		u |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return int32(u>>1) ^ -int32(u&1) // zigzag
		}
	}
	r.bad = true
	return 0
}

type subChunk struct {
	index   int
	hasIdx  bool
	blocks  *[4096]uint32
	uniform bool
	uniRID  uint32
	allAir  bool   // empty sub-chunk: server said SuccessAllAir, or it has 0 layers
	l1Air   uint32 // value of the (water) layer 1 when it is uniform = air runtime ID
	hasL1   bool
}

func parseLayer(r *bytesReader) (blocks *[4096]uint32, uniform bool, uni uint32, ok bool) {
	header := r.readByte()
	if r.bad || header&1 == 0 {
		return nil, false, 0, false // only network (runtime ID) format is supported
	}
	bits := int(header >> 1)
	switch bits {
	case 0, 1, 2, 3, 4, 5, 6, 8, 16:
	default:
		return nil, false, 0, false
	}
	if bits == 0 {
		// Single-value layer: NO palette count, just the one runtime ID.
		v := uint32(r.readVarint32())
		if r.bad {
			return nil, false, 0, false
		}
		out := new([4096]uint32)
		for i := range out {
			out[i] = v
		}
		return out, true, v, true
	}
	var words []uint32
	perWord := 0
	if bits > 0 {
		perWord = 32 / bits
		n := (4096 + perWord - 1) / perWord
		words = make([]uint32, n)
		for i := range words {
			words[i] = r.readU32()
		}
		if r.bad {
			return nil, false, 0, false
		}
	}
	count := r.readVarint32()
	if r.bad || count <= 0 || count > 4096 {
		return nil, false, 0, false
	}
	palette := make([]uint32, count)
	for i := range palette {
		palette[i] = uint32(r.readVarint32())
	}
	if r.bad {
		return nil, false, 0, false
	}
	out := new([4096]uint32)
	if bits == 0 {
		for i := range out {
			out[i] = palette[0]
		}
		return out, true, palette[0], true
	}
	mask := uint32(1)<<uint(bits) - 1
	for i := 0; i < 4096; i++ {
		idx := (words[i/perWord] >> uint((i%perWord)*bits)) & mask
		if int(idx) >= len(palette) {
			return nil, false, 0, false
		}
		out[i] = palette[idx]
	}
	return out, false, 0, true
}

// parseSubChunk decodes one sub-chunk and returns how many bytes it used.
func parseSubChunk(data []byte) (*subChunk, int, bool) {
	r := &bytesReader{b: data}
	ver := r.readByte()
	sc := &subChunk{}
	layers := 1
	switch ver {
	case 1:
	case 8, 9:
		layers = int(r.readByte())
		if ver == 9 {
			sc.index = int(int8(r.readByte()))
			sc.hasIdx = true
		}
	default:
		return nil, 0, false
	}
	if r.bad || layers < 0 {
		return nil, 0, false
	}
	if layers == 0 { // empty sub-chunk
		sc.allAir = true
		return sc, r.i, true
	}
	for l := 0; l < layers; l++ {
		blocks, uni, rid, ok := parseLayer(r)
		if !ok {
			return nil, 0, false
		}
		if l == 0 { // layer 0 = the real blocks (layer 1 = water-logging)
			sc.blocks, sc.uniform, sc.uniRID = blocks, uni, rid
		}
		if l == 1 && uni { // water layer is air wherever nothing is waterlogged
			sc.l1Air, sc.hasL1 = rid, true
		}
	}
	return sc, r.i, true
}

// ---- packet hook ----

func init() { RegisterServerHook(worldServerHook) }

func hexHead(b []byte) string {
	if len(b) > 24 {
		b = b[:24]
	}
	return fmt.Sprintf("% x", b)
}

func worldServerHook(s *Session, pk packet.Packet) packet.Packet {
	// Track blocks on every profile (including Lifeboat) so /.mine can work.
	switch p := pk.(type) {
	case *packet.LevelChunk:
		// Always keep the dimension we ask sub-chunks for in sync with the server.
		s.mu.Lock()
		s.mine.dimension = int32(p.Dimension)
		s.mu.Unlock()

		// Skip blob-cache chunks and the special "request mode" values
		// (0xffffffff / 0xfffffffe) that mean "client must request sub-chunks".
		if p.CacheEnabled || p.SubChunkCount >= 0xfffffffe || len(p.RawPayload) == 0 {
			switch {
			case p.CacheEnabled:
				s.world.noteLevelChunk("cached")
				log.Printf("[world] LevelChunk cache-enabled pos=%v – no block data (client cache)", p.Position)
			case p.SubChunkCount >= 0xfffffffe:
				s.world.noteLevelChunk("request")
				log.Printf("[world] LevelChunk request-mode pos=%v count=%d – waiting for SubChunk packets", p.Position, p.SubChunkCount)
			default:
				s.world.noteLevelChunk("empty")
			}
			return pk
		}
		base := int32(-4) // overworld starts at y=-64 (sub-chunk index -4)
		if p.Dimension != 0 {
			base = 0
		}
		data := p.RawPayload
		loaded := 0
		s.world.dropColumn(p.Position[0], p.Position[1]) // the new chunk replaces the old one completely
		for i := 0; i < int(p.SubChunkCount); i++ {
			sc, n, ok := parseSubChunk(data)
			if !ok {
				s.world.noteLevelChunk("fail")
				log.Printf("[world] LevelChunk parse failed at sub %d/%d pos=%v first-bytes=[%s]", i, p.SubChunkCount, p.Position, hexHead(data))
				break
			}
			data = data[n:]
			sy := base + int32(i)
			if sc.hasIdx {
				sy = int32(sc.index)
			}
			s.world.setSub(p.Position[0], sy, p.Position[1], sc)
			loaded++
		}
		if loaded > 0 {
			s.world.markFullColumn(p.Position[0], p.Position[1])
			s.world.noteChange("LevelChunk", 1)
			s.world.noteLevelChunk("full")
			log.Printf("[world] LevelChunk loaded %d subchunks at chunk (%d,%d) totalSubs=%d",
				loaded, p.Position[0], p.Position[1], s.world.subCount())
		}
	case *packet.SubChunk:
		if p.CacheEnabled {
			s.world.noteSubChunk(nil, true)
			log.Printf("[world] SubChunk cache-enabled – skipped")
			return pk
		}
		loaded := 0
		results := map[int]int{}
		for _, e := range p.SubChunkEntries {
			results[int(e.Result)]++
			sx := p.Position[0] + int32(e.Offset[0])
			sy := p.Position[1] + int32(e.Offset[1])
			sz := p.Position[2] + int32(e.Offset[2])
			// SuccessAllAir: empty payload means the whole sub-chunk is air.
			if e.Result == protocol.SubChunkResultSuccessAllAir {
				s.world.setSub(sx, sy, sz, &subChunk{allAir: true})
				loaded++
				continue
			}
			raw, set := e.RawPayload.Value()
			if e.Result != protocol.SubChunkResultSuccess || !set || len(raw) == 0 {
				continue
			}
			sc, _, ok := parseSubChunk(raw)
			if !ok {
				log.Printf("[world] SubChunk parse fail at (%d,%d,%d) first-bytes=[%s]", sx, sy, sz, hexHead(raw))
				continue
			}
			s.world.setSub(sx, sy, sz, sc)
			loaded++
		}
		s.world.noteSubChunk(results, false)
		log.Printf("[world] SubChunk pkt entries=%d loaded=%d results[%s] center=%v totalSubs=%d",
			len(p.SubChunkEntries), loaded, describeResults(results), p.Position, s.world.subCount())
	case *packet.Disconnect:
		log.Printf("[proxy] SERVER KICKED YOU: reason=%d message=%q", p.Reason, p.Message)
	case *packet.LevelEvent:
		if p.EventType == levelEventStartBlockCracking {
			s.onCrackStart([3]int32{
				int32(math.Floor(float64(p.Position[0]))),
				int32(math.Floor(float64(p.Position[1]))),
				int32(math.Floor(float64(p.Position[2]))),
			}, p.EventData)
		}
	case *packet.UpdateBlock:
		if p.Layer == 0 {
			s.world.noteChange("UpdateBlock", 1)
			s.applyBlock([3]int32{p.Position[0], p.Position[1], p.Position[2]}, p.NewBlockRuntimeID)
		}
	case *packet.UpdateBlockSynced:
		if p.Layer == 0 {
			s.world.noteChange("UpdateBlockSynced", 1)
			s.applyBlock([3]int32{p.Position[0], p.Position[1], p.Position[2]}, p.NewBlockRuntimeID)
		}
	case *packet.UpdateSubChunkBlocks:
		// Blocks is the normal layer; Extra is the second layer (water) and
		// must NOT be applied as blocks: it would turn every solid block it
		// names into "air" (or water) in our picture of the world.
		for _, e := range p.Blocks {
			s.applyBlock([3]int32{e.BlockPos[0], e.BlockPos[1], e.BlockPos[2]}, e.BlockRuntimeID)
		}
		s.world.noteChange("UpdateSubChunkBlocks", len(p.Blocks))
	case *packet.ChangeDimension:
		s.world.clear()
		s.mu.Lock()
		s.mine.dimension = p.Dimension
		s.mu.Unlock()
		log.Printf("[world] ChangeDimension dim=%d – world cleared", p.Dimension)
	}
	return pk
}

func (s *Session) applyBlock(pos [3]int32, rid uint32) {
	s.world.setBlock(pos[0], pos[1], pos[2], rid)
	s.mu.Lock()
	m := &s.mine
	changedTarget := false
	if m.hasTarget && m.target == pos {
		if rid != m.targetRID {
			changedTarget = true
			log.Printf("[world] UpdateBlock on TARGET pos=%v newRid=%d (was rid=%d) -> block changed", pos, rid, m.targetRID)
		} else if m.predicted {
			// Server re-sent the *same* block after our break attempt = it refused.
			m.rejected = true
			log.Printf("[world] UpdateBlock on TARGET pos=%v rid=%d unchanged -> server REJECTED the break", pos, rid)
		}
	}
	s.mu.Unlock()
	if changedTarget {
		s.world.learnAir(rid)
	}
}
