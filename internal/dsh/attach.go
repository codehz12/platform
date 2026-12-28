package dsh

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// attachBrowserRecordKey is the DSH credential record holding the
	// browser-session signing secret (client-connection/browser-session).
	attachBrowserRecordKey = "client-connection/browser-session"
	attachCookieTTL        = 12 * time.Hour
	attachHealthInterval   = 5 * time.Second
	attachFailureThreshold = 3
)

// attachState is the in-memory browser-session credential for an already
// running DSH Web process. Neither the secret nor the derived cookie is ever
// logged or sent to the browser.
type attachState struct {
	upstream   *url.URL
	authority  string
	secret     []byte
	cookieName string
	value      string
	expiresAt  time.Time
}

func parseAttachOrigin(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, errors.New("dsh: attach must be a loopback http:// origin")
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("dsh: attach must be a loopback http:// origin")
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("dsh: attach must be a loopback http:// origin")
	}
	if !isLoopbackHost(u.Hostname()) {
		return nil, errors.New("dsh: attach must point at a loopback host")
	}
	return &url.URL{Scheme: "http", Host: strings.ToLower(u.Host)}, nil
}

type credentialsDocument struct {
	Records map[string]struct {
		Kind    string `yaml:"kind"`
		Payload struct {
			Version int    `yaml:"version"`
			Secret  string `yaml:"secret"`
		} `yaml:"payload"`
	} `yaml:"records"`
}

// loadBrowserSessionSecret reads only the browser-session signing secret from
// the DSH credentials file (the same file the existing DSH Web process uses).
// It accepts no other credential fields and never includes file content in
// errors.
func loadBrowserSessionSecret(path string) ([]byte, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, errors.New("dsh: secret_file must be an absolute path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.New("dsh: secret_file is not readable")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("dsh: secret_file must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("dsh: secret_file must not be accessible by other users")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("dsh: secret_file is not readable")
	}
	var doc credentialsDocument
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("dsh: secret_file is not valid credentials YAML")
	}
	rec, ok := doc.Records[attachBrowserRecordKey]
	if !ok || rec.Kind != "grant" || rec.Payload.Version != 1 {
		return nil, errors.New("dsh: browser-session credential record is missing or unsupported")
	}
	if rec.Payload.Secret == "" || strings.ContainsAny(rec.Payload.Secret, " \t\r\n") {
		return nil, errors.New("dsh: browser-session credential secret is invalid")
	}
	secret, err := base64.RawURLEncoding.DecodeString(rec.Payload.Secret)
	if err != nil || len(secret) != 32 {
		return nil, errors.New("dsh: browser-session credential secret is invalid")
	}
	return secret, nil
}

