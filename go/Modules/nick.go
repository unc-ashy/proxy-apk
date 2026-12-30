package modules

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

const nickFormID uint32 = 0x4E49434B // "NICK"

type namedColor struct{ Name, Code string }

// Chat / clan colours (from the Lifeboat lists). Add more here if you want.
var Colors = []namedColor{
	{"Cyan", "§3"}, {"Orange", "§6"}, {"Pink", "§d"}, {"Yellow", "§e"},
	{"White", "§f"}, {"Red", "§c"}, {"Purple", "§5"}, {"Blue", "§9"},
	{"Aqua", "§b"}, {"Green", "§a"}, {"Rainbow", "rainbow"},
}

// Clans (from the Lifeboat list). Index 0 means "no clan".
var Clans = []string{
	"Default (No Clan)", "Axolotl", "Narwhal", "Capybara", "Octopus", "Fox",
	"Panda", "Shrimp", "Parrot", "Shark", "Lion", "Dolphin", "Rabbit",
}

// In-game name colours you can pick for a player.
var Ign = []namedColor{{"Default", ""}, {"Yellow", "§e"}, {"Purple", "§5"}}

type vipTag struct{ Label, Text, Code string }

// VIP ranks (from the Lifeboat VIP Tags menu). Index 0 means "no tag".
var Vips = []vipTag{
	{"None (Disable Tag)", "", ""},
	{"VIP (Cyan)", "VIP", "§b"},
	{"VIP (Gold)", "VIP", "§6"},
	{"VIP (Purple)", "VIP", "§5"},
	{"MVP (Pink)", "MVP", "§d"},
	{"MVP (Cyan)", "MVP", "§b"},
	{"VIP+", "VIP+", "§6"},
	{"GOAT", "GOAT", "§6"},
	{"PRO", "PRO", "§c"},
	{"ROYAL", "ROYAL", "§5"},
	{"ADEPT", "ADEPT", "§9"},
	{"HERO", "HERO", "§9"},
	{"ACE", "ACE", "§e"},
	{"STAR", "STAR", "§e"},
	{"VIP (Netherite Red)", "VIP", "§4"},
}

// Nick is a client-side look for one player. Only YOU see it.
type Nick struct {
	Target     string
	ChatColour string
	Clan       string // "" = none
	ClanColour string
	Vip        vipTag
	IgnColour  string // colour of the player's name ("" = default)
	Custom     string // custom nametag text shown instead of the real name ("" = real name)
	Grade      string // text shown in the grade brackets, e.g. "A" -> [A] ("" = no grade shown)
}

// DisplayName is the name shown for the player: the custom nametag if one was
// entered, otherwise the real name.
func (n Nick) DisplayName() string {
	if n.Custom != "" {
		return n.Custom
	}
	return n.Target
}

// bracketColour is the colour of the [ ] around the grade: §8 = dark grey (#555555).
// Use "§0" for pure black.
const bracketColour = "§8"

// gradeTag is the grade badge: dark grey brackets around an aqua grade, e.g. §8[§bA§8].
// Colour codes typed into the grade (&c etc.) only change the grade text, the brackets stay dark grey.
func (n Nick) gradeTag() string {
	if n.Grade == "" {
		return ""
	}
	return bracketColour + "[" + "§b" + n.Grade + bracketColour + "]§r "
}

// Tag is the text shown in front of the message: [Grade] [Clan] [RANK] Name
func (n Nick) Tag() string {
	var b strings.Builder
	b.WriteString(n.gradeTag())
	if n.Clan != "" {
		b.WriteString(colorize("["+n.Clan+"]", n.ClanColour))
		b.WriteString("§r ")
	}
	if n.Vip.Text != "" {
		b.WriteString(n.Vip.Code + "[" + n.Vip.Text + "]§r ")
	}
	b.WriteString("§r" + n.IgnColour + n.DisplayName() + "§r")
	return b.String()
}

func init() {
	Register(Command{
		Name:        ".nick",
		Description: "Change how a player looks in chat (colours, clan, rank)",
		Usage:       [][]Param{{}, {Lit("reset")}},
		Run: func(c *Context) {
			if len(c.Args) > 0 && strings.EqualFold(c.Args[0], "reset") {
				c.resetNicks()
				c.Reply("All nicks reset")
				return
			}
			players := c.PlayerNames()
			if len(players) == 0 {
				c.Reply("No players found yet")
				return
			}
			c.mu.Lock()
			c.nickPlayers = players
			c.mu.Unlock()
			sendNickForm(c.Session, players)
		},
	})
	RegisterForm(nickFormID, handleNickForm)
	RegisterServerHook(nickServerHook)
}

