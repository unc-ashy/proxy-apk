package modules

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"strings"
	"sync"
)

// ---------------------------------------------------------------------------
// /.grade - add a mine to the grade data by standing at its points in game.
// No copy / pasting of coordinates: every command saves the position you are
// standing at right now (the same numbers /.coordinates shows) and the mine
// is written to mines.json automatically as soon as it is complete.
//
//	/.grade name <A-Z>        start a mine (refused if that grade already has data)
//	/.grade reset <A-Z>       forget a grade so it can be entered again
//	/.grade corner1 .. corner4  stand at each corner of the mine, run the command
//	/.grade ladder1 point1    stand at one end of the first ladder
//	/.grade ladder1 point2    stand at the other end (same spot = a 1-block ladder)
//	/.grade ladder2 point1    same for the second ladder (optional)
//	/.grade ladder2 point2
//	/.grade top / bottom      optional: stand at the top / bottom of the mine
//	/.grade status            what is saved and what is missing
//	/.grade done              close the mine you are editing
//
// Heights: TopY is the highest Y of the corners (or /.grade top). BottomY is
// /.grade bottom, or the lowest ladder point if that is clearly lower than
// the corners.
// ---------------------------------------------------------------------------

type gradePoint struct {
	set bool
	p   [3]float64
}

type gradeDraft struct {
	letter  string
	corners [4]gradePoint
	lad     [2][2]gradePoint // lad[ladder][point]
	top     gradePoint
	bottom  gradePoint
	saved   bool
}

type gradeEditState struct {
	draft   *gradeDraft
	resetOK map[string]bool // grades whose old data may be replaced
}

var (
	gradeEditMu sync.Mutex
	gradeEdits  = map[*Session]*gradeEditState{}
)

func editState(s *Session) *gradeEditState {
	st, ok := gradeEdits[s]
	if !ok {
		st = &gradeEditState{resetOK: map[string]bool{}}
		gradeEdits[s] = st
	}
	return st
}

func init() {
	Register(Command{
		Name:        ".grade",
		Description: "Add mine data by standing at its corners / ladders (saved to mines.json)",
		Usage: [][]Param{
			{},
			{Lit("name"), StrArg("letter")},
			{Lit("reset"), StrArg("letter")},
			{Lit("corner1")}, {Lit("corner2")}, {Lit("corner3")}, {Lit("corner4")},
			{Lit("ladder1"), Lit("point1")}, {Lit("ladder1"), Lit("point2")},
			{Lit("ladder2"), Lit("point1")}, {Lit("ladder2"), Lit("point2")},
			{Lit("top")}, {Lit("bottom")},
			{Lit("status")}, {Lit("done")},
		},
		Run: runGradeCmd,
	})
}

func gradeUsage(c *Context) {
	c.ReplyLines([]string{
		"§l/.grade commands:§r" + Aqua,
		"/.grade name <A-Z>  - start entering a mine",
		"/.grade reset <A-Z>  - forget a grade's data so you can enter it again",
		"/.grade corner1 .. corner4  - stand at each corner of the mine",
		"/.grade ladder1 point1 / point2  - stand at both ends of the first ladder",
		"/.grade ladder2 point1 / point2  - same for the second ladder (optional)",
		"/.grade top / bottom  - optional: stand at the top / bottom of the mine",
		"/.grade status  - what is saved / missing      /.grade done  - finish",
		"It saves to mines.json by itself once everything needed is set.",
	})
}

