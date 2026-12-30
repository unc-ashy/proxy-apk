package modules

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// ---------------------------------------------------------------------------
// /.config save <name> | load <name> | remove <name> | list
//
// Saves all module settings (what is on, and every value: AutoSwitch slots,
// Velocity %, Reach range, mine grade / autosell / autorepair ...) so you do
// not have to type the commands again. At most 2 configs; saving under an
// existing name overwrites it. Stored in configs.json next to the proxy.
//
// What is NOT saved: whether the miner is running right now (that is an
// action), the Disabler, nicknames and the friend list (friends.json already
// is permanent).
// ---------------------------------------------------------------------------

const (
	configsFile = "configs.json"
	maxConfigs  = 2
)

var configStore = struct {
	mu     sync.Mutex
	loaded bool
	items  map[string]map[string]string
}{}

var configNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,20}$`)

func loadConfigsLocked() {
	if configStore.loaded {
		return
	}
	configStore.loaded = true
	configStore.items = map[string]map[string]string{}
	if b, err := os.ReadFile(configsFile); err == nil {
		_ = json.Unmarshal(b, &configStore.items)
	}
}

func saveConfigsLocked() error {
	b, err := json.MarshalIndent(configStore.items, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(configsFile, b, 0o644)
}

// findConfigLocked: case-insensitive lookup, returns the stored name.
func findConfigLocked(name string) (string, bool) {
	for k := range configStore.items {
		if strings.EqualFold(k, name) {
			return k, true
		}
	}
	return "", false
}

func onOffStr(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// captureConfig reads every setting that is saved.
func (s *Session) captureConfig() map[string]string {
	m := map[string]string{}
	s.mu.Lock()
	m["autoswitch"] = onOffStr(s.asw.on)
	sl := make([]string, len(s.asw.slots))
	for i, v := range s.asw.slots {
		sl[i] = strconv.Itoa(v + 1)
	}
	m["autoswitch.slots"] = strings.Join(sl, ",")
	m["autoswitch.delay"] = strconv.Itoa(s.asw.delayMs)
	m["autoswitch.chance"] = strconv.Itoa(s.asw.chance)
	m["velocity"] = onOffStr(s.vel.on)
	m["velocity.h"] = strconv.Itoa(s.vel.h)
	m["velocity.v"] = strconv.Itoa(s.vel.v)
	m["velocity.chance"] = strconv.Itoa(s.vel.chance)
	m["autojumpreset"] = onOffStr(s.ajr.on)
	m["autojumpreset.chance"] = strconv.Itoa(s.ajr.chance)
	m["reach"] = onOffStr(s.rch.on)
	m["reach.range"] = strconv.FormatFloat(float64(s.rch.rangeBlocks), 'f', -1, 32)
	m["friend"] = onOffStr(s.friendsOn)
	m["autocrit"] = onOffStr(s.autoCrit)
	m["forcecrit"] = onOffStr(s.forceCrit)
	m["tracers"] = onOffStr(s.tracers)
	if s.tracerRange > 0 {
		m["tracers.range"] = strconv.Itoa(s.tracerRange)
	}
	m["fullbright"] = onOffStr(s.flags["fullbright"])
	m["coordinates"] = onOffStr(s.showCoords)
	m["ping"] = onOffStr(s.ping.on)
	m["joinalerts"] = onOffStr(s.flags[joinAlertsFlag])
	if s.mine.timer > 1 {
		m["timer"] = strconv.FormatFloat(s.mine.timer, 'f', 1, 64)
	} else {
		m["timer"] = "off"
	}
	if s.disconnectAt > 0 {
		m["disconnect"] = strconv.Itoa(int(s.disconnectAt))
	} else {
		m["disconnect"] = "off"
	}
	g := &s.grade
	m["mine.grade"] = g.grade
	m["mine.skip"] = onOffStr(g.skipCheck)
	m["mine.fov"] = strconv.Itoa(g.fov)
	m["autosprint"] = onOffStr(s.sprint.on)
	m["mine.autosell"] = onOffStr(g.autosell)
	m["mine.autosell.mode"] = g.sellMode
	m["mine.autosell.inventory"] = strconv.Itoa(g.sellAt)
	m["mine.autorepair"] = onOffStr(g.repair)
	m["mine.autorepair.durability"] = strconv.Itoa(g.repairAt)
	m["mine.book"] = pinStr(g.bookPin)
	m["mine.pickaxe"] = pinStr(g.pickPin)
	s.mu.Unlock()
	s.ja.mu.Lock()
	m["modjoins"] = onOffStr(s.ja.modOn)
	s.ja.mu.Unlock()
	s.hud.mu.Lock()
	m["arraylist"] = onOffStr(!s.hud.hidden)
	s.hud.mu.Unlock()
	return m
}

func pinStr(p int) string {
	if p < 0 {
		return "auto"
	}
	return strconv.Itoa(p + 1)
}

// applyConfig replays a saved config through the normal commands, so the
// arraylist and every module end up exactly as if you had typed them.
func (s *Session) applyConfig(m map[string]string) {
	s.quiet.Store(true)
	defer s.quiet.Store(false)
	run := func(cmd string) { Handle(s, cmd) }
	// toggle-only commands: only run them when the state differs
	toggle := func(key, cmd string, cur func() bool) {
		if want, ok := m[key]; ok && (want == "on") != cur() {
			run(cmd)
		}
	}
	get := func(k string) (string, bool) { v, ok := m[k]; return v, ok && v != "" }

	if v, ok := m["autoswitch.slots"]; ok {
		run("/.autoswitch slot clear")
		for _, n := range strings.Split(v, ",") {
			if n = strings.TrimSpace(n); n != "" {
				run("/.autoswitch slot " + n)
			}
		}
	}
	for _, kv := range [][2]string{
		{"autoswitch.delay", "/.autoswitch delay "}, {"autoswitch.chance", "/.autoswitch chance "},
		{"velocity.h", "/.velocity horizontal "}, {"velocity.v", "/.velocity vertical "}, {"velocity.chance", "/.velocity chance "},
		{"autojumpreset.chance", "/.autojumpreset chance "}, {"reach.range", "/.reach range "},
		{"tracers.range", "/.tracers range "},
	} {
		if v, ok := get(kv[0]); ok {
			run(kv[1] + v)
		}
	}
	for _, kv := range [][2]string{
		{"autoswitch", "/.autoswitch "}, {"velocity", "/.velocity "}, {"autojumpreset", "/.autojumpreset "},
		{"reach", "/.reach "}, {"friend", "/.friend "}, {"ping", "/.ping "}, {"joinalerts", "/.joinalerts "},
	} {
		if v, ok := get(kv[0]); ok {
			run(kv[1] + v)
		}
	}
	if v, ok := get("modjoins"); ok {
		run("/.joinalerts modjoins " + v)
	}
	toggle("autocrit", "/.autocrit", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.autoCrit })
	toggle("forcecrit", "/.forcecrit", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.forceCrit })
	toggle("tracers", "/.tracers", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.tracers })
	toggle("fullbright", "/.fullbright", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.flags["fullbright"] })
	toggle("coordinates", "/.coordinates", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.showCoords })
	if v, ok := get("timer"); ok {
		run("/.timer " + v)
	}
	if v, ok := get("disconnect"); ok {
		run("/.disconnect " + v)
	}
	// the mine settings (the miner itself is not started)
	if v, ok := get("mine.grade"); ok {
		run("/.mine grade " + v)
	}
	if v, ok := get("mine.skip"); ok {
		run("/.mine skip " + v)
	}
	if v, ok := get("mine.fov"); ok {
		run("/.mine fov " + v)
	}
	if v, ok := get("autosprint"); ok {
		run("/.autosprint " + v)
	}
	if v, ok := get("mine.autosell.mode"); ok {
		run("/.mine autosell " + v) // (this turns it on)
	}
	if v, ok := get("mine.autosell.inventory"); ok {
		run("/.mine autosell inventory " + v)
	}
	if v, ok := get("mine.autosell"); ok {
		run("/.mine autosell " + v)
	}
	if v, ok := get("mine.autorepair.durability"); ok {
		run("/.mine autorepair durability " + v)
	}
	if v, ok := get("mine.autorepair"); ok {
		run("/.mine autorepair " + v)
	}
	if v, ok := get("mine.book"); ok {
		run("/.mine book " + v)
	}
	if v, ok := get("mine.pickaxe"); ok {
		run("/.mine pickaxe " + v)
	}
	if v, ok := get("arraylist"); ok { // last: it may hide everything
		run("/.arraylist " + v)
	}
}

func init() {
	Register(Command{
		Name:        ".config",
		Description: "Save / load your module settings (2 configs at most)",
		Usage: [][]Param{
			{Lit("save"), StrArg("config name")},
			{Lit("load"), StrArg("config name")},
			{Lit("remove"), StrArg("config name")},
			{Lit("list")},
		},
		Run: runConfig,
	})
}

func runConfig(c *Context) {
	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}
	name := ""
	if len(c.Args) > 1 {
		name = strings.TrimSpace(c.Args[1])
	}
	configStore.mu.Lock()
	loadConfigsLocked()
	switch arg {
	case "save":
		if !configNameRe.MatchString(name) {
			configStore.mu.Unlock()
			c.Err("Usage: /.config save <name>  (letters, numbers, - and _, up to 20 characters)")
			return
		}
		old, exists := findConfigLocked(name)
		if !exists && len(configStore.items) >= maxConfigs {
			names := configNamesLocked()
			configStore.mu.Unlock()
			c.Err(fmt.Sprintf("You can only have %d configs (%s). Remove one first: /.config remove <name>", maxConfigs, strings.Join(names, ", ")))
			return
		}
		if exists {
			delete(configStore.items, old)
		}
		configStore.mu.Unlock()
		snap := c.Session.captureConfig() // (reads the session: not under the store lock)
		configStore.mu.Lock()
		configStore.items[name] = snap
		err := saveConfigsLocked()
		configStore.mu.Unlock()
		if err != nil {
			c.Err("Config saved in memory, but could not be written to " + configsFile + ": " + err.Error())
			return
		}
		c.Good("Config " + name + " saved")
	case "load":
		real, ok := findConfigLocked(name)
		var cfg map[string]string
		if ok {
			cfg = configStore.items[real]
		}
		configStore.mu.Unlock()
		if !ok {
			c.Err("No config called " + name + ". " + configListText())
			return
		}
		c.Session.applyConfig(cfg)
		c.Good("Config " + real + " loaded")
	case "remove", "delete":
		real, ok := findConfigLocked(name)
		if ok {
			delete(configStore.items, real)
			_ = saveConfigsLocked()
		}
		configStore.mu.Unlock()
		if !ok {
			c.Err("No config called " + name + ". " + configListText())
			return
		}
		c.Err("Config " + real + " removed")
	default:
		configStore.mu.Unlock()
		c.Reply(configListText() + "  Use /.config save|load|remove <name>")
	}
}

func configNamesLocked() []string {
	names := make([]string, 0, len(configStore.items))
	for k := range configStore.items {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func configListText() string {
	configStore.mu.Lock()
	defer configStore.mu.Unlock()
	loadConfigsLocked()
	names := configNamesLocked()
	if len(names) == 0 {
		return "No saved configs yet (max 2)."
	}
	return fmt.Sprintf("Saved configs (%d/%d): %s.", len(names), maxConfigs, strings.Join(names, ", "))
}
