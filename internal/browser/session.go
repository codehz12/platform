package browser

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

// Viewport constants for browser.v1. Coordinates in snapshots and click/scroll
// requests use the view's current CSS-pixel viewport. ViewportWidth and
// ViewportHeight are the defaults for a new view; resize may change a view's
// viewport within the bounds below.
const (
	ViewportWidth  = 412
	ViewportHeight = 732

	MinViewportWidth  = 240
	MaxViewportWidth  = 1024
	MinViewportHeight = 240
	MaxViewportHeight = 1600
)

const (
	defaultLaunchTimeout     = 20 * time.Second
	defaultCommandTimeout    = 10 * time.Second
	defaultNavigationTimeout = 15 * time.Second
	defaultInputDelay        = 300 * time.Millisecond
	defaultIdleTimeout       = 10 * time.Minute

	processStopGrace = 2 * time.Second
	processKillWait  = 2 * time.Second
	devtoolsPoll     = 100 * time.Millisecond
)

// Options configures a browser Manager. Zero timeouts use the defaults.
type Options struct {
	Command           string
	ProfileDir        string
	LaunchTimeout     time.Duration
	CommandTimeout    time.Duration
	NavigationTimeout time.Duration
	InputDelay        time.Duration
	IdleTimeout       time.Duration
	// Now is used for idle tracking; tests may inject a fake clock.
	Now func() time.Time
}

// Snapshot is one browser.v1 snapshot: JSON metadata plus the JPEG payload.
type Snapshot struct {
	Result map[string]any
	JPEG   []byte
}

type view struct {
	id string

	// mu serializes operations on this view and guards the fields below.
	mu       sync.Mutex
	cdp      *cdpClient
	cmd      *exec.Cmd
	exitCh   chan struct{}
	frameID  string
	lastUsed time.Time
	closed   bool

	// width and height are the view's current CSS-pixel viewport. They start at
	// the browser.v1 defaults and are changed by Resize.
	width  int
	height int
}

// Manager owns all browser views. Each view maps to one headless Chromium
// process and one hashed profile directory under Options.ProfileDir.
type Manager struct {
	opts Options
	now  func() time.Time

	mu     sync.Mutex
	views  map[string]*view
	closed bool

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewManager validates options, prepares the profile root, and starts the
// idle-view cleanup loop.
func NewManager(opts Options) (*Manager, error) {
	if strings.TrimSpace(opts.Command) == "" {
		return nil, errors.New("browser: command is required")
	}
	if strings.TrimSpace(opts.ProfileDir) == "" {
		return nil, errors.New("browser: profile directory is required")
	}
	if opts.LaunchTimeout <= 0 {
		opts.LaunchTimeout = defaultLaunchTimeout
	}
	if opts.CommandTimeout <= 0 {
		opts.CommandTimeout = defaultCommandTimeout
	}
	if opts.NavigationTimeout <= 0 {
		opts.NavigationTimeout = defaultNavigationTimeout
	}
	if opts.InputDelay <= 0 {
		opts.InputDelay = defaultInputDelay
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = defaultIdleTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if err := os.MkdirAll(opts.ProfileDir, 0o700); err != nil {
		return nil, errors.New("browser: prepare profile directory failed")
	}
	if err := os.Chmod(opts.ProfileDir, 0o700); err != nil {
		return nil, errors.New("browser: prepare profile directory failed")
	}
	m := &Manager{
		opts:   opts,
		now:    opts.Now,
		views:  make(map[string]*view),
		stopCh: make(chan struct{}),
	}
	m.wg.Add(1)
	go m.cleanupLoop()
	return m, nil
}

func ensureContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (m *Manager) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// viewDirName hashes the view id so profile directories never contain client
// supplied text.
func viewDirName(viewID string) string {
	sum := sha256.Sum256([]byte(viewID))
	return hex.EncodeToString(sum[:16])
}

func browserArgs(profileDir string) []string {
	return []string{
		"--headless=new",
		"--remote-debugging-port=0",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profileDir,
		"--window-size=412,732",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-gpu",
		"--hide-scrollbars",
		"--no-sandbox",
		"about:blank",
	}
}

// lockView returns the view with its mutex held, launching Chromium on first
// use. The caller must unlock view.mu. The returned view is never closed.
func (m *Manager) lockView(ctx context.Context, viewID string) (*view, error) {
	ctx = ensureContext(ctx)
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errf(CodeNotReady, "browser manager is shutting down")
		}
		v := m.views[viewID]
		if v == nil {
			v = &view{
				id:       viewID,
				lastUsed: m.nowTime(),
				width:    ViewportWidth,
				height:   ViewportHeight,
			}
			m.views[viewID] = v
		}
		m.mu.Unlock()

		v.mu.Lock()
		if v.closed {
			v.mu.Unlock()
			m.removeView(viewID, v)
			continue
		}
		if v.cdp == nil {
			if err := m.launch(ctx, v); err != nil {
				v.closed = true
				v.mu.Unlock()
				m.removeView(viewID, v)
				return nil, err
			}
		}
		v.lastUsed = m.nowTime()
		return v, nil
	}
}

