package modules

// Reverse: a packet recorder for learning how another proxy / server works.
//
//	/.reverse on      arm the recorder
//	/.reverse off     stop it
//
// While it is ON, the first time you run a command that starts with "/?" (the
// command prefix of the proxy you are studying) a capture starts. Every packet
// in BOTH directions after that point is written to a text file in the
// "Captures" folder, until the time window ends (default 10 s), you run
// another "/?" command (which starts a fresh file) or you turn the module off.
//
// The packets are recorded BEFORE any other module of this proxy touches them
// (see revClient / revServer, called at the top of HandleClientPacket and
// HandleServerPacket), so the log shows what the other side really sent.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

const (
	revPrefix        = "/?"            // command prefix of the proxy being studied
	revDir           = "Captures"      // folder the logs are written to
	revAmbientWindow = 5 * time.Second // "normal traffic" = packet types seen this long before the command
	revMaxDump       = 4000            // longest struct dump kept per packet (characters)
)

// Packet types that are sent all the time and bury the interesting ones.
// Only skipped when "/.reverse filter on" is set.
var revNoise = map[string]bool{
	"PlayerAuthInput":             true,
	"MovePlayer":                  true,
	"MoveActorAbsolute":           true,
	"MoveActorDelta":              true,
	"SetActorMotion":              true,
	"LevelChunk":                  true,
	"SubChunk":                    true,
	"SubChunkRequest":             true,
	"NetworkChunkPublisherUpdate": true,
	"SetTime":                     true,
	"NetworkStackLatency":         true,
}

func init() {
	Register(Command{
		Name:        ".reverse",
		Description: "Record packets after a /? command (reverse engineering)",
		Usage: [][]Param{
			{Lit("on")}, {Lit("off")}, {Lit("status")}, {Lit("start")},
			{Lit("window"), IntArg("seconds")},
			{Lit("bytes"), IntArg("n")},
			{Lit("filter"), Lit("on")}, {Lit("filter"), Lit("off")},
		},
		Run: runReverse,
	})
}

// revState lives inside Session (field rev). The zero value is usable.
type revState struct {
	mu       sync.Mutex
	ready    bool
	on       bool
	filter   bool          // skip the noisy packet types above
	window   time.Duration // 0 = record until the next /? command or /.reverse off
	maxBytes int           // payload bytes printed per packet (0 = all)
	gen      int           // bumped for every capture, so old timers do nothing
	ambient  map[string]time.Time
	cur      *revCapture
}

type revCount struct{ c2s, s2c int }

type revCapture struct {
	file    *os.File
	w       *bufio.Writer
	path    string
	cmd     string
	start   time.Time
	count   int
	counts  map[string]*revCount
	fresh   map[string]bool // server packet types NOT seen in the seconds before the command
	ambient map[string]bool
	timer   *time.Timer
	lastPos [3]float32 // last position the client side sent
	lastAt  time.Time
}

func (r *revState) setup() {
	if r.ready {
		return
	}
	r.ready = true
	r.window = 10 * time.Second
	r.maxBytes = 2048
	r.ambient = map[string]time.Time{}
}

// ---------------------------------------------------------------- command

func runReverse(c *Context) {
	r := &c.rev
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setup()

	arg := ""
	if len(c.Args) > 0 {
		arg = strings.ToLower(c.Args[0])
	}
	switch arg {
	case "", "toggle":
		if r.on {
			r.turnOff(c.Session)
		} else {
			r.turnOn(c.Session)
		}
	case "on":
		r.turnOn(c.Session)
	case "start": // record now: needed when another proxy swallows the /? command
		if !r.on {
			r.turnOn(c.Session)
		}
		r.begin(c.Session, "manual")
	case "off":
		r.turnOff(c.Session)
	case "status":
		state := "OFF"
		if r.on {
			state = "ON, waiting for a " + revPrefix + " command"
		}
		if r.cur != nil {
			state = "ON, recording -> " + r.cur.path
		}
		win := "until the next " + revPrefix + " command"
		if r.window > 0 {
			win = r.window.String()
		}
		bytesTxt := "all"
		if r.maxBytes > 0 {
			bytesTxt = strconv.Itoa(r.maxBytes)
		}
		c.Reply(fmt.Sprintf("Reverse %s | window: %s | bytes/packet: %s | noise filter: %v", state, win, bytesTxt, r.filter))
	case "window":
		n, err := revArg(c.Args, 1)
		if err != nil || n < 0 || n > 3600 {
			c.Reply("Usage: /.reverse window <seconds>   (0 = until the next " + revPrefix + " command, max 3600)")
			return
		}
		r.window = time.Duration(n) * time.Second
		if n == 0 {
			c.Reply("Recording runs until the next " + revPrefix + " command or /.reverse off")
		} else {
			c.Reply(fmt.Sprintf("Recording window: %d s after each %s command", n, revPrefix))
		}
	case "bytes":
		n, err := revArg(c.Args, 1)
		if err != nil || n < 0 {
			c.Reply("Usage: /.reverse bytes <n>   (payload bytes printed per packet, 0 = all)")
			return
		}
		r.maxBytes = n
		c.Reply(fmt.Sprintf("Payload bytes per packet: %d", n))
	case "filter":
		if len(c.Args) < 2 {
			c.Reply("Usage: /.reverse filter on|off   (on = hide movement / chunk / time spam)")
			return
		}
		switch strings.ToLower(c.Args[1]) {
		case "on":
			r.filter = true
			c.Reply("Noise filter ON (movement, chunks, time and latency packets are skipped)")
		case "off":
			r.filter = false
			c.Reply("Noise filter OFF (every packet is recorded)")
		default:
			c.Reply("Usage: /.reverse filter on|off")
		}
	default:
		c.Reply("Usage: /.reverse on | off | status | window <s> | bytes <n> | filter on|off")
	}
}

