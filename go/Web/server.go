// Package web hosts the Ace website (Web/ace.html) and the API behind it.
//
// What it does:
//
//   - People sign in to the site and link up to 10 Microsoft accounts with
//     Microsoft's own device-code sign-in (3 minute timer). One account is
//     "selected".
//   - When a player joins the proxy, Resolve() decides what happens:
//     not verified  -> the player is kicked with a 6-character code
//     verified      -> the player is connected to the server as the selected account
//   - The player types the code on the site's "Verify ID" page. That links the
//     player's Xbox ID (XUID, proven by the Xbox login of the Minecraft client)
//     to the site user, so the next join goes through.
//
// The package only uses the standard library. The Microsoft sign-in itself is
// supplied by the caller (Options.Start), see Auth/account.go.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed ace.html
var aceHTML string

const (
	// CodeTTL is how long a verification code stays valid.
	CodeTTL = 10 * time.Minute

	flowTTL    = 180 * time.Second // the 3 minute add-account timer
	sessionTTL = 30 * 24 * time.Hour
	maxPlayers = 5 // Minecraft accounts one site user can verify
)

// ---- Microsoft sign-in (provided by the caller) ----

// Result is a finished Microsoft login.
type Result struct {
	Name  string // gamertag
	XUID  string
	Token []byte // the account's token (JSON), stored as-is
}

// Device is a started device-code login: show Code and URI to the user, then
// Wait blocks until they signed in (or ctx ends).
type Device struct {
	Code    string
	URI     string
	Expires time.Duration
	Wait    func(ctx context.Context) (Result, error)
}

// StartFunc starts a device-code login.
type StartFunc func(ctx context.Context) (Device, error)

// Options configures the server.
type Options struct {
	Listen      string   // "0.0.0.0:8080"
	ProxyIP     string   // address players type in Minecraft; "" = the host the site was opened on
	SiteURL     string   // what the in-game kick message tells players to open
	TLSCert     string   // optional: serve https
	TLSKey      string   //
	StorePath   string   // where users, accounts and sessions are saved
	Logins      []string // sha256 hex of "username:password" (lower-case username)
	MaxAccounts int      // per user, default 10
	TrustProxy  bool     // read the client IP from X-Forwarded-For (only behind your own reverse proxy)
	Start       StartFunc
}

// ---- stored data ----

type Account struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	XUID     string          `json:"xuid"`
	Token    json.RawMessage `json:"token"`
	Selected bool            `json:"selected"`
	Added    time.Time       `json:"added"`
}