type attachCookiePayload struct {
	Version   int    `json:"version"`
	Authority string `json:"authority"`
	IssuedAt  int64  `json:"issuedAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

// mintAttachCookie derives a browser-session cookie compatible with DSH's
// client-connection BrowserAuth (v1 payload, HMAC-SHA256 over the base64url
// JSON body, authority-bound cookie name).
func mintAttachCookie(secret []byte, authority string, now time.Time) (name, value string, expiresAt time.Time, err error) {
	if len(secret) != 32 || authority == "" {
		return "", "", time.Time{}, errors.New("dsh: cannot mint browser session")
	}
	expiresAt = now.Add(attachCookieTTL)
	payload := attachCookiePayload{
		Version:   1,
		Authority: authority,
		IssuedAt:  now.UnixMilli(),
		ExpiresAt: expiresAt.UnixMilli(),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", "", time.Time{}, errors.New("dsh: cannot mint browser session")
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	sum := sha256.Sum256([]byte(authority))
	name = "dsh-auth-" + base64.RawURLEncoding.EncodeToString(sum[:])
	value = "v1." + body + "." + sig
	return name, value, expiresAt, nil
}

func newLoopbackClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	tr := &http.Transport{Proxy: nil}
	return &http.Client{Timeout: timeout, Transport: tr}
}

func (a *Adapter) startAttach(ctx context.Context) error {
	upstream, err := parseAttachOrigin(a.opts.Attach)
	if err != nil {
		return a.failAttach(err)
	}
	secret, err := loadBrowserSessionSecret(a.opts.SecretFile)
	if err != nil {
		return a.failAttach(err)
	}
	authority := strings.ToLower(upstream.Host)
	name, value, expiresAt, err := mintAttachCookie(secret, authority, time.Now())
	if err != nil {
		return a.failAttach(err)
	}
	a.mu.Lock()
	a.upstream = upstream
	a.attach = &attachState{
		upstream:   upstream,
		authority:  authority,
		secret:     secret,
		cookieName: name,
		value:      value,
		expiresAt:  expiresAt,
	}
	a.mu.Unlock()

	// Verify both the URL is a live DSH Web and the minted credential is
	// accepted before advertising webapp.v1. Initial failure is terminal for
	// this adapter (Done closes; platformd restart is required); only an outage
	// after a successful attach enters the recoverable watch loop.
	if err := a.checkAttachHealth(ctx); err != nil {
		return a.failAttach(err)
	}
	a.mu.Lock()
	a.ready = true
	a.mu.Unlock()
	go a.watchAttach()
	return nil
}

func (a *Adapter) failAttach(err error) error {
	a.mu.Lock()
	a.ready = false
	if a.exitErr == nil {
		a.exitErr = err
	}
	a.mu.Unlock()
	a.closeDone()
	return err
}

// attachCookieHeaderLocked returns the current cookie header, refreshing the
// derived cookie shortly before its 12h lifetime ends. Caller holds a.mu.
func (a *Adapter) attachCookieHeaderLocked(now time.Time) string {
	st := a.attach
	if st == nil {
		return ""
	}
	if st.value == "" || !now.Before(st.expiresAt.Add(-time.Minute)) {
		name, value, expiresAt, err := mintAttachCookie(st.secret, st.authority, now)
		if err != nil {
			return ""
		}
		st.cookieName = name
		st.value = value
		st.expiresAt = expiresAt
	}
	return st.cookieName + "=" + st.value
}

func (a *Adapter) attachCookie() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.attachCookieHeaderLocked(time.Now())
}

func (a *Adapter) checkAttachRoot(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.opts.Attach+"/", nil)
	if err != nil {
		return errors.New("dsh: cannot build attach request")
	}
	cookie := a.attachCookie()
	if cookie == "" {
		return errors.New("dsh: cannot mint browser session")
	}
	req.Header.Set("Cookie", cookie)
	client := newLoopbackClient(minDuration(a.opts.StartupTimeout, 5*time.Second))
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("dsh: attached DSH Web is not reachable")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errAttachUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dsh: attached DSH Web returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *Adapter) checkAttachManifest(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.opts.Attach+"/manifest.webmanifest", nil)
	if err != nil {
		return errors.New("dsh: cannot build attach health request")
	}
	client := newLoopbackClient(minDuration(a.opts.StartupTimeout, 3*time.Second))
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("dsh: attached DSH Web is not reachable")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return errors.New("dsh: attached DSH Web is not healthy")
	}
	return nil
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 || a > b {
		return b
	}
	return a
}

var errAttachUnauthorized = errors.New("dsh: attached DSH Web rejected the browser-session credential")

// checkAttachHealth probes the existing DSH Web and, when the manifest is up
// but the derived cookie is rejected (e.g. the DSH process restarted with a
// rotated signing secret), re-reads SecretFile and retries the cookie once.
func (a *Adapter) checkAttachHealth(ctx context.Context) error {
	if err := a.checkAttachManifest(ctx); err != nil {
		return err
	}
	err := a.checkAttachRoot(ctx)
	if !errors.Is(err, errAttachUnauthorized) {
		return err
	}
	if refreshErr := a.refreshAttachSecret(); refreshErr != nil {
		return refreshErr
	}
	return a.checkAttachRoot(ctx)
}

func (a *Adapter) refreshAttachSecret() error {
	secret, err := loadBrowserSessionSecret(a.opts.SecretFile)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.attach == nil {
		return errors.New("dsh: attach state is not initialized")
	}
	a.attach.secret = secret
	a.attach.value = ""
	a.attach.expiresAt = time.Time{}
	return nil
}

// markAttachReady records a health transition and returns true only when the
// state actually changed. A Stop wins over an in-flight health probe.
func (a *Adapter) markAttachReady(ready bool, cause error) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped || a.attach == nil {
		return false
	}
	if ready {
		if a.ready {
			return false
		}
		a.ready = true
		a.exitErr = nil
		return true
	}
	if !a.ready {
		return false
	}
	a.ready = false
	if a.exitErr == nil {
		a.exitErr = cause
	}
	return true
}

// watchAttach keeps probing an attached DSH Web. Unlike Done, which is reserved
// for Stop/permanent shutdown, a health outage only flips Ready false; the
// platform webapp sessions stay alive and open/list become unavailable until
// the same DSH Web comes back. Logging is transition-only, not per failed poll.
func (a *Adapter) watchAttach() {
	interval := a.attachPollInterval
	if interval <= 0 {
		interval = attachHealthInterval
	}
	limit := a.attachFailureLimit
	if limit <= 0 {
		limit = attachFailureThreshold
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-a.done:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := a.checkAttachHealth(ctx)
		cancel()
		if err == nil {
			failures = 0
			if a.markAttachReady(true, nil) {
				a.log.Info("attached DSH Web recovered")
			}
			continue
		}
		failures++
		if failures < limit {
			continue
		}
		if a.markAttachReady(false, errors.New("dsh: attached DSH Web became unavailable")) {
			a.log.Warn("attached DSH Web unavailable; retrying in background", "error", err)
		}
	}
}
