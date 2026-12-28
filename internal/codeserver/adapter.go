// Package codeserver supervises an isolated loopback code-server process for
// the platform's managed built-in code-server Web app. It allocates a loopback
// port, launches code-server with fixed safe flags, validates health, and never
// exposes the raw port to clients. The process tree is killed on Stop/plugin
// shutdown; no automatic restart is performed.
package codeserver

import (
	"context"
	"encoding/json"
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultStartupTimeout = 60 * time.Second
	defaultStopTimeout    = 5 * time.Second
	defaultHealthInterval = 5 * time.Second
	healthFailureLimit    = 3
	portBindAttempts      = 2
)

// Options configures one code-server process.
type Options struct {
	Command        string
	Workspace      string
	UserDataDir    string
	ExtensionsDir  string
	ConfigFile     string
	Logger         *slog.Logger
	StartupTimeout time.Duration
	StopTimeout    time.Duration
}

// Adapter supervises one code-server process.
type Adapter struct {
	opts Options
	log  *slog.Logger

	mu             sync.Mutex
	started        bool
	stopped        bool
	ready          bool
	upstream       *url.URL
	cmd            *exec.Cmd
	exitErr        error
	done           chan struct{}
	procDone       chan struct{}
	doneOnce       sync.Once
	healthInterval time.Duration
	healthLimit    int
}

// New validates static options; it does not start code-server.
func New(opts Options) (*Adapter, error) {
	if strings.TrimSpace(opts.Command) == "" || strings.TrimSpace(opts.Command) != opts.Command || strings.ContainsAny(opts.Command, " \t\r\n;&|`$<>()\\\"'") {
		return nil, errors.New("codeserver: invalid command")
	}
	if opts.Workspace == "" || !filepath.IsAbs(opts.Workspace) {
		return nil, errors.New("codeserver: workspace must be an absolute path")
	}
	if info, err := os.Stat(opts.Workspace); err != nil || !info.IsDir() {
		return nil, errors.New("codeserver: workspace must be an existing directory")
	}
	if opts.UserDataDir == "" || !filepath.IsAbs(opts.UserDataDir) {
		return nil, errors.New("codeserver: user-data dir must be an absolute path")
	}
	if opts.ExtensionsDir == "" || !filepath.IsAbs(opts.ExtensionsDir) {
		return nil, errors.New("codeserver: extensions dir must be an absolute path")
	}
	if opts.ConfigFile == "" || !filepath.IsAbs(opts.ConfigFile) {
		return nil, errors.New("codeserver: config file must be an absolute path")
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
		opts:           opts,
		log:            opts.Logger,
		done:           make(chan struct{}),
		healthInterval: defaultHealthInterval,
		healthLimit:    healthFailureLimit,
	}, nil
}

// Start launches code-server, waits for a healthy loopback endpoint, and
// starts the post-start health watcher. A port bind conflict is retried once
// with a fresh ephemeral port.
func (a *Adapter) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.started || a.stopped {
		a.mu.Unlock()
		return errors.New("codeserver: adapter already started or stopped")
	}
	a.started = true
	a.mu.Unlock()

	if err := ensurePrivateDir(a.opts.UserDataDir); err != nil {
		return a.fail(fmt.Errorf("codeserver: prepare user-data dir: %w", err))
	}
	if err := ensurePrivateDir(a.opts.ExtensionsDir); err != nil {
		return a.fail(fmt.Errorf("codeserver: prepare extensions dir: %w", err))
	}
	if err := ensureConfigFile(a.opts.ConfigFile); err != nil {
		return a.fail(fmt.Errorf("codeserver: prepare config: %w", err))
	}
	command, err := exec.LookPath(a.opts.Command)
	if err != nil {
		return a.fail(fmt.Errorf("codeserver: command not found: %w", err))
	}

	var lastErr error
	for attempt := 0; attempt < portBindAttempts; attempt++ {
		port, err := freeLoopbackPort()
		if err != nil {
			lastErr = err
			continue
		}
		cmd := exec.Command(command, buildArgs(port, a.opts)...)
		cmd.Env = minimalEnv(a.opts.UserDataDir, a.opts.ConfigFile)
		cmd.Dir = a.opts.Workspace
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
		// code-server extension/agent logs may include host paths; the plugin
		// only reports status/errors and discards child logs.
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		if err := cmd.Start(); err != nil {
			lastErr = errors.New("codeserver: start process failed")
			continue
		}
		waitCh := make(chan error, 1)
		procDone := make(chan struct{})
		go func() {
			err := cmd.Wait()
			waitCh <- err
			close(procDone)
		}()
		if err := a.waitHealthy(ctx, port, waitCh); err != nil {
			lastErr = err
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			select {
			case <-waitCh:
			case <-time.After(2 * time.Second):
			}
			continue
		}
		a.mu.Lock()
		a.cmd = cmd
		a.procDone = procDone
		a.upstream = &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
		a.ready = true
		a.mu.Unlock()
		go func() {
			err := <-waitCh
			<-procDone
			a.mu.Lock()
			a.ready = false
			a.exitErr = err
			a.mu.Unlock()
			a.closeDone()
		}()
		go a.watch()
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("codeserver: could not allocate a loopback port")
	}
	return a.fail(lastErr)
}