func sendNickForm(s *Session, players []string) {
	colorNames := make([]string, len(Colors))
	for i, c := range Colors {
		colorNames[i] = c.Code + c.Name
		if c.Code == "rainbow" {
			colorNames[i] = colorize(c.Name, "rainbow")
		}
	}
	vipNames := make([]string, len(Vips))
	for i, v := range Vips {
		vipNames[i] = v.Label
	}
	dd := func(text string, opts []string) map[string]any {
		return map[string]any{"type": "dropdown", "text": text, "options": opts, "default": 0}
	}
	form := map[string]any{
		"type":  "custom_form",
		"title": Aqua + "Nick",
		"content": []any{
			dd("User", players),
			dd("Chat Colour", colorNames),
			dd("Clan", Clans),
			dd("Clan Colour", colorNames),
			dd("VIP Rank", vipNames),
			dd("Name Colour (IGN)", []string{"Default", "§eYellow", "§5Purple"}),
			map[string]any{
				"type":        "input",
				"text":        "Custom nametag (the IGN shown for this user) - leave empty to keep their real name. Use & for colours, e.g. &bCool",
				"placeholder": "e.g. SuperMiner",
				"default":     "",
			},
			map[string]any{
				"type":        "input",
				"text":        "Grade shown in the [ ] before the name (replaces the letter, e.g. A -> [A]) - leave empty for no grade. Use & for colours, e.g. &cZ",
				"placeholder": "e.g. Z",
				"default":     "",
			},
		},
	}
	data, err := json.Marshal(form)
	if err != nil {
		return
	}
	_ = s.Client.WritePacket(&packet.ModalFormRequest{FormID: nickFormID, FormData: data})
}

func handleNickForm(s *Session, data []byte) {
	var raw []any
	if err := json.Unmarshal(data, &raw); err != nil || len(raw) < 6 {
		return
	}
	custom := ""
	if len(raw) > 6 {
		if t, ok := raw[6].(string); ok {
			custom = cleanNickText(t)
		}
	}
	grade := ""
	if len(raw) > 7 {
		if t, ok := raw[7].(string); ok {
			grade = cleanGradeText(t)
		}
	}
	idx := func(i int) int {
		f, _ := raw[i].(float64)
		return int(f)
	}
	s.mu.Lock()
	players := append([]string(nil), s.nickPlayers...)
	s.mu.Unlock()

	u, cc, cl, clc, v, ig := idx(0), idx(1), idx(2), idx(3), idx(4), idx(5)
	if u < 0 || u >= len(players) || cc < 0 || cc >= len(Colors) ||
		cl < 0 || cl >= len(Clans) || clc < 0 || clc >= len(Colors) ||
		v < 0 || v >= len(Vips) || ig < 0 || ig >= len(Ign) {
		return
	}
	n := Nick{
		Target:     players[u],
		ChatColour: Colors[cc].Code,
		ClanColour: Colors[clc].Code,
		Vip:        Vips[v],
		IgnColour:  Ign[ig].Code,
		Custom:     custom,
		Grade:      grade,
	}
	if cl > 0 {
		n.Clan = Clans[cl]
	}
	key := strings.ToLower(n.Target)
	s.mu.Lock()
	s.nicks[key] = n
	id, visible := s.entityIDs[key]
	s.mu.Unlock()
	if visible {
		s.setNameTag(id, n.Tag()) // changes the tag above their head right now
	}
	s.Reply("Nick set: " + n.Tag() + Aqua + "  (only you can see this; /.nick reset to clear)")
	if n.Grade != "" {
		s.Reply("Grade for " + n.Target + ": " + n.gradeTag())
	}
	if n.Custom != "" {
		s.Reply("Custom nametag for " + n.Target + ": " + n.DisplayName())
	}
}

// nickServerHook tracks the player list and rewrites chat lines.
func nickServerHook(s *Session, pk packet.Packet) packet.Packet {
	switch p := pk.(type) {
	case *packet.PlayerList:
		trackPlayerList(s, p)
	case *packet.AddPlayer:
		key := strings.ToLower(stripColors(p.Username))
		orig := p.Username
		if v, ok := p.EntityMetadata[protocol.EntityDataKeyName].(string); ok {
			orig = v
		}
		s.mu.Lock()
		s.entityIDs[key] = p.EntityRuntimeID
		s.entityNames[p.EntityRuntimeID] = key
		s.origTags[p.EntityRuntimeID] = orig
		n, has := s.nicks[key]
		s.mu.Unlock()
		if has {
			if p.EntityMetadata == nil {
				p.EntityMetadata = map[uint32]any{}
			}
			p.EntityMetadata[protocol.EntityDataKeyName] = n.Tag()
		}
	case *packet.SetActorData:
		s.mu.Lock()
		key, isPlayer := s.entityNames[p.EntityRuntimeID]
		n, has := s.nicks[key]
		s.mu.Unlock()
		if isPlayer {
			if v, ok := p.EntityMetadata[protocol.EntityDataKeyName].(string); ok {
				s.mu.Lock()
				s.origTags[p.EntityRuntimeID] = v
				s.mu.Unlock()
				if has {
					p.EntityMetadata[protocol.EntityDataKeyName] = n.Tag()
				}
			}
		}
	case *packet.Text:
		rewriteText(s, p)
	}
	return pk
}

