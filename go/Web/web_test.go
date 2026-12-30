package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fake Microsoft: Start hands out a code, the test "signs in" by closing done.
type fakeMS struct {
	done chan Result
	err  error
}

func (f *fakeMS) start(ctx context.Context) (Device, error) {
	if f.err != nil {
		return Device{}, f.err
	}
	return Device{Code: "ABCD1234", URI: "https://www.microsoft.com/link", Expires: 15 * time.Minute,
		Wait: func(ctx context.Context) (Result, error) {
			select {
			case r := <-f.done:
				return r, nil
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
		}}, nil
}

type client struct {
	t     *testing.T
	h     http.Handler
	token string
}

func (c *client) do(method, path string, body any) (int, map[string]any, []any) {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	var m map[string]any
	var arr []any
	raw := rec.Body.Bytes()
	if json.Unmarshal(raw, &m) != nil {
		_ = json.Unmarshal(raw, &arr)
	}
	return rec.Code, m, arr
}

func newTest(t *testing.T, ms *fakeMS) (*Server, *client) {
	t.Helper()
	s, err := New(Options{
		StorePath: filepath.Join(t.TempDir(), "ace.json"),
		Logins:    []string{sha256hex("ash:secret")},
		ProxyIP:   "play.example.com",
		Start:     ms.start,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, h: s.Handler()}
	code, m, _ := c.do("POST", "/api/auth/login", map[string]string{"username": " Ash ", "password": "secret"})
	if code != 200 {
		t.Fatalf("login: %d %v", code, m)
	}
	c.token = m["token"].(string)
	return s, c
}

func waitStatus(t *testing.T, c *client, id, want string) map[string]any {
	t.Helper()
	for i := 0; i < 100; i++ {
		_, m, _ := c.do("GET", "/api/accounts/device-code/"+id, nil)
		if m["status"] == want {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("flow never became %q", want)
	return nil
}

func addAccount(t *testing.T, c *client, ms *fakeMS, name, xuid string) {
	t.Helper()
	code, m, _ := c.do("POST", "/api/accounts/device-code", nil)
	if code != 200 || m["code"] != "ABCD1234" {
		t.Fatalf("start: %d %v", code, m)
	}
	ms.done <- Result{Name: name, XUID: xuid, Token: []byte(`{"access_token":"t-` + name + `"}`)}
	waitStatus(t, c, m["id"].(string), "done")
}

func TestLoginAndPage(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	s, c := newTest(t, ms)
	// wrong password
	c2 := &client{t: t, h: s.Handler()}
	if code, _, _ := c2.do("POST", "/api/auth/login", map[string]string{"username": "ash", "password": "nope"}); code != 401 {
		t.Fatalf("wrong password gave %d", code)
	}
	// no token / bad token
	if code, _, _ := c2.do("GET", "/api/accounts", nil); code != 401 {
		t.Fatalf("no token gave %d", code)
	}
	c2.token = "garbage"
	if code, _, _ := c2.do("GET", "/api/accounts", nil); code != 401 {
		t.Fatalf("bad token gave %d", code)
	}
	// the page: live mode, our IP, no password hash
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	body := rec.Body.String()
	for _, want := range []string{`live:'/api'`, `proxyIp:"play.example.com"`, `hash:''`} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %s", want)
		}
	}
	if strings.Contains(body, "5cc0259e") {
		t.Error("password hash leaked into the page")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("no CSP header")
	}
	// logout kills the session
	if code, _, _ := c.do("POST", "/api/auth/logout", nil); code != 200 {
		t.Fatal("logout failed")
	}
	if code, _, _ := c.do("GET", "/api/accounts", nil); code != 401 {
		t.Fatalf("session still valid after logout (%d)", code)
	}
}

func TestLoginRateLimit(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	s, _ := newTest(t, ms)
	c := &client{t: t, h: s.Handler()}
	var last int
	for i := 0; i < 12; i++ {
		last, _, _ = c.do("POST", "/api/auth/login", map[string]string{"username": "ash", "password": "bad"})
	}
	if last != 429 {
		t.Fatalf("expected 429 after many wrong passwords, got %d", last)
	}
	// even the right password is refused while blocked
	if code, _, _ := c.do("POST", "/api/auth/login", map[string]string{"username": "ash", "password": "secret"}); code != 429 {
		t.Fatalf("blocked client got %d", code)
	}
}

func TestAccountsFlow(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	_, c := newTest(t, ms)
	if _, _, arr := c.do("GET", "/api/accounts", nil); len(arr) != 0 {
		t.Fatal("new user should have no accounts")
	}
	addAccount(t, c, ms, "BlockBuilder", "1001")
	addAccount(t, c, ms, "CraftyFox", "1002")
	_, _, arr := c.do("GET", "/api/accounts", nil)
	if len(arr) != 2 {
		t.Fatalf("want 2 accounts, got %d", len(arr))
	}
	a0, a1 := arr[0].(map[string]any), arr[1].(map[string]any)
	if a0["selected"] != true || a1["selected"] != false {
		t.Fatalf("the first account should be selected: %v", arr)
	}
	// select the second
	if code, _, _ := c.do("POST", "/api/accounts/"+a1["id"].(string)+"/select", nil); code != 200 {
		t.Fatal("select failed")
	}
	_, _, arr = c.do("GET", "/api/accounts", nil)
	if arr[0].(map[string]any)["selected"] != false || arr[1].(map[string]any)["selected"] != true {
		t.Fatalf("select did not move: %v", arr)
	}
	// same Microsoft account again = refresh, not a duplicate
	addAccount(t, c, ms, "CraftyFox", "1002")
	if _, _, arr = c.do("GET", "/api/accounts", nil); len(arr) != 2 {
		t.Fatalf("duplicate account added (%d)", len(arr))
	}
	// remove the selected one -> the other becomes selected
	if code, _, _ := c.do("DELETE", "/api/accounts/"+a1["id"].(string), nil); code != 200 {
		t.Fatal("remove failed")
	}
	_, _, arr = c.do("GET", "/api/accounts", nil)
	if len(arr) != 1 || arr[0].(map[string]any)["selected"] != true {
		t.Fatalf("after remove: %v", arr)
	}
	if code, _, _ := c.do("DELETE", "/api/accounts/nope", nil); code != 404 {
		t.Fatal("removing an unknown account should be 404")
	}
	// tokens never leave the server
	_, _, arr = c.do("GET", "/api/accounts", nil)
	if b, _ := json.Marshal(arr); strings.Contains(string(b), "access_token") || strings.Contains(string(b), "xuid") {
		t.Fatalf("API leaks private data: %s", b)
	}
}

func TestAccountLimit(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	_, c := newTest(t, ms)
	for i := 0; i < 10; i++ {
		addAccount(t, c, ms, "Acc"+string(rune('A'+i)), "x"+string(rune('A'+i)))
	}
	code, m, _ := c.do("POST", "/api/accounts/device-code", nil)
	if code != 400 || !strings.Contains(m["error"].(string), "limit of 10") {
		t.Fatalf("11th account: %d %v", code, m)
	}
}

func TestDeviceFlowFailures(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1), err: errors.New("network down")}
	_, c := newTest(t, ms)
	if code, _, _ := c.do("POST", "/api/accounts/device-code", nil); code != 502 {
		t.Fatalf("Microsoft down should be 502, got %d", code)
	}
	ms.err = nil
	// a flow of another user is invisible
	code, m, _ := c.do("POST", "/api/accounts/device-code", nil)
	if code != 200 {
		t.Fatal("start failed")
	}
	if code, _, _ := c.do("GET", "/api/accounts/device-code/unknown", nil); code != 404 {
		t.Fatalf("unknown flow: %d", code)
	}
	// starting a new flow cancels the old one
	_, m2, _ := c.do("POST", "/api/accounts/device-code", nil)
	waitStatus(t, c, m["id"].(string), "expired")
	_, st, _ := c.do("GET", "/api/accounts/device-code/"+m2["id"].(string), nil)
	if st["status"] != "pending" {
		t.Fatalf("new flow should be pending, got %v", st)
	}
	if exp := m2["expires_in"].(float64); exp != 180 {
		t.Fatalf("timer should be 180s, got %v", exp)
	}
}

