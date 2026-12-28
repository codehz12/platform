package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestViewDirNameHashesViewID(t *testing.T) {
	a := viewDirName("view-1")
	b := viewDirName("view-1")
	c := viewDirName("view-2")
	if a != b {
		t.Fatalf("viewDirName not deterministic: %q != %q", a, b)
	}
	if a == c {
		t.Fatalf("different views hashed to the same directory: %q", a)
	}
	if len(a) != 32 || strings.Contains(a, "view") {
		t.Fatalf("viewDirName = %q, want 32 hex chars without the view id", a)
	}
}

func TestNewManagerValidatesOptions(t *testing.T) {
	if _, err := NewManager(Options{ProfileDir: t.TempDir()}); err == nil {
		t.Fatal("NewManager accepted empty command")
	}
	if _, err := NewManager(Options{Command: "chrome"}); err == nil {
		t.Fatal("NewManager accepted empty profile dir")
	}
	m, err := NewManager(Options{Command: "chrome", ProfileDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	if err := m.Close(context.Background(), "missing"); err != nil {
		t.Fatalf("Close of missing view: %v", err)
	}
	if err := m.Close(context.Background(), ""); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("Close empty view error = %v, want %s", err, CodeInvalidRequest)
	}
	if _, err := m.Open(context.Background(), "v", "file:///etc/passwd"); ErrorCode(err) != CodeInvalidURL {
		t.Fatalf("Open file URL error = %v, want %s", err, CodeInvalidURL)
	}
	if _, err := m.Click(context.Background(), "v", 500, 10); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("out-of-viewport click error = %v, want %s", err, CodeInvalidRequest)
	}
	if _, err := m.Scroll(context.Background(), "v", 2001); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("out-of-range scroll error = %v, want %s", err, CodeInvalidRequest)
	}
	if _, err := m.Key(context.Background(), "v", "F1"); ErrorCode(err) != CodeUnsupportedKey {
		t.Fatalf("unsupported key error = %v, want %s", err, CodeUnsupportedKey)
	}
	if _, err := m.Type(context.Background(), "v", strings.Repeat("x", 4097)); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("oversized type error = %v, want %s", err, CodeInvalidRequest)
	}
}