func runGradeCmd(c *Context) {
	if len(c.Args) == 0 {
		gradeUsage(c)
		return
	}
	gradeEditMu.Lock()
	defer gradeEditMu.Unlock()
	st := editState(c.Session)
	a0 := strings.ToLower(c.Args[0])

	switch a0 {
	case "help":
		gradeUsage(c)
		return

	case "name":
		if len(c.Args) < 2 {
			c.Err("Usage: /.grade name <A-Z>")
			return
		}
		l, ok := gradeLetter(c.Args[1])
		if !ok {
			c.Err("The grade must be a single letter A-Z")
			return
		}
		if _, exists := lookupMine(l); exists && !st.resetOK[l] {
			c.Err(fmt.Sprintf("Grade %s already has data. Run /.grade reset %s first if you want to enter it again.", l, l))
			return
		}
		st.draft = &gradeDraft{letter: l}
		delete(st.resetOK, l)
		c.Reply(fmt.Sprintf("Entering grade §f%s§b. Stand at each corner and run /.grade corner1 .. corner4, then /.grade ladder1 point1 / point2.", l))
		return

	case "reset":
		if len(c.Args) < 2 {
			c.Err("Usage: /.grade reset <A-Z>")
			return
		}
		l, ok := gradeLetter(c.Args[1])
		if !ok {
			c.Err("The grade must be a single letter A-Z")
			return
		}
		removed, err := removeGradeFromFile(l)
		if err != nil {
			c.Err("Could not update mines.json: " + err.Error())
			return
		}
		st.resetOK[l] = true
		if st.draft != nil && st.draft.letter == l {
			st.draft = nil
		}
		_, builtin := builtinMines[l]
		switch {
		case removed:
			c.Reply(fmt.Sprintf("Grade §f%s§b removed from mines.json. Enter it again with /.grade name %s.", l, l))
		case builtin:
			c.Reply(fmt.Sprintf("Grade §f%s§b is built in: it is replaced as soon as you enter new data (/.grade name %s).", l, l))
		default:
			c.Reply(fmt.Sprintf("Grade §f%s§b has no data. You can enter it with /.grade name %s.", l, l))
		}
		log.Printf("[grade-data] reset %s", l)
		return
	}

	// everything below edits the mine started with /.grade name
	d := st.draft
	if d == nil {
		c.Err("Start with /.grade name <A-Z> first.")
		return
	}

	switch a0 {
	case "status":
		gradeStatus(c, d)
		return
	case "done":
		if !d.saved {
			c.Err("Not saved yet - something is missing:")
			gradeStatus(c, d)
			return
		}
		c.Good(fmt.Sprintf("Grade %s is saved. Use it with /.mine grade %s.", d.letter, d.letter))
		st.draft = nil
		return
	}

	pos, ok := currentFeet(c)
	if !ok {
		c.Err("Your position is not known yet - move a little and try again.")
		return
	}
	pt := gradePoint{set: true, p: pos}
	var what string

	switch a0 {
	case "corner1", "corner2", "corner3", "corner4":
		i := int(a0[len(a0)-1] - '1')
		d.corners[i] = pt
		what = a0
	case "ladder1", "ladder2":
		if len(c.Args) < 2 {
			c.Err(fmt.Sprintf("Usage: /.grade %s point1  |  /.grade %s point2", a0, a0))
			return
		}
		var pi int
		switch strings.ToLower(c.Args[1]) {
		case "point1", "1":
			pi = 0
		case "point2", "2":
			pi = 1
		default:
			c.Err(fmt.Sprintf("Usage: /.grade %s point1  |  /.grade %s point2", a0, a0))
			return
		}
		d.lad[int(a0[len(a0)-1]-'1')][pi] = pt
		what = fmt.Sprintf("%s point%d", a0, pi+1)
	case "top":
		d.top = pt
		what = "top height"
	case "bottom":
		d.bottom = pt
		what = "bottom height"
	default:
		c.Err("Unknown option. /.grade shows all commands.")
		return
	}

	c.Reply(fmt.Sprintf("Saved %s at §f%.1f %.1f %.1f", what, pos[0], pos[1], pos[2]))
	gradeTrySave(c, d)
}

func gradeLetter(s string) (string, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 1 || s[0] < 'A' || s[0] > 'Z' {
		return "", false
	}
	return s, true
}

func currentFeet(c *Context) ([3]float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pos == [3]float32{} {
		return [3]float64{}, false
	}
	f := c.feetPos()
	r := func(v float64) float64 { return math.Round(v*10) / 10 }
	return [3]float64{r(f[0]), r(f[1]), r(f[2])}, true
}