func revArg(args []string, i int) (int, error) {
	if len(args) <= i {
		return 0, fmt.Errorf("missing")
	}
	return strconv.Atoi(args[i])
}

func (r *revState) turnOn(s *Session) {
	r.on = true
	s.Toggled("Reverse", "", true)
	s.Reply("Armed. Run a command starting with " + revPrefix + " on the other proxy; everything after it is saved to the " + revDir + " folder.")
}

func (r *revState) turnOff(s *Session) {
	r.finish(s, "module turned off")
	r.on = false
	s.Toggled("Reverse", "", false)
}

// ---------------------------------------------------------------- hooks

// revClient sees every client -> server packet, before anything else.
func revClient(s *Session, pk packet.Packet) {
	r := &s.rev
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setup()
	if !r.on {
		return
	}
	line := revLine(pk)
	if _, isCmd := pk.(*packet.CommandRequest); isCmd && revOurs(line) {
		return // one of this proxy's own commands: it never reaches the server
	}
	if strings.HasPrefix(line, revPrefix) {
		r.begin(s, line)
	}
	r.record("C->S", pk)
}

// revServer sees every server -> client packet, before anything else.
func revServer(s *Session, pk packet.Packet) {
	r := &s.rev
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setup()
	if !r.on {
		return
	}
	r.record("S->C", pk)
	r.ambient[revName(pk)] = time.Now()
}

// revLine returns the text the player typed, if pk carries one.
func revLine(pk packet.Packet) string {
	switch p := pk.(type) {
	case *packet.CommandRequest:
		return strings.TrimSpace(p.CommandLine)
	case *packet.Text:
		return strings.TrimSpace(p.Message)
	}
	return ""
}

// revOurs reports whether the line is a command registered in this proxy.
func revOurs(line string) bool {
	fields := strings.Fields(strings.TrimPrefix(line, "/"))
	if len(fields) == 0 {
		return false
	}
	_, ok := registry[strings.ToLower(fields[0])]
	return ok
}

// ---------------------------------------------------------------- recording

// begin starts a new capture file (closing the previous one). Lock held.
func (r *revState) begin(s *Session, line string) {
	r.finish(s, "new "+revPrefix+" command")

	now := time.Now()
	if err := os.MkdirAll(revDir, 0o755); err != nil {
		s.Err("Reverse: cannot create the " + revDir + " folder: " + err.Error())
		return
	}
	path := filepath.Join(revDir, fmt.Sprintf("reverse_%s_%s.log", now.Format("20060102_150405"), revSlug(line)))
	f, err := os.Create(path)
	if err != nil {
		s.Err("Reverse: cannot create the log file: " + err.Error())
		return
	}
	c := &revCapture{
		file:    f,
		w:       bufio.NewWriter(f),
		path:    path,
		cmd:     line,
		start:   now,
		counts:  map[string]*revCount{},
		fresh:   map[string]bool{},
		ambient: map[string]bool{},
	}
	for name, t := range r.ambient {
		if now.Sub(t) <= revAmbientWindow {
			c.ambient[name] = true
		}
	}
	win := "until the next command / off"
	if r.window > 0 {
		win = r.window.String()
	}
	fmt.Fprintf(c.w, "# reverse capture\n# command : %s\n# started : %s\n# window  : %s\n# payload : %s bytes per packet (hex of the re-encoded packet, without the packet header)\n# filter  : %v\n# NEW     : server packet type not seen in the %s before the command\n\n",
		line, now.Format(time.RFC3339), win, revBytesText(r.maxBytes), r.filter, revAmbientWindow)
	_ = c.w.Flush()

	r.cur = c
	r.gen++
	gen := r.gen
	if r.window > 0 {
		c.timer = time.AfterFunc(r.window, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.cur != nil && r.gen == gen {
				r.finish(s, "time window over")
			}
		})
	}
	s.Reply("Reverse: recording after \"" + line + "\" ...")
}