func TestResizeRejectsInvalidViewport(t *testing.T) {
	m, err := NewManager(Options{Command: "chrome", ProfileDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	ctx := context.Background()

	valid := []struct{ w, h float64 }{
		{MinViewportWidth, MinViewportHeight},
		{MaxViewportWidth, MaxViewportHeight},
		{390, 500},
	}
	for _, tc := range valid {
		if !validViewportSize(tc.w, tc.h) {
			t.Errorf("validViewportSize(%v, %v) = false, want true", tc.w, tc.h)
		}
	}
	invalid := []struct {
		name string
		w, h float64
	}{
		{"too narrow", MinViewportWidth - 1, 500},
		{"too wide", MaxViewportWidth + 1, 500},
		{"too short", 390, MinViewportHeight - 1},
		{"too tall", 390, MaxViewportHeight + 1},
		{"fractional width", 390.5, 500},
		{"fractional height", 390, 500.25},
		{"NaN width", math.NaN(), 500},
		{"infinite height", 390, math.Inf(1)},
		{"zero", 0, 0},
	}
	for _, tc := range invalid {
		if _, err := m.Resize(ctx, "view-invalid", tc.w, tc.h); ErrorCode(err) != CodeInvalidRequest {
			t.Errorf("%s: Resize error = %v, want %s", tc.name, err, CodeInvalidRequest)
		}
	}
	if _, err := m.Resize(ctx, "", 390, 500); ErrorCode(err) != CodeInvalidRequest {
		t.Errorf("empty view Resize error = %v, want %s", err, CodeInvalidRequest)
	}
}

func TestSetViewportUpdatesViewAndCDP(t *testing.T) {
	m, err := NewManager(Options{
		Command:        "chrome",
		ProfileDir:     t.TempDir(),
		CommandTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })

	overrides := make(chan map[string]any, 4)
	client, _ := newCDPTestClient(t, func(ctx context.Context, conn *websocket.Conn, req testCDPRequest) bool {
		if req.Method == "Emulation.setDeviceMetricsOverride" {
			var params map[string]any
			if err := json.Unmarshal(req.Params, &params); err != nil {
				t.Errorf("decode override params: %v", err)
				return false
			}
			overrides <- params
			writeTestCDP(t, ctx, conn, map[string]any{"id": req.ID, "result": map[string]any{}})
		}
		return true
	})
	v := &view{id: "view-resize", cdp: client, width: ViewportWidth, height: ViewportHeight}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := m.setViewportLocked(ctx, v, 390, 500); err != nil {
		t.Fatalf("setViewportLocked: %v", err)
	}
	if v.width != 390 || v.height != 500 {
		t.Errorf("view viewport = %dx%d, want 390x500", v.width, v.height)
	}
	params := <-overrides
	if params["width"] != float64(390) || params["height"] != float64(500) ||
		params["deviceScaleFactor"] != float64(1) || params["mobile"] != emulationMobile {
		t.Errorf("override params = %+v", params)
	}

	if err := m.setViewportLocked(ctx, v, 600, 800); err != nil {
		t.Fatalf("setViewportLocked second call: %v", err)
	}
	if v.width != 600 || v.height != 800 {
		t.Errorf("view viewport after second resize = %dx%d, want 600x800", v.width, v.height)
	}
	params = <-overrides
	if params["width"] != float64(600) || params["height"] != float64(800) {
		t.Errorf("second override params = %+v", params)
	}
}

func findChrome(t *testing.T) string {
	t.Helper()
	for _, env := range []string{"PLATFORM_BROWSER_CHROME", "BROWSER_CHROME"} {
		if p := strings.TrimSpace(os.Getenv(env)); p != "" {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p
			}
			t.Skipf("%s points to a missing Chrome binary", env)
		}
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Skip("Chromium not found; set PLATFORM_BROWSER_CHROME to run the browser integration test")
	return ""
}

const integrationFirstPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Browser Test</title>
<style>body{margin:0;height:2000px} button,input,a{position:absolute}</style></head>
<body onscroll="document.title='scroll:'+Math.round(window.scrollY)">
<button id="btn" style="left:10px;top:10px;width:100px;height:40px" onclick="document.title='clicked'">Click me</button>
<input id="name" placeholder="Your name" style="left:10px;top:60px;width:200px;height:30px" oninput="document.title='typed:'+this.value">
<a href="/second" style="left:10px;top:100px;width:120px;height:30px">Second page</a>
<div style="position:absolute;left:10px;top:150px;width:200px;height:30px">Just text</div>
</body></html>`

const integrationSecondPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Second</title></head>
<body style="margin:0"><a href="/" style="position:absolute;left:10px;top:10px;width:100px;height:30px">Back home</a></body></html>`

func findElement(elements []Element, tag, name string) (Element, bool) {
	for _, e := range elements {
		if e.Tag == tag && e.Name == name {
			return e, true
		}
	}
	return Element{}, false
}

func checkSnapshot(t *testing.T, snap *Snapshot) []Element {
	t.Helper()
	return checkSnapshotDims(t, snap, ViewportWidth, ViewportHeight)
}

func checkSnapshotDims(t *testing.T, snap *Snapshot, width, height int) []Element {
	t.Helper()
	if snap == nil {
		t.Fatal("nil snapshot")
	}
	if snap.Result["width"] != width || snap.Result["height"] != height {
		t.Errorf("snapshot size = %v x %v, want %d x %d", snap.Result["width"], snap.Result["height"], width, height)
	}
	if len(snap.JPEG) == 0 || len(snap.JPEG) > MaxPayloadBytes {
		t.Errorf("snapshot JPEG length = %d, want 1..%d", len(snap.JPEG), MaxPayloadBytes)
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(snap.JPEG))
	if err != nil {
		t.Errorf("snapshot payload is not a JPEG: %v", err)
	} else if config.Width != width || config.Height != height {
		t.Errorf("snapshot JPEG size = %d x %d, want %d x %d", config.Width, config.Height, width, height)
	}
	if _, err := jpeg.Decode(bytes.NewReader(snap.JPEG)); err != nil {
		t.Errorf("snapshot payload is not a JPEG: %v", err)
	}
	elements, ok := snap.Result["elements"].([]Element)
	if !ok {
		t.Fatalf("elements result has type %T", snap.Result["elements"])
	}
	if len(elements) > MaxElements {
		t.Errorf("elements = %d, want <= %d", len(elements), MaxElements)
	}
	return elements
}

func TestManagerIntegrationWithChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chromium integration test in -short mode")
	}
	chrome := findChrome(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/second" {
			_, _ = io.WriteString(w, integrationSecondPage)
			return
		}
		_, _ = io.WriteString(w, integrationFirstPage)
	}))
	defer server.Close()

	profileDir := t.TempDir()
	m, err := NewManager(Options{
		Command:     chrome,
		ProfileDir:  profileDir,
		IdleTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	snap, err := m.Open(ctx, "view-it", server.URL+"/")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	elements := checkSnapshot(t, snap)
	if snap.Result["title"] != "Browser Test" {
		t.Errorf("initial title = %v", snap.Result["title"])
	}
	button, ok := findElement(elements, "button", "Click me")
	if !ok {
		t.Fatalf("button not found in elements: %+v", elements)
	}
	input, ok := findElement(elements, "input", "Your name")
	if !ok {
		t.Fatalf("input not found in elements: %+v", elements)
	}
	if _, ok := findElement(elements, "a", "Second page"); !ok {
		t.Fatalf("link not found in elements: %+v", elements)
	}

	// Click the button and observe the page title change.
	snap, err = m.Click(ctx, "view-it", button.X+button.Width/2, button.Y+button.Height/2)
	if err != nil {
		t.Fatalf("Click: %v", err)
	}
	checkSnapshot(t, snap)
	if snap.Result["title"] != "clicked" {
		t.Errorf("title after click = %v, want clicked", snap.Result["title"])
	}

	// Focus the input, type a secret, and verify the element name still does
	// not expose the typed value.
	snap, err = m.Click(ctx, "view-it", input.X+input.Width/2, input.Y+input.Height/2)
	if err != nil {
		t.Fatalf("Click input: %v", err)
	}
	snap, err = m.Type(ctx, "view-it", "secret-value")
	if err != nil {
		t.Fatalf("Type: %v", err)
	}
	elements = checkSnapshot(t, snap)
	if snap.Result["title"] != "typed:secret-value" {
		t.Errorf("title after type = %v", snap.Result["title"])
	}
	typedInput, ok := findElement(elements, "input", "Your name")
	if !ok {
		t.Fatalf("input lost its placeholder-derived name after typing: %+v", elements)
	}
	if strings.Contains(typedInput.Name, "secret") {
		t.Errorf("element name leaked typed input: %q", typedInput.Name)
	}

	snap, err = m.Key(ctx, "view-it", "Backspace")
	if err != nil {
		t.Fatalf("Key Backspace: %v", err)
	}
	checkSnapshot(t, snap)
	if snap.Result["title"] != "typed:secret-valu" {
		t.Errorf("title after backspace = %v", snap.Result["title"])
	}
	if _, err := m.Key(ctx, "view-it", "F1"); ErrorCode(err) != CodeUnsupportedKey {
		t.Errorf("unsupported key error = %v, want %s", err, CodeUnsupportedKey)
	}

	snap, err = m.Scroll(ctx, "view-it", 400)
	if err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	checkSnapshot(t, snap)
	title, _ := snap.Result["title"].(string)
	if !strings.HasPrefix(title, "scroll:") || title == "scroll:0" {
		t.Errorf("title after scroll = %q, want a positive scroll offset", title)
	}

	snap, err = m.Navigate(ctx, "view-it", server.URL+"/second")
	if err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	checkSnapshot(t, snap)
	if snap.Result["title"] != "Second" || !strings.HasSuffix(snap.Result["url"].(string), "/second") {
		t.Errorf("second page result = title %v url %v", snap.Result["title"], snap.Result["url"])
	}

	snap, err = m.Back(ctx, "view-it")
	if err != nil {
		t.Fatalf("Back: %v", err)
	}
	checkSnapshot(t, snap)
	if snap.Result["title"] == "Second" || !strings.HasSuffix(snap.Result["url"].(string), "/") {
		t.Errorf("back result = title %v url %v", snap.Result["title"], snap.Result["url"])
	}

	snap, err = m.Forward(ctx, "view-it")
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	checkSnapshot(t, snap)
	if snap.Result["title"] != "Second" {
		t.Errorf("forward title = %v", snap.Result["title"])
	}

	snap, err = m.Reload(ctx, "view-it")
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	checkSnapshot(t, snap)
	if snap.Result["title"] != "Second" {
		t.Errorf("reload title = %v", snap.Result["title"])
	}

	m.mu.Lock()
	v := m.views["view-it"]
	m.mu.Unlock()
	if v == nil {
		t.Fatal("view missing before close")
	}
	v.mu.Lock()
	pid := 0
	if v.cmd != nil && v.cmd.Process != nil {
		pid = v.cmd.Process.Pid
	}
	v.mu.Unlock()
	if pid == 0 {
		t.Fatal("view has no running process before close")
	}
	if err := m.Close(ctx, "view-it"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("process group %d still alive after Close", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := m.Close(ctx, "view-it"); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}

	profile := filepath.Join(profileDir, viewDirName("view-it"))
	info, err := os.Stat(profile)
	if err != nil {
		t.Fatalf("profile dir missing after close: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("profile dir mode = %v, want directory 0700", info.Mode())
	}

	// A new view with no URL starts on about:blank and can be reloaded.
	blank, err := m.Open(ctx, "view-blank", "")
	if err != nil {
		t.Fatalf("Open about:blank: %v", err)
	}
	checkSnapshot(t, blank)
	if blank.Result["url"] != "about:blank" {
		t.Errorf("initial blank url = %v, want about:blank", blank.Result["url"])
	}
	blank, err = m.Reload(ctx, "view-blank")
	if err != nil {
		t.Fatalf("Reload about:blank: %v", err)
	}
	checkSnapshot(t, blank)
	if err := m.Close(ctx, "view-blank"); err != nil {
		t.Fatalf("Close about:blank view: %v", err)
	}
}

const integrationResizePage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Resize Test</title>
<style>body{margin:0;height:2000px} button{position:fixed}</style></head>
<body onscroll="document.title='scroll:'+Math.round(window.scrollY)">
<button id="btn" style="left:10px;top:10px;width:100px;height:40px" onclick="document.title='clicked'">Click me</button>
<button id="far" style="left:450px;top:10px;width:100px;height:40px" onclick="document.title='far-clicked'">Far</button>
</body></html>`

func TestManagerResizeIntegrationWithChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chromium integration test in -short mode")
	}
	chrome := findChrome(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, integrationResizePage)
	}))
	defer server.Close()

	profileDir := t.TempDir()
	m, err := NewManager(Options{
		Command:     chrome,
		ProfileDir:  profileDir,
		IdleTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	snap, err := m.Open(ctx, "view-resize", server.URL+"/")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	elements := checkSnapshot(t, snap)
	if _, ok := findElement(elements, "button", "Far"); ok {
		t.Fatalf("far element should be outside the default 412px viewport: %+v", elements)
	}

	// The page deliberately has no viewport meta tag, so mobile emulation that
	// expands the layout viewport would break screenshot-coordinate element
	// geometry here.
	snap, err = m.Resize(ctx, "view-resize", 390, 500)
	if err != nil {
		t.Fatalf("Resize 390x500: %v", err)
	}
	elements = checkSnapshotDims(t, snap, 390, 500)
	if _, ok := findElement(elements, "button", "Far"); ok {
		t.Errorf("far element should be clipped after resize to 390px: %+v", elements)
	}
	if _, err := m.Click(ctx, "view-resize", 500, 10); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("click at old 600px coordinate error = %v, want %s", err, CodeInvalidRequest)
	}
	button, ok := findElement(elements, "button", "Click me")
	if !ok {
		t.Fatalf("button not found after resize: %+v", elements)
	}
	snap, err = m.Click(ctx, "view-resize", button.X+button.Width/2, button.Y+button.Height/2)
	if err != nil {
		t.Fatalf("Click after resize: %v", err)
	}
	checkSnapshotDims(t, snap, 390, 500)
	if snap.Result["title"] != "clicked" {
		t.Errorf("title after resized click = %v, want clicked", snap.Result["title"])
	}
	snap, err = m.Scroll(ctx, "view-resize", 400)
	if err != nil {
		t.Fatalf("Scroll after resize: %v", err)
	}
	checkSnapshotDims(t, snap, 390, 500)
	title, _ := snap.Result["title"].(string)
	if !strings.HasPrefix(title, "scroll:") || title == "scroll:0" {
		t.Errorf("title after resized scroll = %q, want a positive scroll offset", title)
	}
	snap, err = m.Snapshot(ctx, "view-resize")
	if err != nil {
		t.Fatalf("Snapshot after resize: %v", err)
	}
	checkSnapshotDims(t, snap, 390, 500)

	// Growing the viewport exposes elements beyond the previous width and
	// widens click bounds.
	snap, err = m.Resize(ctx, "view-resize", 600, 800)
	if err != nil {
		t.Fatalf("Resize 600x800: %v", err)
	}
	elements = checkSnapshotDims(t, snap, 600, 800)
	far, ok := findElement(elements, "button", "Far")
	if !ok {
		t.Fatalf("far element not found after growing to 600px: %+v", elements)
	}
	if far.X != 450 || far.Y != 10 {
		t.Errorf("far element geometry = %+v, want x=450 y=10", far)
	}
	snap, err = m.Click(ctx, "view-resize", far.X+far.Width/2, far.Y+far.Height/2)
	if err != nil {
		t.Fatalf("Click far element after resize: %v", err)
	}
	checkSnapshotDims(t, snap, 600, 800)
	if snap.Result["title"] != "far-clicked" {
		t.Errorf("title after far click = %v, want far-clicked", snap.Result["title"])
	}

	snap, err = m.Resize(ctx, "view-resize", MaxViewportWidth, MaxViewportHeight)
	if err != nil {
		t.Fatalf("Resize maximum: %v", err)
	}
	checkSnapshotDims(t, snap, MaxViewportWidth, MaxViewportHeight)
	snap, err = m.Resize(ctx, "view-resize", MinViewportWidth, MinViewportHeight)
	if err != nil {
		t.Fatalf("Resize minimum: %v", err)
	}
	checkSnapshotDims(t, snap, MinViewportWidth, MinViewportHeight)
	if err := m.Close(ctx, "view-resize"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
