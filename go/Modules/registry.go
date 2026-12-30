// Package modules holds the proxy's custom commands and hooks. Add a new file
// in this folder that calls Register / RegisterServerHook / RegisterForm /
// OnJoinHook in init() and it is picked up automatically.
package modules

import (
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Minecraft colour codes.
const (
	Aqua  = "§b"
	Reset = "§r"

	// Chat messages are italic: green = on / done, red = off / error,
	// yellow = information.
	ChatGreen  = "§o§a"
	ChatRed    = "§o§c"
	ChatYellow = "§o§e"
)

// Session is one connected player.
type Session struct {
	Client    *minecraft.Conn
	Server    *minecraft.Conn // upstream connection (for extra packets like SubChunkRequest)
	RuntimeID uint64
	Own       bool // true only for your own server profile (see config.json)

	world *World
	mine  mineState
	pos   [3]float32 // last known eye position from PlayerAuthInput

	mu          sync.Mutex
	flags       map[string]bool
	players     map[string]string // player-list UUID -> username
	nicks       map[string]Nick   // lowercase real name -> nick
	nickPlayers []string          // players shown in the last /.nick form

	entityIDs   map[string]uint64 // lowercase username -> entity runtime ID
	entityNames map[uint64]string // entity runtime ID -> lowercase username
	origTags    map[uint64]string // original name tag the server set

	// Toast-style notifications (see Notify).
	notifyMu  sync.Mutex
	notifyGen uint64

	// Auto-disconnect when health drops to this value or below (0 = off).
	disconnectAt float32
	lastHealth   float32

	// Anticheat disabler state (see disabler.go). Lazy-init, on by default.
	disablerSt *disablerState

	// /.coordinates realtime HUD and /.tpfly target.
	showCoords  bool
	tpFlyOn     bool
	tpFlyTarget [3]float64

	// Grade miner (grade.go): state, tracked inventory, tracked entities.
	grade     gradeState
	inv       invState
	ents      map[uint64]*entInfo
	itemNames map[int32]string
	// Last CommandRequest the real client sent. Used as a template so the
	// proxy can send /spawn, /sell ... with a valid command origin.
	cmdTpl *packet.CommandRequest

	// Auto-crit (autocrit.go).
	autoCrit  bool
	forceCrit bool // /.forcecrit: every hit crits, on the ground too
	lastInput *packet.PlayerAuthInput

	// Combat modules: autoswitch.go, velocity.go, jumpreset.go, reach.go, friend.go.
	asw         autoSwitchState
	vel         velocityState
	ajr         jumpResetState
	rch         reachState
	ping        pingState
	sprint      sprintState
	us          userSpec
	quiet       atomic.Bool // /.config load replays commands without chat lines and pop-ups
	friendsOn   bool
	lastCritHop time.Time

	// Tracers (tracers.go).
	tracers     bool
	tracerRange int
	tracerTick  int

	// On-screen HUD: arraylist + notifications (hud.go).
	hud hudState

	// Baritone-style vein miner (baritone.go).
	bm bmState

	// /.joinalerts: when each player was first seen (joinalerts.go).
	ja joinAlertState

	// /.reverse packet recorder (reverse.go).
	rev revState
}

func NewSession(client, server *minecraft.Conn, runtimeID uint64, own bool) *Session {
	return &Session{
		Client:    client,
		Server:    server,
		RuntimeID: runtimeID,
		Own:       own,
		world:     newWorld(),
		mine:      newMineState(),
		flags:     map[string]bool{},
		players:   map[string]string{},
		nicks:     map[string]Nick{},

		entityIDs:   map[string]uint64{},
		entityNames: map[uint64]string{},
		origTags:    map[uint64]string{},

		asw:       newAutoSwitchState(),
		vel:       velocityState{h: 100, v: 100, chance: 100},
		ajr:       jumpResetState{chance: 100},
		rch:       reachState{rangeBlocks: 6},
		grade:     newGradeState(),
		bm:        newBMState(),
		ents:      map[uint64]*entInfo{},
		itemNames: map[int32]string{},
	}
}

// Toggle flips a named on/off flag and returns the new state.
func (s *Session) Toggle(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flags[name] = !s.flags[name]
	return s.flags[name]
}

// say sends one chat line only to the player, in the given italic colour.
// Nothing is sent while the arraylist is off (/.arraylist off hides every
// proxy message and the HUD; the modules keep working).
func (s *Session) say(base, msg string) {
	if s.hud.isHidden() || s.quiet.Load() {
		return
	}
	// text written for the old aqua style: keep it in the message colour
	msg = strings.NewReplacer("§b", base, "§r", base).Replace(msg)
	_ = s.Client.WritePacket(&packet.Text{
		TextType: packet.TextTypeRaw,
		Message:  base + msg + Reset,
	})
}

// Reply sends an information line (yellow italic).
func (s *Session) Reply(msg string) { s.say(ChatYellow, msg) }

// Good sends a success / "turned on" line (green italic).
func (s *Session) Good(msg string) { s.say(ChatGreen, msg) }

// Err sends an error / "turned off" line (red italic).
func (s *Session) Err(msg string) { s.say(ChatRed, msg) }

// Toggled reports a module switching on (green) or off (red): chat line,
// arraylist row and the short pop-up. detail is the grey value shown behind
// the name in the arraylist (e.g. "100%").
func (s *Session) Toggled(name, detail string, on bool) {
	if on {
		s.Good(name + " ON")
	} else {
		s.Err(name + " OFF")
	}
	s.Notify(hudFeature(name, detail), on)
}

// Refresh updates the arraylist row of a module that is on (its values changed).
func (s *Session) Refresh(name, detail string) { s.hudUpdate(hudFeature(name, detail)) }

// ReplyLines sends several chat lines (only to the player), one message each.
func (s *Session) ReplyLines(lines []string) {
	for _, l := range lines {
		s.Reply(l)
	}
}

// WriteServer sends a packet to the upstream server (no-op if Server is nil).
func (s *Session) WriteServer(pk packet.Packet) {
	if s.Server != nil {
		_ = s.Server.WritePacket(pk)
	}
}

func (s *Session) setPlayer(uuid, name string) {
	s.mu.Lock()
	_, existed := s.players[uuid]
	s.players[uuid] = name
	s.mu.Unlock()
	if !existed {
		s.playerJoined(uuid, name)
	}
}

func (s *Session) removePlayer(uuid string) {
	s.mu.Lock()
	name, existed := s.players[uuid]
	delete(s.players, uuid)
	s.mu.Unlock()
	if existed {
		s.playerLeft(uuid, name)
	}
}

// PlayerNames returns the current player list (colour codes stripped, sorted).
func (s *Session) PlayerNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, n := range s.players {
		n = stripColors(n)
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return out
}

type Context struct {
	*Session
	Args []string
}

type Command struct {
	Name        string // without the leading slash, e.g. ".test"
	Description string
	Run         func(*Context)
	// Usage lists the argument layouts shown by the game's "/" auto-complete,
	// e.g. "/.mine ticks <n: int>". Each entry is one overload. Leave empty for
	// a command without arguments.
	Usage [][]Param
}

// Param is one argument of a command overload (see Command.Usage).
type Param struct {
	Name     string
	Literal  bool   // fixed word the player types (shown as an option)
	Kind     uint32 // for typed arguments: int / float / string
	Optional bool
}

// Lit is a fixed word such as "ticks" in "/.mine ticks <n>".
func Lit(name string) Param { return Param{Name: name, Literal: true} }

// IntArg / FloatArg / StrArg are typed arguments such as <n: int>.
func IntArg(name string) Param { return Param{Name: name, Kind: uint32(protocol.CommandArgTypeInt)} }
func FloatArg(name string) Param {
	return Param{Name: name, Kind: uint32(protocol.CommandArgTypeFloat)}
}
func StrArg(name string) Param {
	return Param{Name: name, Kind: uint32(protocol.CommandArgTypeString)}
}

var (
	registry   = map[string]Command{}
	serverHook []func(*Session, packet.Packet) packet.Packet
	clientHook []func(*Session, packet.Packet) packet.Packet
	forms      = map[uint32]func(*Session, []byte){}
	joinHooks  []func(*Session)
)

func Register(c Command) { registry[strings.ToLower(c.Name)] = c }

// RegisterServerHook sees every packet going server -> client. Return the
// (possibly modified) packet, or nil to drop it.
func RegisterServerHook(h func(*Session, packet.Packet) packet.Packet) {
	serverHook = append(serverHook, h)
}

// RegisterClientHook sees every packet going client -> server. Return the
// (possibly modified) packet, or nil to drop it.
func RegisterClientHook(h func(*Session, packet.Packet) packet.Packet) {
	clientHook = append(clientHook, h)
}

// RegisterForm handles responses to a form this proxy sent with the given ID.
func RegisterForm(id uint32, h func(*Session, []byte)) { forms[id] = h }

// OnJoinHook runs once when the player has spawned in the server.
func OnJoinHook(h func(*Session)) { joinHooks = append(joinHooks, h) }

func OnJoin(s *Session) {
	for _, h := range joinHooks {
		h(s)
	}
}

// Handle runs the command if it is one of ours.
func Handle(s *Session, line string) bool {
	fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "/"))
	if len(fields) == 0 {
		return false
	}
	cmd, ok := registry[strings.ToLower(fields[0])]
	if !ok {
		return false
	}
	cmd.Run(&Context{Session: s, Args: fields[1:]})
	return true
}