func (a *Adapter) fail(err error) error {
	a.mu.Lock()
	a.ready = false
	if a.exitErr == nil {
		a.exitErr = err
	}
	a.mu.Unlock()
	a.closeDone()
	return err
}

func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, errors.New("codeserver: allocate loopback port failed")
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port < 1 || addr.Port > 65535 {
		return 0, errors.New("codeserver: invalid loopback port")
	}
	return addr.Port, nil
}

func buildArgs(port int, opts Options) []string {
	return []string{
		"--bind-addr", "127.0.0.1:" + strconv.Itoa(port),
		"--auth", "none",
		"--disable-telemetry",
		"--disable-update-check",
		"--disable-proxy",
		"--user-data-dir", opts.UserDataDir,
		"--extensions-dir", opts.ExtensionsDir,
		"--config", opts.ConfigFile,
		opts.Workspace,
	}
}

func minimalEnv(home, configFile string) []string {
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
	// No PASSWORD/HASHED_PASSWORD, SSH agent, host tokens, or personal
	// code-server config. HOME is the isolated app data directory.
	return []string{
		"HOME=" + home,
		"PATH=" + path,
		"LANG=" + lang,
		"TZ=" + tz,
		"CODE_SERVER_CONFIG=" + configFile,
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

func ensureConfigFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("config path exists but is not a regular file")
		}
		return os.Chmod(path, 0o600)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(path, []byte("{}\n"), 0o600)
}

func (a *Adapter) waitHealthy(ctx context.Context, port int, waitCh <-chan error) error {
	timeout := a.opts.StartupTimeout
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-waitCh:
			if err == nil {
				return errors.New("codeserver: process exited before health check")
			}
			return errors.New("codeserver: process exited before health check")
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("codeserver: timed out waiting for healthz")
		case <-ticker.C:
			if a.healthz(port) == nil && a.rootOK(port) == nil {
				return nil
			}
		}
	}
}

func newLoopbackClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}}
}

func (a *Adapter) healthz(port int) error {
	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/healthz"
	resp, err := newLoopbackClient(2 * time.Second).Get(url)
	if err != nil {
		return errors.New("codeserver: healthz unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("codeserver: healthz HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return errors.New("codeserver: healthz read failed")
	}
	var payload struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || (payload.Status != "expired" && payload.Status != "alive") {
		return errors.New("codeserver: healthz response is not expired/alive")
	}
	return nil
}

func (a *Adapter) rootOK(port int) error {
	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	client := newLoopbackClient(2 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(url)
	if err != nil {
		return errors.New("codeserver: root unreachable")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32<<10))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusMovedPermanently && resp.StatusCode != http.StatusTemporaryRedirect {
		return fmt.Errorf("codeserver: root HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *Adapter) watch() {
	interval := a.healthInterval
	if interval <= 0 {
		interval = defaultHealthInterval
	}
	limit := a.healthLimit
	if limit <= 0 {
		limit = healthFailureLimit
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
		a.mu.Lock()
		up := a.upstream
		a.mu.Unlock()
		if up == nil {
			continue
		}
		port, err := strconv.Atoi(up.Port())
		if err != nil {
			failures++
		} else if err := a.healthz(port); err != nil {
			failures++
		} else {
			failures = 0
			continue
		}
		if failures < limit {
			continue
		}
		a.mu.Lock()
		a.ready = false
		if a.exitErr == nil {
			a.exitErr = errors.New("codeserver: code-server became unhealthy")
		}
		a.mu.Unlock()
		a.closeDone()
		return
	}
}

// URL returns the code-server loopback URL, or nil before ready.
func (a *Adapter) URL() *url.URL {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.upstream == nil {
		return nil
	}
	u := *a.upstream
	return &u
}

// Done closes when code-server exits, becomes unhealthy, or is stopped.
func (a *Adapter) Done() <-chan struct{} { return a.done }

// Err returns the terminal error/last process exit error.
func (a *Adapter) Err() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.exitErr
}

// Stop kills the code-server process group (SIGTERM then SIGKILL) and waits
// for the main process; the platform's view/session lifecycle is managed by
// the plugin.
func (a *Adapter) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return nil
	}
	a.stopped = true
	a.ready = false
	cmd := a.cmd
	procDone := a.procDone
	a.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		a.closeDone()
		return nil
	}
	if procDone != nil {
		select {
		case <-procDone:
			a.closeDone()
			return nil
		default:
		}
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	timer := time.NewTimer(a.opts.StopTimeout)
	defer timer.Stop()
	select {
	case <-procDone:
		a.closeDone()
		return nil
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-procDone:
		case <-time.After(2 * time.Second):
		}
		a.closeDone()
		return ctx.Err()
	case <-timer.C:
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-procDone:
			a.closeDone()
			return nil
		case <-time.After(2 * time.Second):
			a.closeDone()
			return errors.New("codeserver: process did not exit after SIGKILL")
		}
	}
}

func (a *Adapter) closeDone() {
	a.doneOnce.Do(func() { close(a.done) })
}