func rewriteText(s *Session, p *packet.Text) {
	s.mu.Lock()
	nicks := make(map[string]Nick, len(s.nicks))
	for k, v := range s.nicks {
		nicks[k] = v
	}
	s.mu.Unlock()
	if len(nicks) == 0 {
		return
	}

	switch p.TextType {
	case packet.TextTypeChat, packet.TextTypeWhisper, packet.TextTypeAnnouncement:
		clean := strings.ToLower(stripColors(p.SourceName))
		for key, n := range nicks {
			if strings.Contains(clean, key) {
				p.SourceName = n.Tag()
				p.Message = colorize(p.Message, n.ChatColour)
				return
			}
		}
	case packet.TextTypeTranslation:
		if len(p.Parameters) >= 2 {
			clean := strings.ToLower(stripColors(p.Parameters[0]))
			for key, n := range nicks {
				if strings.Contains(clean, key) {
					p.Parameters[0] = n.Tag()
					p.Parameters[1] = colorize(p.Parameters[1], n.ChatColour)
					return
				}
			}
		}
	default:
		// Raw/system lines such as "<stuff> Name: message": replace everything
		// up to the first colon after the name with our tag.
		lower := strings.ToLower(p.Message)
		for key, n := range nicks {
			i := strings.Index(lower, key)
			if i < 0 {
				continue
			}
			j := strings.Index(p.Message[i:], ":")
			if j < 0 {
				continue
			}
			body := strings.TrimPrefix(p.Message[i+j+1:], " ")
			p.Message = n.Tag() + "§r: " + colorize(body, n.ChatColour)
			return
		}
	}
}

var rainbowCodes = []string{"§c", "§6", "§e", "§a", "§b", "§9", "§d"}

// colorize prefixes text with a colour code ("rainbow" cycles per letter).
func colorize(text, code string) string {
	if code == "" {
		return text
	}
	if code != "rainbow" {
		return code + text
	}
	var b strings.Builder
	i := 0
	for _, r := range stripColors(text) {
		if r == ' ' {
			b.WriteRune(r)
			continue
		}
		b.WriteString(rainbowCodes[i%len(rainbowCodes)])
		b.WriteRune(r)
		i++
	}
	return b.String()
}

func stripColors(s string) string {
	var b strings.Builder
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		if r[i] == '§' {
			i++
			continue
		}
		b.WriteRune(r[i])
	}
	return b.String()
}

// trackPlayerList reads the player list packet via reflection so it works with
// different gophertunnel versions (the packet layout changed between releases).
// Entries with a username are adds; entries without one are removals.
func trackPlayerList(s *Session, pk packet.Packet) {
	v := reflect.ValueOf(pk)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if f.Kind() != reflect.Slice {
			continue
		}
		for j := 0; j < f.Len(); j++ {
			e := f.Index(j)
			if e.Kind() == reflect.Ptr {
				e = e.Elem()
			}
			switch e.Kind() {
			case reflect.Array: // a bare UUID: removal
				if e.CanInterface() {
					s.removePlayer(fmt.Sprint(e.Interface()))
				}
			case reflect.Struct:
				u := e.FieldByName("UUID")
				if !u.IsValid() || !u.CanInterface() {
					continue
				}
				key := fmt.Sprint(u.Interface())
				name := e.FieldByName("Username")
				if name.IsValid() && name.Kind() == reflect.String && name.String() != "" {
					if x := e.FieldByName("XUID"); x.IsValid() && x.Kind() == reflect.String {
						s.noteXUID(key, name.String(), x.String()) // for /.joinalerts: tells NPCs from players
					}
					s.setPlayer(key, name.String())
				} else {
					s.removePlayer(key)
				}
			}
		}
	}
}

// setNameTag changes the name tag shown above an entity (client-side only).
func (s *Session) setNameTag(id uint64, tag string) {
	_ = s.Client.WritePacket(&packet.SetActorData{
		EntityRuntimeID: id,
		EntityMetadata:  map[uint32]any{protocol.EntityDataKeyName: tag},
	})
}

// resetNicks removes all nicks and restores the original name tags.
func (s *Session) resetNicks() {
	s.mu.Lock()
	restore := map[uint64]string{}
	for key := range s.nicks {
		if id, ok := s.entityIDs[key]; ok {
			restore[id] = s.origTags[id]
		}
	}
	s.nicks = map[string]Nick{}
	s.mu.Unlock()
	for id, tag := range restore {
		s.setNameTag(id, tag)
	}
}

// cleanNickText trims the typed nametag, turns & into the colour sign and
// limits the length.
func cleanNickText(t string) string {
	t = strings.TrimSpace(strings.ReplaceAll(t, "&", "§"))
	if r := []rune(t); len(r) > 32 {
		t = string(r[:32])
	}
	return t
}

// cleanGradeText is like cleanNickText but shorter (a grade is a letter or a
// few characters) and never contains brackets, so [ ] cannot be doubled.
func cleanGradeText(t string) string {
	t = strings.NewReplacer("[", "", "]", "").Replace(t)
	t = strings.TrimSpace(strings.ReplaceAll(t, "&", "§"))
	if r := []rune(t); len(r) > 16 {
		t = string(r[:16])
	}
	return t
}
