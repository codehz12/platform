// Package dsh launches and supervises the first-party DSH Web instance used by
// the Wave 3 webapp slice. It captures the one-time launch token in memory,
// exchanges it for the DSH session cookie server-side, and never exposes the
// token or cookie to the browser.
package dsh

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultStartupTimeout = 60 * time.Second
	defaultStopTimeout    = 5 * time.Second
)

// Options configures one isolated DSH process.
type Options struct {
	// Command is an absolute path or bare executable name (resolved via PATH).
	// Ignored when Attach is set.
	Command string
	// Home is the isolated DSH_HOME directory (0700). Ignored when Attach is set.
	Home string
	// Attach is an existing loopback DSH Web origin (http://127.0.0.1:3080).
	// When set, the adapter does not launch/stop a child; it attaches to the
	// existing server using SecretFile's browser-session signing secret.
	Attach string
	// SecretFile is the existing DSH_HOME's .credentials.yaml (0600), read only
	// to derive a server-side browser-session cookie. Never logged.
	SecretFile string
	// Logger receives redacted DSH output only. Defaults to slog.Default().
	Logger *slog.Logger
	// StartupTimeout bounds launch-token capture and cookie exchange.
	StartupTimeout time.Duration
	// StopTimeout bounds graceful SIGTERM before SIGKILL.
	StopTimeout time.Duration
}

// Adapter is a single-use supervisor for an isolated DSH Web process.
type Adapter struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	started  bool
	stopped  bool
	ready    bool
	upstream *url.URL
	attach   *attachState
	cookies  map[string]string
	cmd      *exec.Cmd
	exitErr  error
	done     chan struct{}
	doneOnce sync.Once

	// Attach-mode health loop tuning (unexported; tests may shorten the poll
	// interval and failure threshold through these fields).
	attachPollInterval time.Duration
	attachFailureLimit int
}

// New validates static options; it does not start the process.
func New(opts Options) (*Adapter, error) {
	if opts.Attach != "" {
		if _, err := parseAttachOrigin(opts.Attach); err != nil {
			return nil, err
		}
		if opts.SecretFile == "" || !filepath.IsAbs(opts.SecretFile) {
			return nil, errors.New("dsh: secret_file must be an absolute path in attach mode")
		}
	} else {
		if strings.TrimSpace(opts.Command) == "" {
			return nil, errors.New("dsh: command is required")
		}
		if opts.Home == "" || !filepath.IsAbs(opts.Home) {
			return nil, errors.New("dsh: home must be an absolute path")
		}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = defaultStopTimeout
	}
	return &Adapter{
		opts:               opts,
		log:                opts.Logger,
		cookies:            make(map[string]string),
		done:               make(chan struct{}),
		attachPollInterval: attachHealthInterval,
		attachFailureLimit: attachFailureThreshold,
	}, nil
}