func (m *Manager) removeView(viewID string, v *view) {
	m.mu.Lock()
	if m.views[viewID] == v {
		delete(m.views, viewID)
	}
	m.mu.Unlock()
}

// launch starts Chromium and connects to its page CDP WebSocket. The caller
// holds view.mu. On failure the process is cleaned up.
func (m *Manager) launch(ctx context.Context, v *view) error {
	profileDir := filepath.Join(m.opts.ProfileDir, viewDirName(v.id))
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return errf(CodeLaunchFailed, "browser launch failed")
	}
	if err := os.Chmod(profileDir, 0o700); err != nil {
		return errf(CodeLaunchFailed, "browser launch failed")
	}

	// A stale DevToolsActivePort from a previous process must never be mistaken
	// for this launch's debugging port.
	_ = os.Remove(filepath.Join(profileDir, "DevToolsActivePort"))
	cmd := exec.Command(m.opts.Command, browserArgs(profileDir)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	// Chromium output can contain page URLs and profile paths; discard it.
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return errf(CodeLaunchFailed, "browser launch failed")
	}
	v.cmd = cmd
	exitCh := make(chan struct{})
	v.exitCh = exitCh
	go func() {
		_ = cmd.Wait()
		close(exitCh)
	}()

	launchCtx, cancel := context.WithTimeout(ctx, m.opts.LaunchTimeout)
	defer cancel()

	wsURL, err := waitForPageWebSocket(launchCtx, profileDir, exitCh)
	if err != nil {
		m.stopView(v)
		return err
	}
	cdp, err := dialCDP(launchCtx, wsURL)
	if err != nil {
		m.stopView(v)
		return errf(CodeLaunchFailed, "browser launch failed")
	}
	v.cdp = cdp

	setupCtx, setupCancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer setupCancel()
	frameID, err := setupCDP(setupCtx, cdp, v.width, v.height)
	if err != nil {
		m.stopView(v)
		return errf(CodeLaunchFailed, "browser launch failed")
	}
	v.frameID = frameID
	return nil
}

// emulationMobile controls the CDP mobile emulation flag. It is false because
// mobile=true makes pages without a viewport meta tag use a 980px layout
// viewport that is scaled to fit the device width. Element extraction then
// reports elements outside the per-view viewport (clamped to zero width) and
// its coordinates no longer match screenshot pixels, breaking input.
const emulationMobile = false

func deviceMetricsParams(width, height int) map[string]any {
	return map[string]any{
		"width":             width,
		"height":            height,
		"deviceScaleFactor": 1,
		"mobile":            emulationMobile,
	}
}

func setDeviceMetrics(ctx context.Context, c *cdpClient, width, height int) error {
	_, err := c.call(ctx, "Emulation.setDeviceMetricsOverride", deviceMetricsParams(width, height))
	return err
}