type Player struct {
	XUID string    `json:"xuid"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

type User struct {
	Accounts []*Account `json:"accounts"`
	Players  []Player   `json:"players"` // verified Minecraft players
}

type sessionRec struct {
	User string    `json:"user"`
	Exp  time.Time `json:"exp"`
}

type data struct {
	Users    map[string]*User      `json:"users"`
	Sessions map[string]sessionRec `json:"sessions"` // sha256(token) -> session
}

// ---- in-memory state ----

type flow struct {
	id      string
	user    string
	status  string // pending | done | expired
	account string
	cancel  context.CancelFunc
	created time.Time
}

type pending struct {
	xuid string
	name string
	exp  time.Time
}

type window struct {
	n     int
	until time.Time
}

// Server is the website + the join gate for the proxy.
type Server struct {
	opt Options

	mu        sync.Mutex
	d         data
	flows     map[string]*flow
	userFlow  map[string]string
	codes     map[string]*pending // code -> player
	codeOf    map[string]string   // xuid -> code
	loginBad  map[string]*window  // per IP
	verifyBad map[string]*window  // per user
}

// New loads (or creates) the store and returns a server. Call ListenAndServe.
func New(opt Options) (*Server, error) {
	if opt.MaxAccounts <= 0 {
		opt.MaxAccounts = 10
	}
	if opt.StorePath == "" {
		opt.StorePath = "Auth/ace.json"
	}
	s := &Server{
		opt:       opt,
		flows:     map[string]*flow{},
		userFlow:  map[string]string{},
		codes:     map[string]*pending{},
		codeOf:    map[string]string{},
		loginBad:  map[string]*window{},
		verifyBad: map[string]*window{},
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// ListenAndServe serves the site until the process ends.
func (s *Server) ListenAndServe() error {
	srv := &http.Server{
		Addr:              s.opt.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	if s.opt.TLSCert != "" && s.opt.TLSKey != "" {
		return srv.ListenAndServeTLS(s.opt.TLSCert, s.opt.TLSKey)
	}
	return srv.ListenAndServe()
}

// Handler is the whole site (page + /api).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handlePage)
	mux.HandleFunc("GET /index.html", s.handlePage)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/auth/logout", s.authed(s.handleLogout))
	mux.HandleFunc("GET /api/accounts", s.authed(s.handleAccounts))
	mux.HandleFunc("POST /api/accounts/device-code", s.authed(s.handleDeviceStart))
	mux.HandleFunc("GET /api/accounts/device-code/{id}", s.authed(s.handleDevicePoll))
	mux.HandleFunc("POST /api/accounts/{id}/select", s.authed(s.handleSelect))
	mux.HandleFunc("DELETE /api/accounts/{id}", s.authed(s.handleRemove))
	mux.HandleFunc("GET /api/verify/status", s.authed(s.handleVerifyStatus))
	mux.HandleFunc("POST /api/verify", s.authed(s.handleVerify))
	return secure(mux)
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; "+
			"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; "+
			"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		next.ServeHTTP(w, r)
	})
}

// ---- the page ----

var hashRe = regexp.MustCompile(`hash:'[0-9a-fA-F]*'`)

func jsString(v string) string {
	b, _ := json.Marshal(v) // escapes <, > and & too
	return string(b)
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	ip := s.opt.ProxyIP
	if ip == "" {
		ip = r.Host
		if h, _, err := net.SplitHostPort(ip); err == nil {
			ip = h
		}
	}
	page := aceHTML
	page = strings.Replace(page, "proxyIp:'play.aceproxy.net'", "proxyIp:"+jsString(ip), 1)
	page = strings.Replace(page, "live:''", "live:'/api'", 1) // leave demo mode
	page = hashRe.ReplaceAllString(page, "hash:''")           // the demo password hash never leaves the server
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(page))
}

// ---- small helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "Bad request.")
		return false
	}
	return true
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32 symbols, no 0/O/1/I

func randomCode(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = codeAlphabet[b[i]&31]
	}
	return string(b)
}

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *Server) clientIP(r *http.Request) string {
	if s.opt.TrustProxy {
		if f := r.Header.Get("X-Forwarded-For"); f != "" {
			return strings.TrimSpace(strings.Split(f, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---- rate limits (wrong passwords / wrong codes) ----

func (s *Server) limitedLocked(m map[string]*window, key string, limit int) bool {
	w := m[key]
	return w != nil && time.Now().Before(w.until) && w.n >= limit
}

func (s *Server) failLocked(m map[string]*window, key string, dur time.Duration) {
	now := time.Now()
	if len(m) > 5000 {
		for k, w := range m {
			if now.After(w.until) {
				delete(m, k)
			}
		}
	}
	w := m[key]
	if w == nil || now.After(w.until) {
		w = &window{until: now.Add(dur)}
		m[key] = w
	}
	w.n++
}

// ---- persistence ----

func (s *Server) load() error {
	s.d = data{Users: map[string]*User{}, Sessions: map[string]sessionRec{}}
	b, err := readFile(s.opt.StorePath)
	if err != nil {
		return nil // first start
	}
	if err := json.Unmarshal(b, &s.d); err != nil {
		return fmt.Errorf("%s: %w", s.opt.StorePath, err)
	}
	if s.d.Users == nil {
		s.d.Users = map[string]*User{}
	}
	if s.d.Sessions == nil {
		s.d.Sessions = map[string]sessionRec{}
	}
	now := time.Now()
	for k, ses := range s.d.Sessions {
		if now.After(ses.Exp) {
			delete(s.d.Sessions, k)
		}
	}
	return nil
}

func (s *Server) saveLocked() {
	b, err := json.MarshalIndent(&s.d, "", "  ")
	if err == nil {
		err = writeFileAtomic(s.opt.StorePath, b)
	}
	if err != nil {
		log.Printf("[web] could not save %s: %v", s.opt.StorePath, err)
	}
}

func (s *Server) userLocked(name string) *User {
	u := s.d.Users[name]
	if u == nil {
		u = &User{}
		s.d.Users[name] = u
	}
	return u
}

// ---- sign in ----

func (s *Server) checkLogin(user, password string) bool {
	want := sha256hex(user + ":" + password)
	ok := 0
	for _, l := range s.opt.Logins {
		ok |= subtle.ConstantTimeCompare([]byte(want), []byte(strings.ToLower(strings.TrimSpace(l))))
	}
	return ok == 1
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	s.mu.Lock()
	blocked := s.limitedLocked(s.loginBad, ip, 10)
	s.mu.Unlock()
	if blocked {
		writeErr(w, http.StatusTooManyRequests, "Too many attempts. Wait a few minutes.")
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	user := strings.ToLower(strings.TrimSpace(in.Username))
	if user == "" || len(user) > 64 || len(in.Password) > 256 || !s.checkLogin(user, in.Password) {
		s.mu.Lock()
		s.failLocked(s.loginBad, ip, 5*time.Minute)
		s.mu.Unlock()
		writeErr(w, http.StatusUnauthorized, "Wrong username or password.")
		return
	}
	token := randomHex(32)
	s.mu.Lock()
	delete(s.loginBad, ip)
	now := time.Now()
	for k, ses := range s.d.Sessions {
		if now.After(ses.Exp) {
			delete(s.d.Sessions, k)
		}
	}
	s.d.Sessions[sha256hex(token)] = sessionRec{User: user, Exp: now.Add(sessionTTL)}
	s.userLocked(user)
	s.saveLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (s *Server) authed(next func(w http.ResponseWriter, r *http.Request, user string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			writeErr(w, http.StatusUnauthorized, "Please sign in again.")
			return
		}
		s.mu.Lock()
		ses, ok := s.d.Sessions[sha256hex(tok)]
		if ok && time.Now().After(ses.Exp) {
			delete(s.d.Sessions, sha256hex(tok))
			ok = false
		}
		s.mu.Unlock()
		if !ok {
			writeErr(w, http.StatusUnauthorized, "Please sign in again.")
			return
		}
		next(w, r, ses.User)
	}
}


func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	user := strings.ToLower(strings.TrimSpace(in.Username))
	if user == "" || len(user) > 64 || len(in.Password) < 4 || len(in.Password) > 256 {
		writeErr(w, http.StatusBadRequest, "Invalid username or password (min 4 chars).")
		return
	}
	hash := sha256hex(user + ":" + in.Password)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.opt.Logins {
		if strings.EqualFold(strings.TrimSpace(l), hash) {
			writeErr(w, http.StatusConflict, "Account already exists.")
			return
		}
	}
	s.opt.Logins = append(s.opt.Logins, hash)
	s.userLocked(user)
	s.saveLocked()
	writeJSON(w, http.StatusOK, map[string]string{"ok": "registered"})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, _ string) {
	s.mu.Lock()
	delete(s.d.Sessions, sha256hex(bearer(r)))
	s.saveLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- accounts ----

type accountView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Selected bool   `json:"selected"`
}

func (s *Server) handleAccounts(w http.ResponseWriter, _ *http.Request, user string) {
	s.mu.Lock()
	out := []accountView{}
	if u := s.d.Users[user]; u != nil {
		for _, a := range u.Accounts {
			out = append(out, accountView{a.ID, a.Name, a.Selected})
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request, user string) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.d.Users[user]
	found := false
	if u != nil {
		for _, a := range u.Accounts {
			if a.ID == id {
				found = true
			}
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "That account no longer exists.")
		return
	}
	for _, a := range u.Accounts {
		a.Selected = a.ID == id
	}
	s.saveLocked()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRemove(w http.ResponseWriter, r *http.Request, user string) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.d.Users[user]
	if u == nil {
		writeErr(w, http.StatusNotFound, "That account no longer exists.")
		return
	}
	keep := u.Accounts[:0]
	removed, wasSelected := false, false
	for _, a := range u.Accounts {
		if a.ID == id {
			removed, wasSelected = true, a.Selected
			continue
		}
		keep = append(keep, a)
	}
	if !removed {
		writeErr(w, http.StatusNotFound, "That account no longer exists.")
		return
	}
	u.Accounts = keep
	if wasSelected && len(u.Accounts) > 0 {
		u.Accounts[0].Selected = true
	}
	s.saveLocked()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// addAccountLocked stores a finished login. The same Microsoft account added
// twice only refreshes the stored one.
func (s *Server) addAccountLocked(user string, res Result) (string, error) {
	u := s.userLocked(user)
	if res.XUID != "" {
		for _, a := range u.Accounts {
			if a.XUID == res.XUID {
				a.Token = append(json.RawMessage(nil), res.Token...)
				if res.Name != "" {
					a.Name = res.Name
				}
				s.saveLocked()
				return a.Name, nil
			}
		}
	}
	if len(u.Accounts) >= s.opt.MaxAccounts {
		return "", fmt.Errorf("account limit of %d reached", s.opt.MaxAccounts)
	}
	name := res.Name
	if name == "" {
		name = fmt.Sprintf("Account %d", len(u.Accounts)+1)
	}
	selected := true
	for _, a := range u.Accounts {
		if a.Selected {
			selected = false
		}
	}
	u.Accounts = append(u.Accounts, &Account{
		ID: randomHex(6), Name: name, XUID: res.XUID,
		Token: append(json.RawMessage(nil), res.Token...), Selected: selected, Added: time.Now(),
	})
	s.saveLocked()
	return name, nil
}

// ---- add an account: Microsoft device-code login with a 3 minute timer ----

func (s *Server) handleDeviceStart(w http.ResponseWriter, _ *http.Request, user string) {
	if s.opt.Start == nil {
		writeErr(w, http.StatusServiceUnavailable, "Microsoft sign-in is not available right now.")
		return
	}
	s.mu.Lock()
	n := 0
	if u := s.d.Users[user]; u != nil {
		n = len(u.Accounts)
	}
	if n >= s.opt.MaxAccounts {
		s.mu.Unlock()
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("You’ve reached the limit of %d accounts. Remove one to add another.", s.opt.MaxAccounts))
		return
	}
	if old := s.flows[s.userFlow[user]]; old != nil {
		old.cancel() // only one sign-in at a time per user
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), flowTTL)
	dev, err := s.opt.Start(ctx)
	if err != nil {
		cancel()
		log.Printf("[web] Microsoft device login failed to start: %v", err)
		writeErr(w, http.StatusBadGateway, "Could not reach Microsoft. Try again in a moment.")
		return
	}
	f := &flow{id: randomHex(8), user: user, status: "pending", cancel: cancel, created: time.Now()}
	s.mu.Lock()
	for id, old := range s.flows { // forget finished flows
		if time.Since(old.created) > 15*time.Minute {
			delete(s.flows, id)
		}
	}
	s.flows[f.id] = f
	s.userFlow[user] = f.id
	s.mu.Unlock()
	go s.runFlow(ctx, f, dev)

	expires := int(dev.Expires.Seconds())
	if expires <= 0 || expires > int(flowTTL.Seconds()) {
		expires = int(flowTTL.Seconds())
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": f.id, "code": dev.Code, "uri": dev.URI, "expires_in": expires})
}

func (s *Server) runFlow(ctx context.Context, f *flow, dev Device) {
	defer f.cancel()
	res, err := dev.Wait(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.status != "pending" {
		return
	}
	if err != nil {
		f.status = "expired"
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			log.Printf("[web] Microsoft sign-in for %q did not finish: %v", f.user, err)
		}
		return
	}
	name, err := s.addAccountLocked(f.user, res)
	if err != nil {
		f.status = "expired"
		log.Printf("[web] could not add account for %q: %v", f.user, err)
		return
	}
	f.status, f.account = "done", name
	log.Printf("[web] %q added the account %q", f.user, name)
}

func (s *Server) handleDevicePoll(w http.ResponseWriter, r *http.Request, user string) {
	s.mu.Lock()
	f := s.flows[r.PathValue("id")]
	var out map[string]any
	if f != nil && f.user == user {
		out = map[string]any{"status": f.status}
		if f.status == "done" {
			out["account"] = map[string]string{"name": f.account}
		}
	}
	s.mu.Unlock()
	if out == nil {
		writeErr(w, http.StatusNotFound, "That sign-in no longer exists.")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- verify ID ----

func (s *Server) handleVerifyStatus(w http.ResponseWriter, _ *http.Request, user string) {
	s.mu.Lock()
	out := map[string]any{"verified": false}
	if u := s.d.Users[user]; u != nil && len(u.Players) > 0 {
		out = map[string]any{"verified": true, "name": u.Players[len(u.Players)-1].Name}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

var errBadCode = errors.New("That code is invalid or has expired. Join the proxy again to get a new one.")

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Code string `json:"code"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	code := strings.ToUpper(strings.TrimSpace(in.Code))

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limitedLocked(s.verifyBad, user, 8) {
		writeErr(w, http.StatusTooManyRequests, "Too many wrong codes. Wait a few minutes.")
		return
	}
	p := s.codes[code]
	if len(code) != 6 || p == nil || time.Now().After(p.exp) {
		s.failLocked(s.verifyBad, user, 10*time.Minute)
		writeErr(w, http.StatusBadRequest, errBadCode.Error())
		return
	}
	delete(s.codes, code)
	delete(s.codeOf, p.xuid)
	delete(s.verifyBad, user)

	// a Minecraft account belongs to one site user
	for _, other := range s.d.Users {
		keep := other.Players[:0]
		for _, pl := range other.Players {
			if pl.XUID != p.xuid {
				keep = append(keep, pl)
			}
		}
		other.Players = keep
	}
	u := s.userLocked(user)
	u.Players = append(u.Players, Player{XUID: p.xuid, Name: p.name, At: time.Now()})
	if len(u.Players) > maxPlayers {
		u.Players = u.Players[len(u.Players)-maxPlayers:]
	}
	s.saveLocked()
	log.Printf("[web] %q verified the Minecraft account %q", user, p.name)
	writeJSON(w, http.StatusOK, map[string]any{"verified": true, "name": p.name})
}