func TestVerifyAndJoin(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	s, c := newTest(t, ms)
	const xuid = "2535400000000001"

	// not verified: a code, and the same code on every join
	r1 := s.Resolve(xuid, "Steve")
	r2 := s.Resolve(xuid, "Steve")
	if r1.Status != StatusNeedVerify || len(r1.Code) != 6 || r1.Code != r2.Code {
		t.Fatalf("join before verify: %+v %+v", r1, r2)
	}
	// someone else gets another code
	if r3 := s.Resolve("999", "Alex"); r3.Code == r1.Code || r3.Status != StatusNeedVerify {
		t.Fatalf("second player: %+v", r3)
	}
	if r := s.Resolve("", "NoXbox"); r.Status != StatusRejected {
		t.Fatal("a player without XUID must be rejected")
	}
	// wrong code
	if code, _, _ := c.do("POST", "/api/verify", map[string]string{"code": "ZZZZZZ"}); code != 400 {
		t.Fatalf("wrong code: %d", code)
	}
	if _, m, _ := c.do("GET", "/api/verify/status", nil); m["verified"] != false {
		t.Fatal("should not be verified yet")
	}
	// right code (lower case is fine), then it is used up
	code, m, _ := c.do("POST", "/api/verify", map[string]string{"code": strings.ToLower(r1.Code)})
	if code != 200 || m["verified"] != true || m["name"] != "Steve" {
		t.Fatalf("verify: %d %v", code, m)
	}
	if code, _, _ := c.do("POST", "/api/verify", map[string]string{"code": r1.Code}); code != 400 {
		t.Fatal("a code must only work once")
	}
	if _, m, _ := c.do("GET", "/api/verify/status", nil); m["verified"] != true || m["name"] != "Steve" {
		t.Fatalf("status: %v", m)
	}
	// verified but no account yet
	if r := s.Resolve(xuid, "Steve"); r.Status != StatusNoAccount || r.User != "ash" {
		t.Fatalf("verified without account: %+v", r)
	}
	// add accounts: joining uses the selected one
	addAccount(t, c, ms, "BlockBuilder", "1001")
	addAccount(t, c, ms, "CraftyFox", "1002")
	r := s.Resolve(xuid, "Steve")
	if r.Status != StatusOK || r.AccountName != "BlockBuilder" || !strings.Contains(string(r.Token), "t-BlockBuilder") {
		t.Fatalf("join as first account: %+v", r)
	}
	_, _, arr := c.do("GET", "/api/accounts", nil)
	c.do("POST", "/api/accounts/"+arr[1].(map[string]any)["id"].(string)+"/select", nil)
	if r := s.Resolve(xuid, "Steve"); r.AccountName != "CraftyFox" {
		t.Fatalf("join after select: %+v", r)
	}
	// refreshed tokens are kept
	r = s.Resolve(xuid, "Steve")
	s.UpdateToken("ash", r.AccountID, []byte(`{"access_token":"new"}`))
	if r2 := s.Resolve(xuid, "Steve"); !strings.Contains(string(r2.Token), "new") {
		t.Fatalf("token not updated: %s", r2.Token)
	}
}

