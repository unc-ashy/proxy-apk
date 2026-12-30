package modules

import (
	"encoding/json"
	"log"
	"math"
	"os"
	"strings"
	"sync"
)

// ---- Fixed lobby coordinates (feet position, the same numbers /.coordinates shows) ----

var (
	spawnPos    = [3]float64{-954.5, 7, 538.5}
	portalPos   = [3]float64{-970.4, 7, 531.8} // "Go To Your Mine"
	repairNPC   = [3]float64{-967.5, 7, 549.3} // Repair Man (NPC)
	repairStand = [3]float64{-967.5, 7, 547.7} // behind the single bookshelf (-967.5, 7, 548.7)
)

const (
	nearMineRange = 10.0 // "in range of the mine" = within this many blocks of the mine volume
	spawnRadius   = 6.0  // "at spawn" = within this many blocks (horizontally) of spawnPos
)

// MineDef describes the mine of one grade.
//
// X1/X2/Z1/Z2 are the corner coordinates (any order). TopY / BottomY are the
// Y values you read at the top and bottom of the mine (player standing height,
// so the first block layer is the one UNDER TopY). The miner checks the real
// blocks once and works out by itself whether the numbers are standing heights
// or block layers. LadderX/LadderZ is where the ladder is; the ladder runs from
// BottomY to TopY.
type MineDef struct {
	Grade   string  `json:"-"`
	X1      float64 `json:"x1"`
	X2      float64 `json:"x2"`
	Z1      float64 `json:"z1"`
	Z2      float64 `json:"z2"`
	TopY    int     `json:"topY"`
	BottomY int     `json:"bottomY"`
	LadderX float64 `json:"ladderX"`
	LadderZ float64 `json:"ladderZ"`

	// Optional: the ladder can be several blocks wide. LadderX2/LadderZ2 is the
	// far end of the first ladder (leave 0 for a single block). Many mines have
	// a second ladder on the opposite side: Ladder2X/Z .. Ladder2X2/Z2.
	LadderX2  float64 `json:"ladderX2,omitempty"`
	LadderZ2  float64 `json:"ladderZ2,omitempty"`
	Ladder2X  float64 `json:"ladder2X,omitempty"`
	Ladder2Z  float64 `json:"ladder2Z,omitempty"`
	Ladder2X2 float64 `json:"ladder2X2,omitempty"`
	Ladder2Z2 float64 `json:"ladder2Z2,omitempty"`
}

var (
	minesMu sync.Mutex
	// Built-in mines. Grade U is the test mine. Add B..Z either here or (easier)
	// in mines.json next to config.json - see README.
	builtinMines = map[string]MineDef{
		"U": {
			Grade: "U",
			X1:    329.3, X2: 353.7,
			Z1: 1523.7, Z2: 1547.3,
			TopY: 14, BottomY: 1,
			LadderX: 340.5, LadderZ: 1547.7, LadderX2: 342.6, LadderZ2: 1547.7,
			Ladder2X: 340.5, Ladder2Z: 1523.3, Ladder2X2: 342.6, Ladder2Z2: 1523.3,
		},
		// Corner / ladder numbers are standing positions (x.3 / x.7 = block edge).
		"V": {
			Grade: "V",
			X1:    -1011.4, X2: -1035.7,
			Z1: 1863.3, Z2: 1887.7,
			TopY: 16, BottomY: 2,
			LadderX: -1024.7, LadderZ: 1887.7, LadderX2: -1022.4, LadderZ2: 1887.7,
			Ladder2X: -1024.7, Ladder2Z: 1863.3, Ladder2X2: -1022.4, Ladder2Z2: 1863.3,
		},
		"B": {
			Grade: "B",
			X1:    -1039.7, X2: -1017.3,
			Z1: 523.7, Z2: 487.3,
			TopY: 24, BottomY: 10,
			LadderX: -1039.5, LadderZ: 504.3, LadderX2: -1039.5, LadderZ2: 506.7,
			Ladder2X: -1017.5, Ladder2Z: 504.3, Ladder2X2: -1017.5, Ladder2Z2: 506.7,
		},
		"C": {
			Grade: "C",
			X1:    -1075.7, X2: -1053.3,
			Z1: 543.7, Z2: 501.3,
			TopY: 35, BottomY: 22,
			LadderX: -1075.5, LadderZ: 521.3, LadderX2: -1075.5, LadderZ2: 523.7,
			Ladder2X: -1053.5, Ladder2Z: 521.3, Ladder2X2: -1053.5, Ladder2Z2: 523.7,
		},
		"D": {
			Grade: "D",
			X1:    -693.7, X2: -669.3,
			Z1: 523.7, Z2: 499.3,
			TopY: 20, BottomY: 6,
			LadderX: -682.7, LadderZ: 523.5, LadderX2: -680.3, LadderZ2: 523.5,
			Ladder2X: -682.7, Ladder2Z: 499.5, Ladder2X2: -680.3, Ladder2Z2: 499.5,
		},
		"E": {
			Grade: "E",
			X1:    -352.7, X2: -328.3,
			Z1: 524.7, Z2: 500.3,
			TopY: 16, BottomY: 3,
			LadderX: -341.7, LadderZ: 524.5, LadderX2: -339.3, LadderZ2: 524.5,
			Ladder2X: -341.7, Ladder2Z: 500.5, Ladder2X2: -339.3, Ladder2Z2: 500.5,
		},
		"R": {
			Grade: "R",
			X1:    -693.7, X2: -669.3,
			Z1: 1547.7, Z2: 1523.3,
			TopY: 14, BottomY: 1,
			LadderX: -693.5, LadderZ: 1534.3, LadderX2: -693.5, LadderZ2: 1536.7,
			Ladder2X: -669.5, Ladder2Z: 1534.3, Ladder2X2: -669.5, Ladder2Z2: 1536.7,
		},
	}
)