// record writes one packet to the current capture, if there is one. Lock held.
func (r *revState) record(dir string, pk packet.Packet) {
	c := r.cur
	if c == nil {
		return
	}
	name := revName(pk)
	if r.filter && revNoise[name] {
		return
	}
	cnt := c.counts[name]
	if cnt == nil {
		cnt = &revCount{}
		c.counts[name] = cnt
	}
	tag := ""
	if dir == "C->S" {
		cnt.c2s++
	} else {
		cnt.s2c++
		if !c.ambient[name] {
			c.fresh[name] = true
			tag = "  NEW"
		}
	}
	c.count++

	payload := revEncode(pk)
	fmt.Fprintf(c.w, "[+%6dms] #%d %s %s (id %d, %d bytes)%s\n", time.Since(c.start).Milliseconds(), c.count, dir, name, pk.ID(), len(payload), tag)
	if dir == "C->S" {
		c.hop(pk)
	}
	fmt.Fprintf(c.w, "  data: %s\n", revDump(pk))
	fmt.Fprintf(c.w, "  hex : %s\n\n", revHex(payload, r.maxBytes))
	_ = c.w.Flush()
}

// hop writes how far this position is from the previous one the client side sent.
func (c *revCapture) hop(pk packet.Packet) {
	var pos [3]float32
	tick := uint64(0)
	switch p := pk.(type) {
	case *packet.PlayerAuthInput:
		pos, tick = p.Position, p.Tick
	case *packet.MovePlayer:
		pos, tick = p.Position, p.Tick
	default:
		return
	}
	now := time.Now()
	if !c.lastAt.IsZero() {
		var sum float64
		for i := range pos {
			d := float64(pos[i] - c.lastPos[i])
			sum += d * d
		}
		fmt.Fprintf(c.w, "  hop : %.2f blocks, gap %.1f ms, tick %d\n", math.Sqrt(sum), float64(now.Sub(c.lastAt).Microseconds())/1000, tick)
	}
	c.lastPos, c.lastAt = pos, now
}

// finish closes the current capture and prints a summary. Lock held.
func (r *revState) finish(s *Session, why string) {
	c := r.cur
	if c == nil {
		return
	}
	r.cur = nil
	if c.timer != nil {
		c.timer.Stop()
	}

	names := make([]string, 0, len(c.counts))
	for n := range c.counts {
		names = append(names, n)
	}
	sort.Strings(names)

	fmt.Fprintf(c.w, "===== summary (%s): %d packets =====\n", why, c.count)
	var fresh []string
	for _, n := range names {
		cnt := c.counts[n]
		note := ""
		if c.fresh[n] {
			note = "   <- NEW after the command"
			fresh = append(fresh, n)
		}
		fmt.Fprintf(c.w, "%-34s C->S %-5d S->C %-5d%s\n", n, cnt.c2s, cnt.s2c, note)
	}
	_ = c.w.Flush()
	_ = c.file.Close()

	s.Reply(fmt.Sprintf("Reverse: saved %d packets -> %s", c.count, c.path))
	if len(fresh) > 0 {
		if len(fresh) > 10 {
			fresh = append(fresh[:10], "...")
		}
		s.Reply("New packet types after the command: " + strings.Join(fresh, ", "))
	}
}

// ---------------------------------------------------------------- helpers

func revName(pk packet.Packet) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", pk), "*packet.")
}

// revEncode re-encodes the decoded packet (payload only, no packet header).
func revEncode(pk packet.Packet) (b []byte) {
	defer func() {
		if recover() != nil {
			b = nil
		}
	}()
	buf := bytes.NewBuffer(nil)
	pk.Marshal(protocol.NewWriter(buf, 0))
	return buf.Bytes()
}

// revDump prints the packet's fields. Optional fields can show up as {} here;
// the hex line is the exact data.
func revDump(pk packet.Packet) (out string) {
	defer func() {
		if recover() != nil {
			out = "(could not print)"
		}
	}()
	if b, err := json.Marshal(pk); err == nil {
		out = string(b)
	} else {
		out = fmt.Sprintf("%+v", pk)
	}
	if len(out) > revMaxDump {
		out = out[:revMaxDump] + fmt.Sprintf(" ... (+%d characters)", len(out)-revMaxDump)
	}
	return out
}

func revHex(b []byte, max int) string {
	extra := 0
	if max > 0 && len(b) > max {
		extra = len(b) - max
		b = b[:max]
	}
	var sb strings.Builder
	for i, x := range b {
		if i > 0 {
			sb.WriteByte(' ')
		}
		fmt.Fprintf(&sb, "%02x", x)
	}
	if extra > 0 {
		fmt.Fprintf(&sb, " ... (+%d more bytes)", extra)
	}
	return sb.String()
}

func revBytesText(n int) string {
	if n <= 0 {
		return "all"
	}
	return strconv.Itoa(n)
}

// revSlug makes the command usable inside a file name.
func revSlug(line string) string {
	s := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, strings.TrimPrefix(line, "/"))
	if len(s) > 24 {
		s = s[:24]
	}
	return s
}