// HandleClientPacket inspects client -> server packets. Returns true if the
// packet was ours and must NOT be forwarded to the server.
func HandleClientPacket(s *Session, pk packet.Packet) bool {
	revClient(s, pk) // /.reverse: record the raw packet first
	for _, h := range clientHook {
		if h(s, pk) == nil {
			return true
		}
	}
	switch p := pk.(type) {
	case *packet.CommandRequest:
		tpl := *p
		s.mu.Lock()
		s.cmdTpl = &tpl
		s.mu.Unlock()
		return Handle(s, p.CommandLine)
	case *packet.ModalFormResponse:
		h, ok := forms[p.FormID]
		if !ok {
			return false
		}
		if data, set := p.ResponseData.Value(); set {
			h(s, data)
		}
		return true
	case *packet.ClientCacheStatus:
		// Force cache off so the proxy receives full LevelChunk / SubChunk
		// payloads (needed by /.mine). The real client may still use cache
		// toward us; we only care about the server→proxy path.
		log.Printf("[proxy] ClientCacheStatus from client enabled=%v → forcing false", p.Enabled)
		p.Enabled = false
	}
	return false
}

// HandleServerPacket inspects server -> client packets. Returns nil to drop.
func HandleServerPacket(s *Session, pk packet.Packet) packet.Packet {
	revServer(s, pk) // /.reverse: record the raw packet first
	if ac, ok := pk.(*packet.AvailableCommands); ok {
		injectCommands(ac)
	}
	for _, h := range serverHook {
		if pk = h(s, pk); pk == nil {
			return nil
		}
	}
	return pk
}