// lookupMine returns the mine for a grade letter. mines.json (if present)
// is re-read on every call, so you can add grades without restarting.
func lookupMine(grade string) (MineDef, bool) {
	grade = strings.ToUpper(strings.TrimSpace(grade))
	d, ok := loadAllMines()[grade]
	if ok {
		d.Grade = grade
	}
	return d, ok
}

// loadAllMines returns the built-in mines plus everything in mines.json
// (used by lookupMine and by the "detect my mine" step of /.mine).
func loadAllMines() map[string]MineDef {
	minesMu.Lock()
	defer minesMu.Unlock()
	all := map[string]MineDef{}
	for k, v := range builtinMines {
		all[k] = v
	}
	if data, err := os.ReadFile("mines.json"); err == nil {
		var file map[string]MineDef
		if err := json.Unmarshal(data, &file); err != nil {
			log.Printf("[mine] mines.json: %v", err)
		} else {
			for k, v := range file {
				v.Grade = strings.ToUpper(k)
				all[strings.ToUpper(k)] = v
			}
		}
	}
	for k, v := range all {
		v.Grade = k
		all[k] = v
	}
	return all
}

// bounds returns the block range of the mine: x0..x1, z0..z1 (inclusive).
func (d MineDef) bounds() (x0, x1, z0, z1 int32) {
	x0 = int32(math.Floor(math.Min(d.X1, d.X2)))
	x1 = int32(math.Floor(math.Max(d.X1, d.X2)))
	z0 = int32(math.Floor(math.Min(d.Z1, d.Z2)))
	z1 = int32(math.Floor(math.Max(d.Z1, d.Z2)))
	return
}

// ladderRects returns the block ranges {x0, x1, z0, z1} (inclusive) of the
// ladder(s). The first one is the main ladder.
func (d MineDef) ladderRects() [][4]int32 {
	rect := func(xa, za, xb, zb float64) [4]int32 {
		if xb == 0 && zb == 0 {
			xb, zb = xa, za // a single block
		}
		return [4]int32{
			int32(math.Floor(math.Min(xa, xb))), int32(math.Floor(math.Max(xa, xb))),
			int32(math.Floor(math.Min(za, zb))), int32(math.Floor(math.Max(za, zb))),
		}
	}
	out := [][4]int32{rect(d.LadderX, d.LadderZ, d.LadderX2, d.LadderZ2)}
	if d.Ladder2X != 0 || d.Ladder2Z != 0 {
		out = append(out, rect(d.Ladder2X, d.Ladder2Z, d.Ladder2X2, d.Ladder2Z2))
	}
	return out
}

// ladder returns the block column (x, z) in the middle of the main ladder.
func (d MineDef) ladder() (int32, int32) {
	r := d.ladderRects()[0]
	return (r[0] + r[1]) / 2, (r[2] + r[3]) / 2
}

// onLadderXZ: is this block column part of a ladder?
func (d MineDef) onLadderXZ(x, z int32) bool {
	for _, r := range d.ladderRects() {
		if x >= r[0] && x <= r[1] && z >= r[2] && z <= r[3] {
			return true
		}
	}
	return false
}

// ladderCenter is the middle (x, z) of the ladder that holds this column.
func (d MineDef) ladderCenter(x, z int32) (float64, float64) {
	for _, r := range d.ladderRects() {
		if x >= r[0] && x <= r[1] && z >= r[2] && z <= r[3] {
			return float64(r[0]+r[1]+1) / 2, float64(r[2]+r[3]+1) / 2
		}
	}
	return d.LadderX, d.LadderZ
}

func (d MineDef) layers() int { return d.TopY - d.BottomY + 1 }

// isLadder is true for the cells of the ladder column (feet cell Y in BottomY..TopY).
func (d MineDef) isLadder(x, y, z int32) bool {
	return d.onLadderXZ(x, z) && y >= int32(d.BottomY) && y <= int32(d.TopY)
}

// cellsPerLayer is the number of minable blocks per layer (ladder column excluded).
func (d MineDef) cellsPerLayer() int {
	x0, x1, z0, z1 := d.bounds()
	n := int(x1-x0+1) * int(z1-z0+1)
	for x := x0; x <= x1; x++ {
		for z := z0; z <= z1; z++ {
			if d.onLadderXZ(x, z) {
				n--
			}
		}
	}
	return n
}

// distTo is the distance from a point to the mine volume (0 = inside).
func (d MineDef) distTo(px, py, pz float64) float64 {
	x0, x1, z0, z1 := d.bounds()
	out := func(v, lo, hi float64) float64 {
		if v < lo {
			return lo - v
		}
		if v > hi {
			return v - hi
		}
		return 0
	}
	dx := out(px, float64(x0), float64(x1)+1)
	dz := out(pz, float64(z0), float64(z1)+1)
	dy := out(py, float64(d.BottomY)-1, float64(d.TopY)+2)
	return math.Sqrt(dx*dx + dy*dy + dz*dz)
}