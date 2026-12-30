package modules

import (
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// /.friend on|off|list   - with it ON, middle-click a player to add them as a
// friend (middle-click again to remove). The combat modules (AutoSwitch,
// Reach, AutoCrit, Tracers) ignore friends. Friends are saved in friends.json.
// ---------------------------------------------------------------------------

const friendsFile = "friends.json"

var friendList = struct {
	mu     sync.Mutex
	loaded bool
	names  map[string]bool // lower case, colour codes removed
}{names: map[string]bool{}}

func friendKey(name string) string { return strings.ToLower(strings.TrimSpace(stripColors(name))) }

func loadFriendsLocked() {
	if friendList.loaded {
		return
	}
	friendList.loaded = true
	b, err := os.ReadFile(friendsFile)
	if err != nil {
		return
	}
	var names []string
	if json.Unmarshal(b, &names) == nil {
		for _, n := range names {
			friendList.names[friendKey(n)] = true
		}
	}
}

func saveFriendsLocked() {
	names := make([]string, 0, len(friendList.names))
	for n := range friendList.names {
		names = append(names, n)
	}
	sort.Strings(names)
	if b, err := json.MarshalIndent(names, "", "  "); err == nil {
		_ = os.WriteFile(friendsFile, b, 0o644)
	}
}

func isFriendName(name string) bool {
	friendList.mu.Lock()
	defer friendList.mu.Unlock()
	loadFriendsLocked()
	return friendList.names[friendKey(name)]
}

// toggleFriend adds or removes a friend and reports whether they are one now.
func toggleFriend(name string) bool {
	friendList.mu.Lock()
	defer friendList.mu.Unlock()
	loadFriendsLocked()
	k := friendKey(name)
	if friendList.names[k] {
		delete(friendList.names, k)
		saveFriendsLocked()
		return false
	}
	friendList.names[k] = true
	saveFriendsLocked()
	return true
}

func friendNames() []string {
	friendList.mu.Lock()
	defer friendList.mu.Unlock()
	loadFriendsLocked()
	out := make([]string, 0, len(friendList.names))
	for n := range friendList.names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func friendDetail() string {
	if n := len(friendNames()); n > 0 {
		return strconv.Itoa(n)
	}
	return ""
}

// entityIsFriend: is this entity a player on the friend list? s.mu must be held.
func (s *Session) entityIsFriend(rid uint64) bool {
	e, ok := s.ents[rid]
	if !ok || !strings.HasPrefix(e.kind, "player:") {
		return false
	}
	return isFriendName(strings.TrimPrefix(e.kind, "player:"))
}

func init() {
	Register(Command{
		Name:        ".friend",
		Description: "Middle-click a player to add / remove a friend (modules ignore friends)",
		Usage:       [][]Param{{}, {Lit("on")}, {Lit("off")}, {Lit("list")}},
		Run: func(c *Context) {
			arg := ""
			if len(c.Args) > 0 {
				arg = strings.ToLower(c.Args[0])
			}
			if arg == "list" {
				names := friendNames()
				if len(names) == 0 {
					c.Reply("No friends yet.")
				} else {
					c.Reply("Friends: " + strings.Join(names, ", "))
				}
				return
			}
			c.mu.Lock()
			on := !c.friendsOn
			switch arg {
			case "on":
				on = true
			case "off":
				on = false
			}
			c.friendsOn = on
			c.mu.Unlock()
			c.Toggled("Friend", friendDetail(), on)
		},
	})
	RegisterClientHook(friendHook)
}

// friendHook: middle click on a player = "pick entity" request.
func friendHook(s *Session, pk packet.Packet) packet.Packet {
	p, ok := pk.(*packet.ActorPickRequest)
	if !ok {
		return pk
	}
	s.mu.Lock()
	on := s.friendsOn
	name := ""
	if on {
		for id, e := range s.ents {
			if (e.uniq == p.EntityUniqueID || id == uint64(p.EntityUniqueID)) && strings.HasPrefix(e.kind, "player:") {
				name = stripColors(strings.TrimPrefix(e.kind, "player:"))
				break
			}
		}
	}
	s.mu.Unlock()
	if name == "" {
		return pk // friends off, or not a player: normal middle click
	}
	if toggleFriend(name) {
		s.Good("Added " + name + " as a friend")
	} else {
		s.Err("Removed " + name + " from your friends")
	}
	s.Refresh("Friend", friendDetail())
	return nil
}