// Start launches DSH, waits for its launch URL, and exchanges the launch token
// for a DSH session cookie held only in this process. On any failure the
// process is terminated and the adapter remains not ready.
func (a *Adapter) Start(ctx context.Context) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.started || a.stopped {
		a.mu.Unlock()
		return errors.New("dsh: adapter already started or stopped")
	}
	a.started = true
	a.mu.Unlock()

	if a.opts.Attach != "" {
		return a.startAttach(ctx)
	}

	fail := func(err error) error {
		a.mu.Lock()
		a.ready = false
		cmd := a.cmd
		a.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		a.closeDone()
		return err
	}

	if err := ensurePrivateDir(a.opts.Home); err != nil {
		return fail(fmt.Errorf("dsh: prepare home: %w", err))
	}
	command, err := exec.LookPath(a.opts.Command)
	if err != nil {
		return fail(fmt.Errorf("dsh: command not found: %w", err))
	}
	cmd := exec.Command(command, "--profile", "web", "--no-open", "--host", "127.0.0.1", "--port", "0")
	cmd.Env = minimalEnv(a.opts.Home)
	// Pdeathsig is a last-resort guard when platformd dies without running its
	// ordered cleanup (e.g. SIGKILL): the kernel sends SIGTERM to the DSH child
	// so launch mode cannot leave an orphan serving forever. Normal shutdown
	// still uses the process-group SIGTERM/SIGKILL path in Stop.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(fmt.Errorf("dsh: stdout pipe: %w", err))
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fail(fmt.Errorf("dsh: stderr pipe: %w", err))
	}
	if err := cmd.Start(); err != nil {
		return fail(fmt.Errorf("dsh: start process: %w", err))
	}
	a.mu.Lock()
	a.cmd = cmd
	a.mu.Unlock()

	// Drain stderr with redaction and parse the launch line from stdout. The
	// launch line itself is never logged.
	resultCh := make(chan launchResult, 1)
	go func() { a.scanStdout(stdout, resultCh) }()
	go a.scanStderr(stderr)
	go func() {
		err := cmd.Wait()
		a.mu.Lock()
		a.ready = false
		a.exitErr = err
		a.mu.Unlock()
		a.closeDone()
	}()

	timer := time.NewTimer(a.opts.StartupTimeout)
	defer timer.Stop()
	var lr launchResult
	select {
	case lr = <-resultCh:
	case <-a.done:
		return fail(errors.New("dsh: process exited before launch URL"))
	case <-timer.C:
		return fail(errors.New("dsh: timed out waiting for launch URL"))
	case <-ctx.Done():
		return fail(ctx.Err())
	}
	if lr.err != nil {
		return fail(lr.err)
	}
	if err := a.exchangeCookie(ctx, lr.upstream, lr.token); err != nil {
		return fail(err)
	}
	a.mu.Lock()
	// The process may have exited between token capture and exchange.
	select {
	case <-a.done:
		a.mu.Unlock()
		return fail(errors.New("dsh: process exited during cookie exchange"))
	default:
	}
	a.upstream = lr.upstream
	a.ready = true
	a.mu.Unlock()
	return nil
}

type launchResult struct {
	upstream *url.URL
	token    string
	err      error
}

var tokenValuePattern = regexp.MustCompile(`(?i)([?&]token=)[^&\s]+`)

// sanitizeLine removes launch/API tokens from DSH log lines before they reach
// the platform logger.
func sanitizeLine(line string) string {
	line = tokenValuePattern.ReplaceAllString(line, "${1}<redacted>")
	return line
}

// parseLaunchLine recognizes the documented `dsh web: http://127.0.0.1:<port>/?token=...`
// line. It returns only a loopback HTTP upstream and the in-memory token.
func parseLaunchLine(line string) (*url.URL, string, bool) {
	const marker = "dsh web:"
	idx := strings.Index(line, marker)
	if idx < 0 {
		return nil, "", false
	}
	raw := strings.TrimSpace(line[idx+len(marker):])
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() == "" || u.Port() == "" || u.Path != "/" || u.Fragment != "" {
		return nil, "", false
	}
	if !isLoopbackHost(u.Hostname()) {
		return nil, "", false
	}
	token := u.Query().Get("token")
	if token == "" || len(token) > 4096 {
		return nil, "", false
	}
	upstream := &url.URL{Scheme: "http", Host: u.Host}
	return upstream, token, true
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (a *Adapter) scanStdout(r io.Reader, resultCh chan<- launchResult) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 256*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if upstream, token, ok := parseLaunchLine(line); ok {
			select {
			case resultCh <- launchResult{upstream: upstream, token: token}:
			default:
			}
			continue
		}
		a.log.Debug("dsh output", "stream", "stdout", "line", sanitizeLine(line))
	}
	if err := sc.Err(); err != nil {
		select {
		case resultCh <- launchResult{err: fmt.Errorf("dsh: stdout read failed")}:
		default:
		}
	}
}

func (a *Adapter) scanStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 256*1024)
	for sc.Scan() {
		a.log.Debug("dsh output", "stream", "stderr", "line", sanitizeLine(strings.TrimRight(sc.Text(), "\r")))
	}
}

