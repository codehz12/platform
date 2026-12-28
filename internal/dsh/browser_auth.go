package dsh

import (
	"errors"
	"net/url"
	"sync"
	"time"
)

// BrowserSessionAuth is the small exported surface used by the DSH remote
// client POC: it derives the v1 browser-session cookie for an already running
// loopback DSH Web from the same attach origin and credentials file used by
// the platform's attach adapter. It shares the cookie-secret parsing and
// signing implementation with attach mode; secret and cookie values must never
// be logged or returned to browsers.
type BrowserSessionAuth struct {
	mu         sync.Mutex
	upstream   *url.URL
	authority  string
	secret     []byte
	cookieName string
	value      string
	expiresAt  time.Time
}

// NewBrowserSessionAuth validates the loopback attach origin and reads only
// the browser-session signing secret from secretFile. Errors never include
// file contents or derived credentials.
func NewBrowserSessionAuth(attachOrigin, secretFile string) (*BrowserSessionAuth, error) {
	upstream, err := parseAttachOrigin(attachOrigin)
	if err != nil {
		return nil, err
	}
	secret, err := loadBrowserSessionSecret(secretFile)
	if err != nil {
		return nil, err
	}
	a := &BrowserSessionAuth{
		upstream:  upstream,
		authority: upstream.Host,
		secret:    secret,
	}
	if err := a.refreshLocked(time.Now()); err != nil {
		return nil, err
	}
	return a, nil
}

// UpstreamURL returns a copy of the configured loopback DSH base URL.
func (a *BrowserSessionAuth) UpstreamURL() *url.URL {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.upstream == nil {
		return nil
	}
	u := *a.upstream
	return &u
}

// Authority returns the authority bound into the derived browser cookie
// (HTTP: host[:port], lowercase).
func (a *BrowserSessionAuth) Authority() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.authority
}

// CookieHeader returns the current Cookie header value. The cookie is renewed
// shortly before its 12h lifetime ends. Callers must treat the result as a
// secret and must not log it.
func (a *BrowserSessionAuth) CookieHeader() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.value == "" || !time.Now().Before(a.expiresAt.Add(-time.Minute)) {
		if err := a.refreshLocked(time.Now()); err != nil {
			return "", err
		}
	}
	return a.cookieName + "=" + a.value, nil
}

func (a *BrowserSessionAuth) refreshLocked(now time.Time) error {
	if len(a.secret) != 32 || a.authority == "" {
		return errors.New("dsh: cannot mint browser session")
	}
	name, value, expiresAt, err := mintAttachCookie(a.secret, a.authority, now)
	if err != nil {
		return err
	}
	a.cookieName = name
	a.value = value
	a.expiresAt = expiresAt
	return nil
}
