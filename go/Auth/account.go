// Package account handles Xbox (Microsoft) login. The token lives in Auth/token.json.
package account

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	mcauth "github.com/sandertv/gophertunnel/minecraft/auth"
	"golang.org/x/oauth2"

	web "lbsg-proxy/Web"
)

var TokenPath = filepath.Join("Auth", "token.json")

// ErrNoAccount is returned when nobody has added an account yet.
var ErrNoAccount = errors.New("Please Add Account first")

func HasAccount() bool {
	_, err := os.Stat(TokenPath)
	return err == nil
}

func save(t *oauth2.Token) error {
	if err := os.MkdirAll(filepath.Dir(TokenPath), 0700); err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return os.WriteFile(TokenPath, b, 0600)
}

// Add runs the Xbox device-code login (prints a link + code in the console)
// and stores the token in the Auth folder.
func Add() error {
	t, err := mcauth.RequestLiveToken()
	if err != nil {
		return err
	}
	return save(t)
}

// Source loads the saved token. Returns ErrNoAccount if none exists.
func Source() (oauth2.TokenSource, error) {
	data, err := os.ReadFile(TokenPath)
	if err != nil {
		return nil, ErrNoAccount
	}
	t := new(oauth2.Token)
	if err := json.Unmarshal(data, t); err != nil {
		return nil, ErrNoAccount
	}
	src := mcauth.RefreshTokenSource(t)
	fresh, err := src.Token()
	if err != nil {
		return nil, err
	}
	_ = save(fresh) // keep the refreshed token on disk
	return src, nil
}

// ---- accounts of the website (Web/) ----

// DeviceLogin starts a Microsoft device-code sign-in for the website. Nothing
// is printed: the site shows the code and the link, and the returned Wait
// blocks until the user finished signing in on Microsoft's own page.
func DeviceLogin(ctx context.Context) (web.Device, error) {
	conf := mcauth.AndroidConfig
	d, err := conf.DeviceAuth(ctx)
	if err != nil {
		return web.Device{}, err
	}
	return web.Device{
		Code:    d.UserCode,
		URI:     d.VerificationURI,
		Expires: time.Until(d.Expiry),
		Wait: func(ctx context.Context) (web.Result, error) {
			tok, err := conf.DeviceAccessToken(ctx, d)
			if err != nil {
				return web.Result{}, err
			}
			raw, err := json.Marshal(tok)
			if err != nil {
				return web.Result{}, err
			}
			name, xuid := gamertag(ctx, tok)
			return web.Result{Name: name, XUID: xuid, Token: raw}, nil
		},
	}, nil
}

// gamertag asks Xbox Live who just signed in ("" if that fails).
func gamertag(ctx context.Context, tok *oauth2.Token) (name, xuid string) {
	x, err := mcauth.RequestXBLToken(ctx, tok, "http://xboxlive.com")
	if err != nil || !x.Valid() {
		return "", ""
	}
	ui := x.AuthorizationToken.UserInfo()
	return ui.GamerTag, ui.XUID
}

// persistSource hands a refreshed token to save, so the website keeps the
// newest one.
type persistSource struct {
	inner oauth2.TokenSource
	save  func([]byte)

	mu   sync.Mutex
	last string
}

func (p *persistSource) Token() (*oauth2.Token, error) {
	t, err := p.inner.Token()
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if t.AccessToken != p.last {
		p.last = t.AccessToken
		if b, err := json.Marshal(t); err == nil {
			p.save(b)
		}
	}
	return t, nil
}

// SourceFor turns a token stored by the website into a token source. Refreshed
// tokens are passed to save.
func SourceFor(raw []byte, save func([]byte)) (oauth2.TokenSource, error) {
	t := new(oauth2.Token)
	if err := json.Unmarshal(raw, t); err != nil {
		return nil, ErrNoAccount
	}
	src := &persistSource{inner: mcauth.RefreshTokenSource(t), save: save, last: t.AccessToken}
	if _, err := src.Token(); err != nil {
		return nil, err
	}
	return src, nil
}