func (a *Adapter) exchangeCookie(ctx context.Context, upstream *url.URL, token string) error {
	// Never follow the redirect: the 303 response carries the session cookie.
	// Explicitly do not use an environment HTTP proxy for the loopback exchange.
	tr, _ := http.DefaultTransport.(*http.Transport)
	var transport http.RoundTripper = &http.Transport{Proxy: nil}
	if tr != nil {
		clone := tr.Clone()
		clone.Proxy = nil
		transport = clone
		defer clone.CloseIdleConnections()
	}
	client := &http.Client{
		Timeout:       10 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	reqURL := *upstream
	reqURL.Path = "/"
	reqURL.RawQuery = "token=" + url.QueryEscape(token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
	if err != nil {
		return errors.New("dsh: build cookie exchange request")
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("dsh: cookie exchange failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if len(resp.Cookies()) == 0 {
		return errors.New("dsh: cookie exchange returned no session cookie")
	}
	a.mu.Lock()
	a.updateCookiesLocked(resp)
	a.mu.Unlock()
	return nil
}

func (a *Adapter) updateCookiesLocked(resp *http.Response) {
	now := time.Now()
	for _, c := range resp.Cookies() {
		if c.Name == "" {
			continue
		}
		if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now)) {
			delete(a.cookies, c.Name)
			continue
		}
		a.cookies[c.Name] = c.Value
	}
}

// UpdateCookies captures Set-Cookie values from an upstream DSH response. The
// gateway calls this before stripping Set-Cookie from the browser response.
func (a *Adapter) UpdateCookies(resp *http.Response) {
	if resp == nil {
		return
	}
	// In attach mode the gateway holds a derived browser-session cookie; DSH
	// may emit its own Set-Cookie on refresh, but the derived credential stays
	// authoritative and is renewed from the local signing secret.
	if a.opts.Attach != "" {
		return
	}
	a.mu.Lock()
	a.updateCookiesLocked(resp)
	a.mu.Unlock()
}

// CookieHeader returns the server-side DSH Cookie header value.
func (a *Adapter) CookieHeader() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.opts.Attach != "" {
		return a.attachCookieHeaderLocked(time.Now())
	}
	if len(a.cookies) == 0 {
		return ""
	}
	names := make([]string, 0, len(a.cookies))
	for name := range a.cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+a.cookies[name])
	}
	return strings.Join(parts, "; ")
}

// Ready reports whether the process is alive and the cookie exchange succeeded.
func (a *Adapter) Ready() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready {
		return false
	}
	select {
	case <-a.done:
		return false
	default:
		return true
	}
}

// UpstreamURL returns the loopback DSH base URL, or nil when not ready.
func (a *Adapter) UpstreamURL() *url.URL {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.upstream == nil {
		return nil
	}
	u := *a.upstream
	return &u
}

// Done closes when the DSH process exits (including startup failure/Stop).
func (a *Adapter) Done() <-chan struct{} { return a.done }

// Err returns the process exit error, if any.
func (a *Adapter) Err() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.exitErr
}

func (a *Adapter) closeDone() {
	a.doneOnce.Do(func() { close(a.done) })
}

// Stop terminates the process group, escalating from SIGTERM to SIGKILL.
func (a *Adapter) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	a.stopped = true
	a.ready = false
	cmd := a.cmd
	a.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		a.closeDone()
		return nil
	}
	select {
	case <-a.done:
		return nil
	default:
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	timer := time.NewTimer(a.opts.StopTimeout)
	defer timer.Stop()
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-a.done:
		case <-time.After(2 * time.Second):
		}
		return ctx.Err()
	case <-timer.C:
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-a.done:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("dsh: process did not exit after SIGKILL")
		}
	}
}

func ensurePrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("path exists but is not a directory")
		}
		return os.Chmod(path, 0o700)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

func minimalEnv(home string) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	lang := os.Getenv("LANG")
	if lang == "" {
		lang = "C.UTF-8"
	}
	tz := os.Getenv("TZ")
	if tz == "" {
		tz = "UTC"
	}
	// Deliberately no inherited credentials, provider keys, ~/.dsh, SSH agent,
	// or other user environment. DSH_HOME and HOME are the isolated directory.
	return []string{
		"HOME=" + home,
		"DSH_HOME=" + home,
		"PATH=" + path,
		"LANG=" + lang,
		"TZ=" + tz,
	}
}