// setupCDP enables the page domain, applies the viewport override, and returns
// the main frame id. With no viewport arguments it uses the default 412x732.
func setupCDP(ctx context.Context, c *cdpClient, viewport ...int) (string, error) {
	width, height := ViewportWidth, ViewportHeight
	if len(viewport) >= 2 {
		width, height = viewport[0], viewport[1]
	}
	if _, err := c.call(ctx, "Page.enable", map[string]any{}); err != nil {
		return "", err
	}
	if err := setDeviceMetrics(ctx, c, width, height); err != nil {
		return "", err
	}
	res, err := c.call(ctx, "Page.getFrameTree", map[string]any{})
	if err != nil {
		return "", err
	}
	var tree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := json.Unmarshal(res, &tree); err != nil {
		return "", err
	}
	return tree.FrameTree.Frame.ID, nil
}

func dialCDP(ctx context.Context, wsURL string) (*cdpClient, error) {
	httpClient := &http.Client{
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
	}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		return nil, err
	}
	return newCDPClient(conn), nil
}

// waitForPageWebSocket polls DevToolsActivePort and /json/list until the page
// target's CDP WebSocket URL is available.
func waitForPageWebSocket(ctx context.Context, profileDir string, exitCh <-chan struct{}) (string, error) {
	client := &http.Client{
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	portFile := filepath.Join(profileDir, "DevToolsActivePort")
	ticker := time.NewTicker(devtoolsPoll)
	defer ticker.Stop()
	for {
		if port, ok := readDevToolsPort(portFile); ok {
			if ws := fetchPageWebSocket(ctx, client, port); ws != "" {
				return ws, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", errf(CodeLaunchFailed, "browser launch timed out")
		case <-exitCh:
			return "", errf(CodeLaunchFailed, "browser exited during startup")
		case <-ticker.C:
		}
	}
}

func readDevToolsPort(path string) (int, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 0 {
		return 0, false
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port <= 0 || port > 65535 {
		return 0, false
	}
	return port, true
}

func fetchPageWebSocket(ctx context.Context, client *http.Client, port int) string {
	endpoint := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/json/list"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ""
	}
	var targets []struct {
		Type string `json:"type"`
		URL  string `json:"url"`
		WS   string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &targets); err != nil {
		return ""
	}
	fallback := ""
	for _, t := range targets {
		if t.Type != "page" || t.WS == "" {
			continue
		}
		if t.URL == "about:blank" {
			return t.WS
		}
		if fallback == "" {
			fallback = t.WS
		}
	}
	return fallback
}

// stopView closes the CDP connection and terminates the process group. The
// caller holds view.mu. The profile directory is intentionally kept.
func (m *Manager) stopView(v *view) {
	if v.cdp != nil {
		v.cdp.close()
		v.cdp = nil
	}
	if v.cmd != nil && v.cmd.Process != nil && v.exitCh != nil {
		pid := v.cmd.Process.Pid
		select {
		case <-v.exitCh:
			// The main process already exited; still reap any children left in
			// the process group.
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		default:
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			timer := time.NewTimer(processStopGrace)
			select {
			case <-v.exitCh:
			case <-timer.C:
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				select {
				case <-v.exitCh:
				case <-time.After(processKillWait):
				}
			}
			timer.Stop()
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
	v.cmd = nil
	v.exitCh = nil
}

func (m *Manager) cleanupLoop() {
	defer m.wg.Done()
	interval := m.opts.IdleTimeout / 2
	if interval > time.Minute {
		interval = time.Minute
	}
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.cleanupIdle()
		}
	}
}

func (m *Manager) cleanupIdle() {
	now := m.nowTime()
	m.mu.Lock()
	views := make([]*view, 0, len(m.views))
	for _, v := range m.views {
		views = append(views, v)
	}
	m.mu.Unlock()
	for _, v := range views {
		if !v.mu.TryLock() {
			continue
		}
		if v.closed || now.Sub(v.lastUsed) < m.opts.IdleTimeout {
			v.mu.Unlock()
			continue
		}
		v.closed = true
		m.removeView(v.id, v)
		m.stopView(v)
		v.mu.Unlock()
	}
}

// Open creates the view if needed and optionally navigates to rawURL. An empty
// rawURL keeps the initial about:blank page.
func (m *Manager) Open(ctx context.Context, viewID, rawURL string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	target := ""
	if rawURL != "" {
		validated, err := ValidateURL(rawURL)
		if err != nil {
			return nil, err
		}
		target = validated
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	if target != "" {
		if err := m.navigateLocked(ctx, v, target); err != nil {
			return nil, err
		}
	}
	return m.snapshotLocked(ctx, v)
}

// Navigate navigates an existing view (or creates one) to an http/https URL.
func (m *Manager) Navigate(ctx context.Context, viewID, rawURL string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	target, err := ValidateURL(rawURL)
	if err != nil {
		return nil, err
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	if err := m.navigateLocked(ctx, v, target); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// Snapshot returns the current page metadata and screenshot, opening
// about:blank first when the view does not exist.
func (m *Manager) Snapshot(ctx context.Context, viewID string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	return m.snapshotLocked(ctx, v)
}

// Resize creates the view's browser session if needed, applies the requested
// CSS-pixel viewport, stores it for the view, and returns a snapshot rendered
// at the new size.
func (m *Manager) Resize(ctx context.Context, viewID string, width, height float64) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	if !validViewportSize(width, height) {
		return nil, errf(CodeInvalidRequest, "viewport size is out of range")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	if err := m.setViewportLocked(ctx, v, int(width), int(height)); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// setViewportLocked applies the viewport override and updates the view's stored
// size. The caller holds view.mu.
func (m *Manager) setViewportLocked(ctx context.Context, v *view, width, height int) error {
	opCtx, cancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer cancel()
	if err := setDeviceMetrics(opCtx, v.cdp, width, height); err != nil {
		return mapCDPError(err, CodeNotReady, "resize failed")
	}
	v.width = width
	v.height = height
	return nil
}

// Click dispatches a left mouse press/release at x,y in the view's current
// viewport.
func (m *Manager) Click(ctx context.Context, viewID string, x, y float64) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	// Reject out-of-viewport coordinates before launching a new session.
	if width, height := m.viewViewport(viewID); !validPoint(x, y, width, height) {
		return nil, errf(CodeInvalidRequest, "click coordinates are outside the viewport")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	if !validPoint(x, y, v.width, v.height) {
		return nil, errf(CodeInvalidRequest, "click coordinates are outside the viewport")
	}
	opCtx, cancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer cancel()
	if _, err := v.cdp.call(opCtx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": x, "y": y, "button": "none", "buttons": 0,
	}); err != nil {
		return nil, mapCDPError(err, CodeNotReady, "click failed")
	}
	if _, err := v.cdp.call(opCtx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1,
	}); err != nil {
		return nil, mapCDPError(err, CodeNotReady, "click failed")
	}
	if _, err := v.cdp.call(opCtx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": 1,
	}); err != nil {
		return nil, mapCDPError(err, CodeNotReady, "click failed")
	}
	if err := m.settle(ctx); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// viewViewport returns the stored viewport without launching a browser. A
// missing or closed view uses the default 412x732 viewport.
func (m *Manager) viewViewport(viewID string) (int, int) {
	m.mu.Lock()
	v := m.views[viewID]
	m.mu.Unlock()
	if v == nil {
		return ViewportWidth, ViewportHeight
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || v.width <= 0 || v.height <= 0 {
		return ViewportWidth, ViewportHeight
	}
	return v.width, v.height
}

// Type inserts text into the focused element using Input.insertText.
func (m *Manager) Type(ctx context.Context, viewID, text string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	if len([]rune(text)) > 4096 {
		return nil, errf(CodeInvalidRequest, "text is too long")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer cancel()
	if _, err := v.cdp.call(opCtx, "Input.insertText", map[string]any{"text": text}); err != nil {
		return nil, mapCDPError(err, CodeNotReady, "type failed")
	}
	if err := m.settle(ctx); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// Key dispatches one whitelisted key press and release.
func (m *Manager) Key(ctx context.Context, viewID, key string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	mapping, ok := lookupKey(key)
	if !ok {
		return nil, errf(CodeUnsupportedKey, "key is not supported")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer cancel()
	if _, err := v.cdp.call(opCtx, "Input.dispatchKeyEvent", keyDownParams(mapping)); err != nil {
		return nil, mapCDPError(err, CodeNotReady, "key failed")
	}
	if _, err := v.cdp.call(opCtx, "Input.dispatchKeyEvent", keyUpParams(mapping)); err != nil {
		return nil, mapCDPError(err, CodeNotReady, "key failed")
	}
	if err := m.settle(ctx); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// Scroll dispatches a mouse wheel event with vertical delta dy.
func (m *Manager) Scroll(ctx context.Context, viewID string, dy float64) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	if dy < -2000 || dy > 2000 {
		return nil, errf(CodeInvalidRequest, "scroll delta is out of range")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer cancel()
	if _, err := v.cdp.call(opCtx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseWheel", "x": float64(v.width) / 2, "y": float64(v.height) / 2, "deltaX": 0, "deltaY": dy,
	}); err != nil {
		return nil, mapCDPError(err, CodeNotReady, "scroll failed")
	}
	if err := m.settle(ctx); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// Back navigates to the previous history entry when one exists.
func (m *Manager) Back(ctx context.Context, viewID string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	if err := m.historyLocked(ctx, v, -1); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// Forward navigates to the next history entry when one exists.
func (m *Manager) Forward(ctx context.Context, viewID string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	if err := m.historyLocked(ctx, v, 1); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// Reload reloads the current page and waits for the load event.
func (m *Manager) Reload(ctx context.Context, viewID string) (*Snapshot, error) {
	ctx = ensureContext(ctx)
	if viewID == "" {
		return nil, errf(CodeInvalidRequest, "view id is required")
	}
	v, err := m.lockView(ctx, viewID)
	if err != nil {
		return nil, err
	}
	defer v.mu.Unlock()
	opCtx, cancel := context.WithTimeout(ctx, m.opts.NavigationTimeout)
	defer cancel()
	sub := v.cdp.subscribe("Page.frameNavigated", "Page.frameStartedLoading", "Page.frameStoppedLoading", "Page.loadEventFired", "Page.navigatedWithinDocument")
	defer v.cdp.unsubscribe(sub)
	if _, err := v.cdp.call(opCtx, "Page.reload", map[string]any{}); err != nil {
		return nil, mapCDPError(err, CodeNavigationFailed, "reload failed")
	}
	if err := waitForNavigation(opCtx, v, sub, false); err != nil {
		return nil, err
	}
	return m.snapshotLocked(ctx, v)
}

// Close kills the view's browser process and is idempotent. The profile is
// retained on disk.
func (m *Manager) Close(ctx context.Context, viewID string) error {
	if viewID == "" {
		return errf(CodeInvalidRequest, "view id is required")
	}
	m.mu.Lock()
	v := m.views[viewID]
	m.mu.Unlock()
	if v == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		m.removeView(viewID, v)
		return nil
	}
	v.closed = true
	m.removeView(viewID, v)
	m.stopView(v)
	return nil
}

// Shutdown closes every browser process and stops idle cleanup.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.stopOnce.Do(func() { close(m.stopCh) })
	m.mu.Lock()
	m.closed = true
	views := make([]*view, 0, len(m.views))
	for id, v := range m.views {
		views = append(views, v)
		delete(m.views, id)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, v := range views {
		wg.Add(1)
		go func(v *view) {
			defer wg.Done()
			v.mu.Lock()
			defer v.mu.Unlock()
			if v.closed {
				return
			}
			v.closed = true
			m.stopView(v)
		}(v)
	}
	wg.Wait()
	m.wg.Wait()
	return nil
}

func (m *Manager) navigateLocked(ctx context.Context, v *view, target string) error {
	opCtx, cancel := context.WithTimeout(ctx, m.opts.NavigationTimeout)
	defer cancel()
	sub := v.cdp.subscribe("Page.frameNavigated", "Page.frameStartedLoading", "Page.frameStoppedLoading", "Page.loadEventFired", "Page.navigatedWithinDocument")
	defer v.cdp.unsubscribe(sub)
	res, err := v.cdp.call(opCtx, "Page.navigate", map[string]any{"url": target})
	if err != nil {
		return mapCDPError(err, CodeNavigationFailed, "navigation failed")
	}
	var nav struct {
		FrameID   string `json:"frameId"`
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	if len(res) > 0 {
		if err := json.Unmarshal(res, &nav); err != nil {
			return errf(CodeNavigationFailed, "navigation failed")
		}
	}
	if nav.ErrorText != "" {
		return errf(CodeNavigationFailed, "navigation failed")
	}
	// A missing loaderId means same-document navigation; the page is already
	// updated, so only give the navigatedWithinDocument event a brief chance.
	if nav.LoaderID == "" {
		softCtx, softCancel := context.WithTimeout(opCtx, time.Second)
		defer softCancel()
		_ = waitForNavigation(softCtx, v, sub, true)
		return nil
	}
	return waitForNavigation(opCtx, v, sub, false)
}

func (m *Manager) historyLocked(ctx context.Context, v *view, delta int) error {
	opCtx, cancel := context.WithTimeout(ctx, m.opts.NavigationTimeout)
	defer cancel()
	res, err := v.cdp.call(opCtx, "Page.getNavigationHistory", map[string]any{})
	if err != nil {
		return mapCDPError(err, CodeNavigationFailed, "history failed")
	}
	var history struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID  int64  `json:"id"`
			URL string `json:"url"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(res, &history); err != nil {
		return errf(CodeNavigationFailed, "history failed")
	}
	next := history.CurrentIndex + delta
	if next < 0 || next >= len(history.Entries) {
		return nil
	}
	sub := v.cdp.subscribe("Page.frameNavigated", "Page.frameStartedLoading", "Page.frameStoppedLoading", "Page.loadEventFired", "Page.navigatedWithinDocument")
	defer v.cdp.unsubscribe(sub)
	if _, err := v.cdp.call(opCtx, "Page.navigateToHistoryEntry", map[string]any{"entryId": history.Entries[next].ID}); err != nil {
		return mapCDPError(err, CodeNavigationFailed, "history failed")
	}
	return waitForNavigation(opCtx, v, sub, false)
}

// waitForNavigation waits for the top-level frame to finish loading. A
// same-document navigation completes on navigatedWithinDocument. soft ignores
// a timeout after the navigation command already succeeded.
func waitForNavigation(ctx context.Context, v *view, sub *cdpSubscription, soft bool) error {
	timer := time.NewTimer(navigationWait(ctx))
	defer timer.Stop()
	mainStarted := false
	for {
		select {
		case ev := <-sub.ch:
			switch ev.Method {
			case "Page.navigatedWithinDocument", "Page.loadEventFired":
				return nil
			case "Page.frameStartedLoading":
				if isMainFrame(ev.Params, v.frameID) {
					mainStarted = true
				}
			case "Page.frameStoppedLoading":
				// Some navigations (for example bfcache restores during
				// history traversal) stop loading without a load event.
				if mainStarted && isMainFrame(ev.Params, v.frameID) {
					return nil
				}
			case "Page.frameNavigated":
				if isTopFrame(ev.Params) {
					// The new document is committing; keep waiting for load.
				}
			}
		case <-timer.C:
			if soft {
				return nil
			}
			return errf(CodeTimeout, "navigation timed out")
		case <-v.exitCh:
			return errf(CodeNotReady, "browser is not running")
		case <-ctx.Done():
			if soft {
				return nil
			}
			return errf(CodeTimeout, "navigation timed out")
		}
	}
}

// navigationWait returns the remaining time until ctx's deadline, capped at
// the navigation timeout. A timer is used so waitForNavigation can implement
// the soft-timeout case separately from caller cancellation.
func navigationWait(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		d := time.Until(deadline)
		if d < 0 {
			return 0
		}
		return d
	}
	return defaultNavigationTimeout
}

func isTopFrame(params json.RawMessage) bool {
	var ev struct {
		Frame struct {
			ParentID string `json:"parentId"`
		} `json:"frame"`
	}
	if len(params) == 0 || json.Unmarshal(params, &ev) != nil {
		return false
	}
	return ev.Frame.ParentID == ""
}

func isMainFrame(params json.RawMessage, mainFrameID string) bool {
	var ev struct {
		FrameID string `json:"frameId"`
	}
	if len(params) == 0 || json.Unmarshal(params, &ev) != nil {
		return false
	}
	return mainFrameID != "" && ev.FrameID == mainFrameID
}

func (m *Manager) snapshotLocked(ctx context.Context, v *view) (*Snapshot, error) {
	meta, err := m.readMetadata(ctx, v)
	if err != nil {
		return nil, err
	}
	jpeg, err := m.captureScreenshot(ctx, v)
	if err != nil {
		return nil, err
	}
	elements := meta.Elements
	if elements == nil {
		elements = []Element{}
	}
	result := map[string]any{
		"url":               meta.URL,
		"title":             meta.Title,
		"width":             v.width,
		"height":            v.height,
		"elements":          elements,
		"elementsTruncated": meta.ElementsTruncated,
	}
	return &Snapshot{Result: result, JPEG: jpeg}, nil
}

func (m *Manager) readMetadata(ctx context.Context, v *view) (*SnapshotMeta, error) {
	opCtx, cancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer cancel()
	res, err := v.cdp.call(opCtx, "Runtime.evaluate", map[string]any{
		"expression":    elementExtractionScript,
		"returnByValue": true,
		"awaitPromise":  false,
	})
	if err != nil {
		return nil, mapCDPError(err, CodeNotReady, "page is not ready")
	}
	var eval struct {
		Result struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails json.RawMessage `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &eval); err != nil {
		return nil, errf(CodeNotReady, "page is not ready")
	}
	if len(eval.ExceptionDetails) > 0 && string(eval.ExceptionDetails) != "null" {
		return nil, errf(CodeNotReady, "page is not ready")
	}
	var raw string
	if err := json.Unmarshal(eval.Result.Value, &raw); err != nil {
		return nil, errf(CodeNotReady, "page is not ready")
	}
	meta, err := parseSnapshotMetaForViewport(raw, v.width, v.height)
	if err != nil {
		return nil, errf(CodeNotReady, "page is not ready")
	}
	return meta, nil
}

func (m *Manager) captureScreenshot(ctx context.Context, v *view) ([]byte, error) {
	opCtx, cancel := context.WithTimeout(ctx, m.opts.CommandTimeout)
	defer cancel()
	res, err := v.cdp.call(opCtx, "Page.captureScreenshot", map[string]any{
		"format":                "jpeg",
		"quality":               CaptureQuality,
		"captureBeyondViewport": false,
		"fromSurface":           true,
	})
	if err != nil {
		return nil, mapCDPError(err, CodeNotReady, "screenshot failed")
	}
	var shot struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &shot); err != nil || shot.Data == "" {
		return nil, errf(CodeNotReady, "screenshot failed")
	}
	data, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return nil, errf(CodeNotReady, "screenshot failed")
	}
	if len(data) <= MaxPayloadBytes {
		return data, nil
	}
	out, err := fitJPEGPreservingSize(data, MaxPayloadBytes)
	if err != nil {
		if errors.Is(err, ErrSnapshotTooLarge) {
			return nil, ErrSnapshotTooLarge
		}
		return nil, errf(CodeNotReady, "screenshot failed")
	}
	return out, nil
}

func (m *Manager) settle(ctx context.Context) error {
	timer := time.NewTimer(m.opts.InputDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return errf(CodeTimeout, "browser operation timed out")
	}
}

func validViewportSize(width, height float64) bool {
	if math.IsNaN(width) || math.IsNaN(height) || math.IsInf(width, 0) || math.IsInf(height, 0) {
		return false
	}
	if width != math.Trunc(width) || height != math.Trunc(height) {
		return false
	}
	return width >= MinViewportWidth && width <= MaxViewportWidth &&
		height >= MinViewportHeight && height <= MaxViewportHeight
}

func validPoint(x, y float64, width, height int) bool {
	return x == x && y == y && x >= 0 && x < float64(width) && y >= 0 && y < float64(height)
}

func mapCDPError(err error, code, message string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errCDPTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return errf(CodeTimeout, "browser operation timed out")
	}
	if errors.Is(err, errCDPClosed) {
		return errf(CodeNotReady, "browser is not running")
	}
	var ce *cdpError
	if errors.As(err, &ce) {
		return &Error{Code: code, Message: message}
	}
	return &Error{Code: code, Message: message}
}
