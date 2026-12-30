package modules

import (
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// /.ping on|off - live ping between the proxy and the server, shown as a row
// in the arraylist ("Ping 45ms", updated every second: green up to 80 ms,
// yellow up to 150 ms, red above).
//
// It is the round trip of the proxy <-> server connection (twice the one-way
// latency RakNet measures), not the ping from you to the proxy.
// ---------------------------------------------------------------------------

type pingState struct {
	on      bool
	running bool
}

func init() {
	Register(Command{
		Name:        ".ping",
		Description: "Show the live ping of the proxy to the server in the arraylist",
		Usage:       [][]Param{{}, {Lit("on")}, {Lit("off")}},
		Run: func(c *Context) {
			arg := ""
			if len(c.Args) > 0 {
				arg = strings.ToLower(c.Args[0])
			}
			c.mu.Lock()
			on := !c.ping.on
			switch arg {
			case "on":
				on = true
			case "off":
				on = false
			}
			c.ping.on = on
			start := on && !c.ping.running
			if start {
				c.ping.running = true
			}
			c.mu.Unlock()
			detail := ""
			if on {
				detail = pingDetail(c.Session.serverPing())
			}
			c.Toggled("Ping", detail, on)
			if start {
				go c.Session.pingLoop()
			}
		},
	})
}

// serverPing is the round trip proxy <-> server in ms (0 = not measured yet).
func (s *Session) serverPing() (ms int) {
	defer func() {
		if recover() != nil { // a connection type without latency info
			ms = 0
		}
	}()
	if s.Server == nil {
		return 0
	}
	return int((2 * s.Server.Latency()).Round(time.Millisecond) / time.Millisecond)
}

func pingDetail(ms int) string {
	if ms <= 0 {
		return "§7..."
	}
	col := "§a"
	switch {
	case ms > 150:
		col = "§c"
	case ms > 80:
		col = "§e"
	}
	return col + strconv.Itoa(ms) + "ms"
}

// pingLoop refreshes the row once a second while /.ping is on.
func (s *Session) pingLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for range t.C {
		s.mu.Lock()
		on := s.ping.on
		if !on {
			s.ping.running = false
		}
		s.mu.Unlock()
		s.hud.mu.Lock()
		dead := s.hud.dead
		s.hud.mu.Unlock()
		if !on {
			return
		}
		if dead {
			s.mu.Lock()
			s.ping.running = false
			s.mu.Unlock()
			return
		}
		s.Refresh("Ping", pingDetail(s.serverPing()))
	}
}