func TestVerifyBruteForceAndExpiry(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	s, c := newTest(t, ms)
	real := s.Resolve("42", "Steve").Code
	var last int
	for i := 0; i < 9; i++ {
		last, _, _ = c.do("POST", "/api/verify", map[string]string{"code": "AAAAA" + string(rune('A'+i))})
	}
	if last != 429 {
		t.Fatalf("expected 429 after wrong codes, got %d", last)
	}
	if code, _, _ := c.do("POST", "/api/verify", map[string]string{"code": real}); code != 429 {
		t.Fatalf("blocked user still verified (%d)", code)
	}
	// expiry
	s2, c2 := newTest(t, ms)
	code := s2.Resolve("43", "Alex").Code
	s2.mu.Lock()
	s2.codes[code].exp = time.Now().Add(-time.Second)
	s2.mu.Unlock()
	if st, _, _ := c2.do("POST", "/api/verify", map[string]string{"code": code}); st != 400 {
		t.Fatalf("expired code accepted (%d)", st)
	}
	if again := s2.Resolve("43", "Alex").Code; again == code {
		t.Fatal("an expired code must be replaced by a new one")
	}
}

func TestOneSiteUserPerPlayer(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	s, c := newTest(t, ms)
	s.opt.Logins = append(s.opt.Logins, sha256hex("bob:pw"))
	cb := &client{t: t, h: s.Handler()}
	_, m, _ := cb.do("POST", "/api/auth/login", map[string]string{"username": "bob", "password": "pw"})
	cb.token = m["token"].(string)

	c.do("POST", "/api/verify", map[string]string{"code": s.Resolve("77", "Steve").Code})
	cb.do("POST", "/api/verify", map[string]string{"code": s.Resolve("77", "Steve").Code}) // same player, new code? no: verified already
	if r := s.Resolve("77", "Steve"); r.User != "ash" {
		t.Fatalf("player should stay with ash: %+v", r)
	}
}

func TestPersistence(t *testing.T) {
	ms := &fakeMS{done: make(chan Result, 1)}
	s, c := newTest(t, ms)
	addAccount(t, c, ms, "BlockBuilder", "1001")
	c.do("POST", "/api/verify", map[string]string{"code": s.Resolve("55", "Steve").Code})

	s2, err := New(Options{StorePath: s.opt.StorePath, Logins: s.opt.Logins, Start: ms.start})
	if err != nil {
		t.Fatal(err)
	}
	if r := s2.Resolve("55", "Steve"); r.Status != StatusOK || r.AccountName != "BlockBuilder" {
		t.Fatalf("after restart: %+v", r)
	}
	// the old session still works after a restart
	c2 := &client{t: t, h: s2.Handler(), token: c.token}
	if code, _, arr := c2.do("GET", "/api/accounts", nil); code != 200 || len(arr) != 1 {
		t.Fatalf("session lost on restart: %d %v", code, arr)
	}
}