// build turns the saved points into a MineDef. missing lists what is still needed.
func (d *gradeDraft) build() (MineDef, []string) {
	var missing []string
	for i, p := range d.corners {
		if !p.set {
			missing = append(missing, fmt.Sprintf("corner%d", i+1))
		}
	}
	for pi := 0; pi < 2; pi++ {
		if !d.lad[0][pi].set {
			missing = append(missing, fmt.Sprintf("ladder1 point%d", pi+1))
		}
	}

	def := MineDef{Grade: d.letter}
	if len(missing) == 0 {
		minX, maxX := math.Inf(1), math.Inf(-1)
		minZ, maxZ := math.Inf(1), math.Inf(-1)
		maxY := math.Inf(-1)
		for _, p := range d.corners {
			minX, maxX = math.Min(minX, p.p[0]), math.Max(maxX, p.p[0])
			minZ, maxZ = math.Min(minZ, p.p[2]), math.Max(maxZ, p.p[2])
			maxY = math.Max(maxY, p.p[1])
		}
		def.X1, def.X2, def.Z1, def.Z2 = minX, maxX, minZ, maxZ

		top := int(math.Round(maxY))
		if d.top.set {
			top = int(math.Round(d.top.p[1]))
		}
		def.TopY = top

		switch {
		case d.bottom.set:
			def.BottomY = int(math.Round(d.bottom.p[1]))
		default:
			low := math.Inf(1)
			for _, l := range d.lad {
				for _, p := range l {
					if p.set {
						low = math.Min(low, p.p[1])
					}
				}
			}
			if int(math.Round(low)) <= top-2 {
				def.BottomY = int(math.Round(low))
			} else {
				missing = append(missing, "bottom (stand at the bottom of the mine: /.grade bottom)")
			}
		}

		a, b := d.lad[0][0].p, d.lad[0][1].p
		def.LadderX, def.LadderZ = a[0], a[2]
		if !sameBlock(a, b) {
			def.LadderX2, def.LadderZ2 = b[0], b[2]
		}
		if d.lad[1][0].set && d.lad[1][1].set {
			a2, b2 := d.lad[1][0].p, d.lad[1][1].p
			def.Ladder2X, def.Ladder2Z = a2[0], a2[2]
			if !sameBlock(a2, b2) {
				def.Ladder2X2, def.Ladder2Z2 = b2[0], b2[2]
			}
		}
	}
	return def, missing
}

func sameBlock(a, b [3]float64) bool {
	return math.Floor(a[0]) == math.Floor(b[0]) && math.Floor(a[2]) == math.Floor(b[2])
}

func gradeTrySave(c *Context, d *gradeDraft) {
	def, missing := d.build()
	if len(missing) > 0 {
		c.Reply("Still needed: §f" + strings.Join(missing, ", "))
		return
	}
	if err := saveGradeToFile(def); err != nil {
		c.Err("Could not write mines.json: " + err.Error())
		return
	}
	verb := "saved to"
	if d.saved {
		verb = "updated in"
	}
	d.saved = true
	log.Printf("[grade-data] grade %s %s mines.json: %+v", d.letter, verb, def)
	c.Reply(fmt.Sprintf("Grade §f%s§b %s mines.json (x %.1f..%.1f, z %.1f..%.1f, y %d..%d). Add ladder2 or run /.grade done.",
		d.letter, verb, def.X1, def.X2, def.Z1, def.Z2, def.BottomY, def.TopY))
}

func gradeStatus(c *Context, d *gradeDraft) {
	mark := func(p gradePoint) string {
		if !p.set {
			return "§c✗"
		}
		return fmt.Sprintf("§a✓ §7%.1f %.1f %.1f", p.p[0], p.p[1], p.p[2])
	}
	lines := []string{fmt.Sprintf("§lGrade %s:§r"+Aqua, d.letter)}
	for i, p := range d.corners {
		lines = append(lines, fmt.Sprintf("corner%d  %s", i+1, mark(p)))
	}
	for l := 0; l < 2; l++ {
		for pi := 0; pi < 2; pi++ {
			lines = append(lines, fmt.Sprintf("ladder%d point%d  %s", l+1, pi+1, mark(d.lad[l][pi])))
		}
	}
	lines = append(lines, "top  "+mark(d.top)+Aqua+"   bottom  "+mark(d.bottom))
	if _, missing := d.build(); len(missing) > 0 {
		lines = append(lines, "Still needed: §f"+strings.Join(missing, ", "))
	} else if d.saved {
		lines = append(lines, "§aSaved in mines.json")
	}
	c.ReplyLines(lines)
}

// ---- mines.json ----

func readMinesFile() (map[string]MineDef, error) {
	file := map[string]MineDef{}
	data, err := os.ReadFile("mines.json")
	if err != nil {
		if os.IsNotExist(err) {
			return file, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return file, nil
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("mines.json is not valid JSON (%v) - fix it first", err)
	}
	return file, nil
}

func writeMinesFile(file map[string]MineDef) error {
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	tmp := "mines.json.tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, "mines.json")
}

func saveGradeToFile(def MineDef) error {
	minesMu.Lock()
	defer minesMu.Unlock()
	file, err := readMinesFile()
	if err != nil {
		return err
	}
	file[strings.ToUpper(def.Grade)] = def
	return writeMinesFile(file)
}

// removeGradeFromFile deletes one grade from mines.json (true if it was there).
func removeGradeFromFile(letter string) (bool, error) {
	minesMu.Lock()
	defer minesMu.Unlock()
	file, err := readMinesFile()
	if err != nil {
		return false, err
	}
	key := strings.ToUpper(letter)
	if _, ok := file[key]; !ok {
		return false, nil
	}
	delete(file, key)
	return true, writeMinesFile(file)
}
