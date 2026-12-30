package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Status is the outcome of Resolve for a player who joins the proxy.
type Status int

const (
	StatusOK         Status = iota // connect the player (use Account / Token)
	StatusNeedVerify               // kick the player with Code
	StatusNoAccount                // verified, but no account is selected on the site
	StatusRejected                 // no Xbox ID, cannot be verified
)

// Resolution tells the proxy what to do with a joining player.
type Resolution struct {
	Status      Status
	Code        string // StatusNeedVerify: the 6-character code to show
	User        string // the site user the player is verified for
	AccountID   string
	AccountName string
	Token       []byte // the selected account's stored token (JSON)
}

// Resolve is called for every player that joins the proxy. xuid and gamertag
// come from the player's own Xbox login, so they cannot be faked.
//
// Not verified: the player gets a code (the same code on every join until it
// is used or expires). Verified: the selected account of their site user.
func (s *Server) Resolve(xuid, gamertag string) Resolution {
	if xuid == "" {
		return Resolution{Status: StatusRejected}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, u := range s.d.Users {
		for _, p := range u.Players {
			if p.XUID != xuid {
				continue
			}
			for _, a := range u.Accounts {
				if a.Selected {
					return Resolution{
						Status: StatusOK, User: name, AccountID: a.ID, AccountName: a.Name,
						Token: append([]byte(nil), a.Token...),
					}
				}
			}
			return Resolution{Status: StatusNoAccount, User: name}
		}
	}
	return Resolution{Status: StatusNeedVerify, Code: s.codeForLocked(xuid, gamertag)}
}

func (s *Server) codeForLocked(xuid, name string) string {
	now := time.Now()
	if c, ok := s.codeOf[xuid]; ok {
		if p := s.codes[c]; p != nil && now.Before(p.exp) {
			p.name = name
			return c
		}
		delete(s.codes, c)
		delete(s.codeOf, xuid)
	}
	if len(s.codes) > 1000 { // forget expired codes
		for c, p := range s.codes {
			if now.After(p.exp) {
				delete(s.codes, c)
				delete(s.codeOf, p.xuid)
			}
		}
	}
	for {
		c := randomCode(6)
		if _, taken := s.codes[c]; taken {
			continue
		}
		s.codes[c] = &pending{xuid: xuid, name: name, exp: now.Add(CodeTTL)}
		s.codeOf[xuid] = c
		return c
	}
}

// UpdateToken stores a refreshed token for an account (Microsoft hands out a
// new refresh token from time to time).
func (s *Server) UpdateToken(user, accountID string, token []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.d.Users[user]
	if u == nil {
		return
	}
	for _, a := range u.Accounts {
		if a.ID == accountID {
			a.Token = json.RawMessage(append([]byte(nil), token...))
			s.saveLocked()
			return
		}
	}
}

// SiteURL is what the in-game kick message tells the player to open.
func (s *Server) SiteURL() string { return s.opt.SiteURL }

// ---- files ----

func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

// writeFileAtomic writes next to the target and renames, so a crash never
// leaves half a file. The file holds Microsoft tokens: owner-only (0600).
func writeFileAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