// injectCommands adds our commands to the server's list so they show up when
// the player types "/". Descriptions are aqua.
func injectCommands(pk *packet.AvailableCommands) {
	existing := map[string]bool{}
	for _, c := range pk.Commands {
		existing[strings.ToLower(c.Name)] = true
	}
	literalEnum := map[string]uint32{} // option word -> index in pk.Enums
	for _, c := range registry {
		if existing[strings.ToLower(c.Name)] {
			continue
		}
		pk.Commands = append(pk.Commands, protocol.Command{
			Name:            c.Name,
			Description:     Aqua + c.Description,
			PermissionLevel: 0,              // 0 = any player
			AliasesOffset:   math.MaxUint32, // no aliases
			Overloads:       buildOverloads(pk, literalEnum, c.Usage),
		})
	}
}

// buildOverloads turns Command.Usage into protocol overloads. Literal words
// become one-value enums appended to the packet's enum tables (existing
// entries and their indices are left untouched).
func buildOverloads(pk *packet.AvailableCommands, literalEnum map[string]uint32, usage [][]Param) []protocol.CommandOverload {
	if len(usage) == 0 {
		return []protocol.CommandOverload{{Parameters: []protocol.CommandParameter{}}}
	}
	out := make([]protocol.CommandOverload, 0, len(usage))
	for _, ps := range usage {
		params := make([]protocol.CommandParameter, 0, len(ps))
		for _, p := range ps {
			cp := protocol.CommandParameter{Name: p.Name, Optional: p.Optional}
			if p.Literal {
				idx, ok := literalEnum[p.Name]
				if !ok {
					valIdx := uint32(len(pk.EnumValues))
					pk.EnumValues = append(pk.EnumValues, p.Name)
					idx = uint32(len(pk.Enums))
					pk.Enums = append(pk.Enums, protocol.CommandEnum{Type: p.Name, ValueIndices: []uint32{valIdx}})
					literalEnum[p.Name] = idx
				}
				cp.Type = uint32(protocol.CommandArgValid) | uint32(protocol.CommandArgEnum) | idx
			} else {
				cp.Type = uint32(protocol.CommandArgValid) | p.Kind
			}
			params = append(params, cp)
		}
		out = append(out, protocol.CommandOverload{Parameters: params})
	}
	return out
}