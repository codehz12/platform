package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"platform/internal/adminrpc"
	"platform/internal/config"
)

// setupOptions is the host-local configuration wizard input. It deliberately
// never accepts a token, pairing code, or any secret: setup only writes the
// non-secret TOML configuration and guides the user through the local service.
type setupOptions struct {
	configPath         string
	workspace          string
	origin             string
	port               int
	portSet            bool
	force              bool
	nonInteractive     bool
	startService       bool
	hostterm           bool
	hosttermSet        bool
	hosttermSources    string
	hosttermSourcesSet bool
}

const setupUsageText = `usage: platform setup [options]

Host-local configuration wizard (does not require platformd to be running).
It writes ~/.config/platform/config.toml (or PLATFORM_CONFIG/--config), checks
the workspace and Tailscale DNS name, and optionally enables/starts the user
systemd service. It never edits Tailscale Serve, enables linger, or writes
pairing codes/tokens to disk.

options:
  --config PATH          config file (default: PLATFORM_CONFIG or ~/.config/platform/config.toml)
  --workspace DIR        absolute workspace path (default: existing config or ~/workspace)
  --port N               loopback listen port (default: existing config or 8787)
  --origin URL           exact PWA HTTPS origin (default: existing config or https://<tailscale-dns>)
  --hostterm             enable host mux session discovery (existing tmux/screen sessions)
  --hostterm=false       disable host mux session discovery
  --hostterm-sources LIST
                         comma-separated tmux,screen sources (implies --hostterm)
  --force                overwrite an existing config (a 0600 .bak.<time> backup is made)
  --non-interactive      do not prompt; missing required values fail
  --start-service        with systemd present, run systemctl --user daemon-reload and enable --now
  -h, --help             show this help
`

// setupDeps makes the wizard testable without touching the real user's home,
// systemd bus, or Tailscale. Production uses the defaults below.
type setupDeps struct {
	in          io.Reader
	out         io.Writer
	getenv      func(string) string
	runCommand  func(ctx context.Context, name string, args ...string) (string, error)
	lookPath    func(string) (string, error)
	adminStatus func(ctx context.Context, runtimeDir string) (adminrpc.Status, error)
	adminPair   func(ctx context.Context, runtimeDir string) (adminrpc.PairResult, error)
	now         func() time.Time
}

func defaultSetupDeps(in io.Reader, getenv func(string) string, out io.Writer) setupDeps {
	if getenv == nil {
		getenv = os.Getenv
	}
	return setupDeps{
		in:         in,
		out:        out,
		getenv:     getenv,
		runCommand: runHostCommand,
		lookPath:   exec.LookPath,
		adminStatus: func(ctx context.Context, runtimeDir string) (adminrpc.Status, error) {
			client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
			defer func() { _ = client.Close() }()
			return client.Status(ctx)
		},
		adminPair: func(ctx context.Context, runtimeDir string) (adminrpc.PairResult, error) {
			client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
			defer func() { _ = client.Close() }()
			return client.Pair(ctx)
		},
		now: time.Now,
	}
}

func runSetup(ctx context.Context, args []string, getenv func(string) string, in io.Reader, out io.Writer) error {
	return runSetupWith(ctx, args, defaultSetupDeps(in, getenv, out))
}

// runHostCommand runs a host-local command with a bounded timeout and returns
// combined output. It is only used for diagnostics/wizard guidance; no user
// secret is ever passed on a command line.
func runHostCommand(ctx context.Context, name string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), err
	}
	return string(out), nil
}

func parseSetupOptions(args []string) (setupOptions, error) {
	var opts setupOptions
	fs := flag.NewFlagSet("platform setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.configPath, "config", "", "config file")
	fs.StringVar(&opts.workspace, "workspace", "", "workspace path")
	fs.StringVar(&opts.origin, "origin", "", "PWA HTTPS origin")
	fs.IntVar(&opts.port, "port", 0, "listen port")
	fs.BoolVar(&opts.hostterm, "hostterm", false, "enable host mux session discovery")
	fs.StringVar(&opts.hosttermSources, "hostterm-sources", "", "comma-separated tmux,screen sources")
	fs.BoolVar(&opts.force, "force", false, "overwrite existing config")
	fs.BoolVar(&opts.nonInteractive, "non-interactive", false, "do not prompt")
	fs.BoolVar(&opts.startService, "start-service", false, "enable/start the user service")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, errSetupHelp
		}
		return opts, fmt.Errorf("setup: %w", err)
	}
	if fs.NArg() != 0 {
		return opts, fmt.Errorf("setup: unexpected argument %q", fs.Arg(0))
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "port":
			opts.portSet = true
		case "hostterm":
			opts.hosttermSet = true
		case "hostterm-sources":
			opts.hosttermSourcesSet = true
		}
	})
	if opts.portSet && (opts.port < 1 || opts.port > 65535) {
		return opts, errors.New("setup: --port must be between 1 and 65535")
	}
	if opts.hosttermSourcesSet && len(parseHosttermSources(opts.hosttermSources)) == 0 {
		return opts, errors.New("setup: --hostterm-sources must name at least one of tmux, screen")
	}
	for _, source := range parseHosttermSources(opts.hosttermSources) {
		if source != "tmux" && source != "screen" {
			return opts, fmt.Errorf("setup: unsupported hostterm source %q (allowed: tmux, screen)", source)
		}
	}
	if opts.hosttermSourcesSet && !opts.hosttermSet {
		opts.hostterm = true
		opts.hosttermSet = true
	}
	return opts, nil
}

func parseHosttermSources(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	out := make([]string, 0, 2)
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

var errSetupHelp = errors.New("setup help")

// defaultConfigFilePath matches the unit/install layout:
//
//	--config > PLATFORM_CONFIG > $HOME/.config/platform/config.toml
//
// The install script and platform.service use ~/.config/platform/config.toml,
// deliberately not XDG_CONFIG_HOME, so setup/doctor point at the same file.
func defaultConfigFilePath(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if p := strings.TrimSpace(getenv("PLATFORM_CONFIG")); p != "" {
		return p
	}
	home := getenv("HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "platform", "config.toml")
}

func resolveSetupConfigPath(flagValue string, getenv func(string) string) (string, error) {
	path := strings.TrimSpace(flagValue)
	if path == "" {
		path = defaultConfigFilePath(getenv)
	} else {
		path = expandHomePath(path, getenv)
	}
	if path == "" {
		return "", errors.New("cannot determine config path (set --config, PLATFORM_CONFIG, or HOME)")
	}
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("resolve config path: %w", err)
		}
		path = abs
	}
	return filepath.Clean(path), nil
}

func expandHomePath(path string, getenv func(string) string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home := getenv("HOME")
		if home == "" {
			if h, err := os.UserHomeDir(); err == nil {
				home = h
			}
		}
		if home != "" {
			if path == "~" {
				return home
			}
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func expandWorkspacePath(path string, getenv func(string) string) (string, error) {
	path = expandHomePath(strings.TrimSpace(path), getenv)
	if path == "" {
		return "", errors.New("workspace path is required")
	}
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("resolve workspace path: %w", err)
		}
		path = abs
	}
	return filepath.Clean(path), nil
}

// setupTOMLFile is the only TOML shape setup writes. Keys are restricted to
// those accepted by config.Load; unknown plugin/limits/timeouts keys are never
// emitted.
type setupTOMLFile struct {
	WorkspaceRoot string                 `toml:"workspaceRoot"`
	Workspaces    []config.WorkspaceSeed `toml:"workspaces,omitempty"`
	PluginRepos   []config.PluginRepo    `toml:"pluginRepos,omitempty"`
	Listen        struct {
		Addr string `toml:"addr"`
		Port int    `toml:"port"`
	} `toml:"listen"`
	PWA struct {
		Origin string `toml:"origin"`
	} `toml:"pwa"`
	Web *struct {
		Dir string `toml:"dir"`
	} `toml:"web,omitempty"`
	Hostterm *struct {
		Enabled bool     `toml:"enabled"`
		Sources []string `toml:"sources"`
	} `toml:"hostterm,omitempty"`
	Admin *struct {
		Mode   string `toml:"mode,omitempty"`
		Remote bool   `toml:"remote,omitempty"`
	} `toml:"admin,omitempty"`
	WebApps *struct {
		Enabled bool   `toml:"enabled"`
		Origin  string `toml:"origin,omitempty"`
		Listen  string `toml:"listen,omitempty"`
	} `toml:"webapps,omitempty"`
	DSH *struct {
		Enabled    bool   `toml:"enabled"`
		Command    string `toml:"command,omitempty"`
		Home       string `toml:"home,omitempty"`
		Attach     string `toml:"attach,omitempty"`
		SecretFile string `toml:"secret_file,omitempty"`
	} `toml:"dsh,omitempty"`
	CodeServer *struct {
		Enabled          bool   `toml:"enabled"`
		Origin           string `toml:"origin,omitempty"`
		Listen           string `toml:"listen,omitempty"`
		Command          string `toml:"command,omitempty"`
		Workspace        string `toml:"workspace,omitempty"`
		UserDataDir      string `toml:"user_data_dir,omitempty"`
		ExtensionsDir    string `toml:"extensions_dir,omitempty"`
		Auth             string `toml:"auth,omitempty"`
		SyncProfile      bool   `toml:"sync_profile,omitempty"`
		ProfileSource    string `toml:"profile_source,omitempty"`
		SyncExtensions   bool   `toml:"sync_extensions,omitempty"`
		ExtensionsSource string `toml:"extensions_source,omitempty"`
	} `toml:"code-server,omitempty"`
	Browser *struct {
		Enabled bool   `toml:"enabled"`
		Command string `toml:"command,omitempty"`
	} `toml:"browser,omitempty"`
	State struct {
		Dir string `toml:"dir"`
	} `toml:"state"`
	Runtime struct {
		Dir string `toml:"dir"`
	} `toml:"runtime"`
	Log struct {
		Level string `toml:"level"`
	} `toml:"log"`
}

func encodeSetupConfig(cfg *config.Config) ([]byte, error) {
	var file setupTOMLFile
	file.WorkspaceRoot = cfg.WorkspaceRoot
	if len(cfg.Workspaces) > 0 {
		file.Workspaces = append([]config.WorkspaceSeed(nil), cfg.Workspaces...)
	}
	if len(cfg.PluginRepos) > 0 {
		file.PluginRepos = append([]config.PluginRepo(nil), cfg.PluginRepos...)
	}
	file.Listen.Addr = "127.0.0.1"
	file.Listen.Port = cfg.ListenPort
	file.PWA.Origin = cfg.PWAOrigin
	if cfg.WebDir != "" {
		file.Web = &struct {
			Dir string `toml:"dir"`
		}{Dir: cfg.WebDir}
	}
	if cfg.HosttermEnabled {
		file.Hostterm = &struct {
			Enabled bool     `toml:"enabled"`
			Sources []string `toml:"sources"`
		}{Enabled: true, Sources: append([]string(nil), cfg.HosttermSources...)}
	}
	if cfg.AdminMode != "" || cfg.AdminRemote {
		file.Admin = &struct {
			Mode   string `toml:"mode,omitempty"`
			Remote bool   `toml:"remote,omitempty"`
		}{Mode: cfg.AdminMode, Remote: cfg.AdminRemote}
	}
	if cfg.WebAppsEnabled || cfg.WebAppsOrigin != "" || (cfg.WebAppsListen != "" && cfg.WebAppsListen != "127.0.0.1:8790") {
		file.WebApps = &struct {
			Enabled bool   `toml:"enabled"`
			Origin  string `toml:"origin,omitempty"`
			Listen  string `toml:"listen,omitempty"`
		}{Enabled: cfg.WebAppsEnabled, Origin: cfg.WebAppsOrigin, Listen: cfg.WebAppsListen}
	}
	if cfg.DSHEnabled || (cfg.DSHCommand != "" && cfg.DSHCommand != "dsh") || cfg.DSHHome != "" || cfg.DSHAttach != "" || cfg.DSHSecretFile != "" {
		file.DSH = &struct {
			Enabled    bool   `toml:"enabled"`
			Command    string `toml:"command,omitempty"`
			Home       string `toml:"home,omitempty"`
			Attach     string `toml:"attach,omitempty"`
			SecretFile string `toml:"secret_file,omitempty"`
		}{Enabled: cfg.DSHEnabled, Command: cfg.DSHCommand, Home: cfg.DSHHome, Attach: cfg.DSHAttach, SecretFile: cfg.DSHSecretFile}
	}
	if cfg.CodeServerEnabled || cfg.CodeServerOrigin != "" || (cfg.CodeServerListen != "" && cfg.CodeServerListen != "127.0.0.1:8791") ||
		(cfg.CodeServerCommand != "" && cfg.CodeServerCommand != "code-server") || cfg.CodeServerWorkspace != "" ||
		cfg.CodeServerUserDataDir != "" || cfg.CodeServerExtensionsDir != "" || (cfg.CodeServerAuth != "" && cfg.CodeServerAuth != "none") ||
		cfg.CodeServerSyncProfile || cfg.CodeServerProfileSource != "" || cfg.CodeServerSyncExtensions || cfg.CodeServerExtensionsSource != "" {
		file.CodeServer = &struct {
			Enabled          bool   `toml:"enabled"`
			Origin           string `toml:"origin,omitempty"`
			Listen           string `toml:"listen,omitempty"`
			Command          string `toml:"command,omitempty"`
			Workspace        string `toml:"workspace,omitempty"`
			UserDataDir      string `toml:"user_data_dir,omitempty"`
			ExtensionsDir    string `toml:"extensions_dir,omitempty"`
			Auth             string `toml:"auth,omitempty"`
			SyncProfile      bool   `toml:"sync_profile,omitempty"`
			ProfileSource    string `toml:"profile_source,omitempty"`
			SyncExtensions   bool   `toml:"sync_extensions,omitempty"`
			ExtensionsSource string `toml:"extensions_source,omitempty"`
		}{Enabled: cfg.CodeServerEnabled, Origin: cfg.CodeServerOrigin, Listen: cfg.CodeServerListen, Command: cfg.CodeServerCommand,
			Workspace: cfg.CodeServerWorkspace, UserDataDir: cfg.CodeServerUserDataDir, ExtensionsDir: cfg.CodeServerExtensionsDir, Auth: cfg.CodeServerAuth,
			SyncProfile: cfg.CodeServerSyncProfile, ProfileSource: cfg.CodeServerProfileSource,
			SyncExtensions: cfg.CodeServerSyncExtensions, ExtensionsSource: cfg.CodeServerExtensionsSource}
	}
	if cfg.BrowserEnabled || (cfg.BrowserCommand != "" && cfg.BrowserCommand != "chromium") {
		file.Browser = &struct {
			Enabled bool   `toml:"enabled"`
			Command string `toml:"command,omitempty"`
		}{Enabled: cfg.BrowserEnabled, Command: cfg.BrowserCommand}
	}
	file.State.Dir = cfg.StateDir
	file.Runtime.Dir = cfg.RuntimeDir
	file.Log.Level = cfg.LogLevel
	data, err := toml.Marshal(&file)
	if err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return data, nil
}

func validateSetupConfigFile(path string) (*config.Config, error) {
	// Validate the file exactly as written, without environment overrides; the
	// generated file is self-contained for state/runtime/workspace.
	cfg, err := config.Load(path, func(string) string { return "" })
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

type setupPrompter struct {
	scanner *bufio.Scanner
	out     io.Writer
}

func newSetupPrompter(in io.Reader, out io.Writer) *setupPrompter {
	return &setupPrompter{scanner: bufio.NewScanner(in), out: out}
}

func (p *setupPrompter) ask(label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(p.out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(p.out, "%s: ", label)
	}
	if !p.scanner.Scan() {
		if def != "" {
			fmt.Fprintln(p.out)
			return def, nil
		}
		return "", fmt.Errorf("input ended while reading %s", label)
	}
	value := strings.TrimSpace(p.scanner.Text())
	if value == "" {
		return def, nil
	}
	return value, nil
}

func (p *setupPrompter) confirm(label string, def bool) (bool, error) {
	suffix := "[y/N]"
	if def {
		suffix = "[Y/n]"
	}
	fmt.Fprintf(p.out, "%s %s: ", label, suffix)
	if !p.scanner.Scan() {
		fmt.Fprintln(p.out)
		return def, nil
	}
	value := strings.ToLower(strings.TrimSpace(p.scanner.Text()))
	switch value {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	default:
		return false, fmt.Errorf("please answer y or n for %s", label)
	}
}

func tailscaleDNSName(ctx context.Context, deps setupDeps) (string, error) {
	return tailscaleDNSWithRunner(ctx, deps.runCommand)
}

func tailscaleDNSWithRunner(ctx context.Context, run func(context.Context, string, ...string) (string, error)) (string, error) {
	out, err := run(ctx, "tailscale", "status", "--json")
	if err != nil {
		return "", err
	}
	return parseTailscaleDNSName(out)
}

func parseTailscaleDNSName(raw string) (string, error) {
	// Parse only the self DNS name. Keep this decoder small and tolerant of
	// extra fields produced by different Tailscale versions.
	var status struct {
		Self struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
	}
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		return "", fmt.Errorf("decode tailscale status: %w", err)
	}
	dns := strings.TrimSpace(status.Self.DNSName)
	dns = strings.TrimSuffix(dns, ".")
	if dns == "" || !strings.Contains(dns, ".") {
		return "", errors.New("tailscale status has no Self.DNSName")
	}
	return dns, nil
}

func validSetupOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if !strings.HasPrefix(origin, "https://") || strings.ContainsAny(origin, " \t\r\n<>") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return true
}

func safeExistingWorkspace(s string) bool {
	return strings.HasPrefix(s, "/") && !strings.ContainsAny(s, "<>\x00")
}

func safeExistingAbsPath(s string) bool {
	return filepath.IsAbs(s) && !strings.ContainsAny(s, "<>\x00")
}

func loadExistingSetupConfig(path string, getenv func(string) string) (*config.Config, bool) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		return nil, true
	}
	if !info.Mode().IsRegular() {
		return nil, true
	}
	cfg, err := config.Load(path, getenv)
	if err != nil {
		return nil, true
	}
	return cfg, true
}

func describeSetupConfig(cfg *config.Config) string {
	return fmt.Sprintf("workspace=%s\n  listen=127.0.0.1:%d\n  pwa.origin=%s\n  state.dir=%s\n  runtime.dir=%s\n  hostterm=%t %v",
		cfg.WorkspaceRoot, cfg.ListenPort, cfg.PWAOrigin, cfg.StateDir, cfg.RuntimeDir, cfg.HosttermEnabled, cfg.HosttermSources)
}

func runSetupWith(ctx context.Context, args []string, deps setupDeps) error {
	if deps.in == nil {
		deps.in = strings.NewReader("")
	}
	if deps.out == nil {
		deps.out = io.Discard
	}
	if deps.getenv == nil {
		deps.getenv = os.Getenv
	}
	if deps.runCommand == nil {
		deps.runCommand = runHostCommand
	}
	if deps.lookPath == nil {
		deps.lookPath = exec.LookPath
	}
	if deps.now == nil {
		deps.now = time.Now
	}
	if deps.adminStatus == nil {
		deps.adminStatus = func(ctx context.Context, runtimeDir string) (adminrpc.Status, error) {
			client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
			defer func() { _ = client.Close() }()
			return client.Status(ctx)
		}
	}
	if deps.adminPair == nil {
		deps.adminPair = func(ctx context.Context, runtimeDir string) (adminrpc.PairResult, error) {
			client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
			defer func() { _ = client.Close() }()
			return client.Pair(ctx)
		}
	}

	opts, err := parseSetupOptions(args)
	if err != nil {
		if errors.Is(err, errSetupHelp) {
			fmt.Fprint(deps.out, setupUsageText)
			return nil
		}
		return err
	}
	configPath, err := resolveSetupConfigPath(opts.configPath, deps.getenv)
	if err != nil {
		return err
	}
	existing, exists := loadExistingSetupConfig(configPath, deps.getenv)
	if exists {
		info, statErr := os.Stat(configPath)
		if statErr == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("config path exists but is not a regular file: %s", configPath)
		}
	}

	prompter := newSetupPrompter(deps.in, deps.out)
	fmt.Fprintf(deps.out, "Platform setup\nconfig: %s\n", configPath)

	keepExisting := false
	reconfigure := !exists
	if exists && !opts.force {
		if opts.nonInteractive {
			if opts.workspace != "" || opts.origin != "" || opts.portSet {
				return errors.New("setup: existing config present; pass --force to overwrite it (non-interactive)")
			}
			keepExisting = true
		} else {
			fmt.Fprintf(deps.out, "An existing config exists: %s\n", configPath)
			overwrite, cerr := prompter.confirm("Reconfigure and overwrite it (a backup will be made)?", false)
			if cerr != nil {
				return cerr
			}
			if overwrite {
				reconfigure = true
			} else {
				keepExisting = true
			}
		}
	}

	var cfg *config.Config
	if keepExisting {
		if existing == nil {
			return fmt.Errorf("existing config is not valid TOML; fix it or re-run with --force: %s", configPath)
		}
		if err := existing.Validate(); err != nil {
			return fmt.Errorf("existing config is invalid; fix it or re-run with --force: %w", err)
		}
		cfg = existing
		fmt.Fprintf(deps.out, "Keeping existing config.\n")
	} else if !reconfigure && exists {
		// unreachable in normal flow; kept for clarity
		reconfigure = false
	}

	if !keepExisting {
		base, baseErr := config.Load("", deps.getenv)
		if baseErr != nil {
			return fmt.Errorf("derive defaults: %w", baseErr)
		}
		defaults := *base
		if existing == nil {
			// New single-user configuration: recommend owner mode explicitly.
			defaults.AdminMode = "owner"
		}
		if existing != nil {
			if safeExistingWorkspace(existing.WorkspaceRoot) {
				defaults.WorkspaceRoot = existing.WorkspaceRoot
			}
			if existing.ListenPort >= 1 && existing.ListenPort <= 65535 {
				defaults.ListenPort = existing.ListenPort
			}
			if validSetupOrigin(existing.PWAOrigin) {
				defaults.PWAOrigin = existing.PWAOrigin
			}
			if safeExistingAbsPath(existing.StateDir) {
				defaults.StateDir = existing.StateDir
			}
			if safeExistingAbsPath(existing.RuntimeDir) {
				defaults.RuntimeDir = existing.RuntimeDir
			}
			if existing.WebDir != "" {
				if info, statErr := os.Stat(existing.WebDir); statErr == nil && info.IsDir() {
					defaults.WebDir = existing.WebDir
				}
			}
			if strings.TrimSpace(existing.LogLevel) != "" {
				defaults.LogLevel = existing.LogLevel
			}
			if existing.HosttermEnabled {
				defaults.HosttermEnabled = true
				defaults.HosttermSources = append([]string(nil), existing.HosttermSources...)
			}
			if existing.AdminMode != "" {
				defaults.AdminMode = existing.AdminMode
			}
			if existing.AdminRemote {
				defaults.AdminRemote = true
			}
			if existing.WebAppsEnabled || existing.WebAppsOrigin != "" || (existing.WebAppsListen != "" && existing.WebAppsListen != "127.0.0.1:8790") {
				defaults.WebAppsEnabled = existing.WebAppsEnabled
				if existing.WebAppsOrigin != "" {
					defaults.WebAppsOrigin = existing.WebAppsOrigin
				}
				if existing.WebAppsListen != "" {
					defaults.WebAppsListen = existing.WebAppsListen
				}
			}
			if existing.DSHEnabled || (existing.DSHCommand != "" && existing.DSHCommand != "dsh") || existing.DSHHome != "" || existing.DSHAttach != "" || existing.DSHSecretFile != "" {
				defaults.DSHEnabled = existing.DSHEnabled
				if existing.DSHCommand != "" {
					defaults.DSHCommand = existing.DSHCommand
				}
				if existing.DSHHome != "" {
					defaults.DSHHome = existing.DSHHome
				}
				if existing.DSHAttach != "" {
					defaults.DSHAttach = existing.DSHAttach
				}
				if existing.DSHSecretFile != "" {
					defaults.DSHSecretFile = existing.DSHSecretFile
				}
			}
			if existing.CodeServerEnabled || existing.CodeServerOrigin != "" || (existing.CodeServerListen != "" && existing.CodeServerListen != "127.0.0.1:8791") ||
				(existing.CodeServerCommand != "" && existing.CodeServerCommand != "code-server") || existing.CodeServerWorkspace != "" ||
				existing.CodeServerUserDataDir != "" || existing.CodeServerExtensionsDir != "" || (existing.CodeServerAuth != "" && existing.CodeServerAuth != "none") ||
				existing.CodeServerSyncProfile || existing.CodeServerProfileSource != "" || existing.CodeServerSyncExtensions || existing.CodeServerExtensionsSource != "" {
				defaults.CodeServerEnabled = existing.CodeServerEnabled
				if existing.CodeServerOrigin != "" {
					defaults.CodeServerOrigin = existing.CodeServerOrigin
				}
				if existing.CodeServerListen != "" {
					defaults.CodeServerListen = existing.CodeServerListen
				}
				if existing.CodeServerCommand != "" {
					defaults.CodeServerCommand = existing.CodeServerCommand
				}
				if existing.CodeServerWorkspace != "" {
					defaults.CodeServerWorkspace = existing.CodeServerWorkspace
				}
				if existing.CodeServerUserDataDir != "" {
					defaults.CodeServerUserDataDir = existing.CodeServerUserDataDir
				}
				if existing.CodeServerExtensionsDir != "" {
					defaults.CodeServerExtensionsDir = existing.CodeServerExtensionsDir
				}
				if existing.CodeServerAuth != "" {
					defaults.CodeServerAuth = existing.CodeServerAuth
				}
				if existing.CodeServerSyncProfile {
					defaults.CodeServerSyncProfile = true
				}
				if existing.CodeServerProfileSource != "" {
					defaults.CodeServerProfileSource = existing.CodeServerProfileSource
				}
				if existing.CodeServerSyncExtensions {
					defaults.CodeServerSyncExtensions = true
				}
				if existing.CodeServerExtensionsSource != "" {
					defaults.CodeServerExtensionsSource = existing.CodeServerExtensionsSource
				}
			}
			if existing.BrowserEnabled || (existing.BrowserCommand != "" && existing.BrowserCommand != "chromium") {
				defaults.BrowserEnabled = existing.BrowserEnabled
				if existing.BrowserCommand != "" {
					defaults.BrowserCommand = existing.BrowserCommand
				}
			}
			if len(existing.Workspaces) > 0 {
				defaults.Workspaces = append([]config.WorkspaceSeed(nil), existing.Workspaces...)
			}
			if len(existing.PluginRepos) > 0 {
				defaults.PluginRepos = append([]config.PluginRepo(nil), existing.PluginRepos...)
			}
		}
		cfg = &defaults
		cfg.ListenAddr = "127.0.0.1"

		// Workspace.
		wsDefault := cfg.WorkspaceRoot
		if wsDefault == "" {
			home := deps.getenv("HOME")
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			wsDefault = filepath.Join(home, "workspace")
		}
		if opts.workspace != "" {
			wsDefault = opts.workspace
		}
		wsInput := wsDefault
		if !opts.nonInteractive {
			var perr error
			wsInput, perr = prompter.ask("Workspace directory (absolute; created only with your confirmation)", wsDefault)
			if perr != nil {
				return perr
			}
		} else if opts.workspace == "" && cfg.WorkspaceRoot == "" {
			return errors.New("setup: --workspace is required in non-interactive mode when no workspace is configured")
		}
		ws, werr := expandWorkspacePath(wsInput, deps.getenv)
		if werr != nil {
			return fmt.Errorf("setup: %w", werr)
		}
		if info, statErr := os.Stat(ws); statErr != nil {
			if !os.IsNotExist(statErr) {
				return fmt.Errorf("inspect workspace %s: %w", ws, statErr)
			}
			if opts.nonInteractive {
				return fmt.Errorf("workspace does not exist: %s (create it first or run interactively)", ws)
			}
			create, cerr := prompter.confirm(fmt.Sprintf("Workspace %s does not exist. Create it?", ws), false)
			if cerr != nil {
				return cerr
			}
			if !create {
				return errors.New("workspace directory is required; setup did not change anything")
			}
			if mkErr := os.MkdirAll(ws, 0o755); mkErr != nil {
				return fmt.Errorf("create workspace %s: %w", ws, mkErr)
			}
		} else if !info.IsDir() {
			return fmt.Errorf("workspace path is not a directory: %s", ws)
		}
		cfg.WorkspaceRoot = ws

		// Listen port (address is always loopback).
		port := cfg.ListenPort
		if opts.portSet {
			port = opts.port
		}
		if !opts.nonInteractive {
			for {
				input, aerr := prompter.ask("PWA listen port (127.0.0.1 only)", strconv.Itoa(port))
				if aerr != nil {
					return aerr
				}
				n, perr := strconv.Atoi(strings.TrimSpace(input))
				if perr == nil && n >= 1 && n <= 65535 {
					port = n
					break
				}
				fmt.Fprintln(deps.out, "Port must be an integer between 1 and 65535.")
			}
		}
		if port < 1 || port > 65535 {
			return errors.New("port must be between 1 and 65535")
		}
		cfg.ListenPort = port

		// PWA origin: prefer existing valid value, otherwise current Tailscale DNS.
		origin := cfg.PWAOrigin
		detectedDNS, dnsErr := tailscaleDNSName(ctx, deps)
		if dnsErr == nil {
			detectedOrigin := "https://" + detectedDNS
			fmt.Fprintf(deps.out, "Tailscale DNS: %s\n", detectedDNS)
			if !validSetupOrigin(origin) {
				origin = detectedOrigin
			}
		} else {
			fmt.Fprintf(deps.out, "Tailscale DNS unavailable: %v\n", dnsErr)
		}
		if opts.origin != "" {
			origin = strings.TrimSpace(opts.origin)
		}
		if !opts.nonInteractive {
			input, oerr := prompter.ask("PWA HTTPS origin (must match the Tailscale HTTPS URL exactly)", origin)
			if oerr != nil {
				return oerr
			}
			origin = strings.TrimSpace(input)
		}
		if origin == "" {
			return errors.New("setup: --origin (or an existing valid pwa.origin) is required")
		}
		cfg.PWAOrigin = origin

		// Optional host mux discovery. Default-off; interactive setup asks, while
		// non-interactive setup preserves the existing value unless flags were given.
		if opts.hosttermSet {
			cfg.HosttermEnabled = opts.hostterm
		} else if !opts.nonInteractive {
			enabled, herr := prompter.confirm(
				"Enable host mux discovery for existing tmux/screen sessions?", cfg.HosttermEnabled)
			if herr != nil {
				return herr
			}
			cfg.HosttermEnabled = enabled
		}
		if opts.hosttermSourcesSet {
			cfg.HosttermSources = parseHosttermSources(opts.hosttermSources)
		}
		if cfg.HosttermEnabled && len(cfg.HosttermSources) == 0 {
			cfg.HosttermSources = []string{"tmux", "screen"}
		}

		// Required directory defaults: derive only from the documented user-level
		// defaults; never silently reuse a placeholder containing '<...>'.
		if cfg.StateDir == "" || strings.ContainsAny(cfg.StateDir, "<>\x00") || !filepath.IsAbs(cfg.StateDir) {
			if home := deps.getenv("HOME"); home != "" && filepath.IsAbs(home) {
				cfg.StateDir = filepath.Join(home, ".local", "state", "platform")
			}
		}
		if cfg.RuntimeDir == "" || strings.ContainsAny(cfg.RuntimeDir, "<>\x00") || !filepath.IsAbs(cfg.RuntimeDir) {
			if xdg := deps.getenv("XDG_RUNTIME_DIR"); xdg != "" && filepath.IsAbs(xdg) {
				cfg.RuntimeDir = filepath.Join(xdg, "platform")
			} else if uid := os.Getuid(); uid >= 0 {
				candidate := filepath.Join("/run/user", strconv.Itoa(uid), "platform")
				if info, statErr := os.Stat(filepath.Dir(candidate)); statErr == nil && info.IsDir() {
					cfg.RuntimeDir = candidate
				}
			}
		}
		if cfg.StateDir == "" || cfg.RuntimeDir == "" {
			if opts.nonInteractive {
				return errors.New("setup: state.dir and runtime.dir must resolve; set HOME/XDG_RUNTIME_DIR or run interactively")
			}
			if cfg.StateDir == "" {
				input, derr := prompter.ask("state directory (absolute)", "")
				if derr != nil || input == "" {
					return errors.New("state directory is required")
				}
				cfg.StateDir = input
			}
			if cfg.RuntimeDir == "" {
				input, derr := prompter.ask("runtime directory (absolute, non-persistent)", "")
				if derr != nil || input == "" {
					return errors.New("runtime directory is required")
				}
				cfg.RuntimeDir = input
			}
		}
		if !filepath.IsAbs(cfg.StateDir) || !filepath.IsAbs(cfg.RuntimeDir) {
			return errors.New("state.dir and runtime.dir must be absolute paths")
		}
		if cfg.LogLevel == "" {
			cfg.LogLevel = "info"
		}

		data, encErr := encodeSetupConfig(cfg)
		if encErr != nil {
			return encErr
		}
		if err := writeSetupConfig(configPath, data, cfg, deps); err != nil {
			return err
		}
		fmt.Fprintf(deps.out, "Config written: %s\n  %s\n", configPath, describeSetupConfig(cfg))
	}

	if cfg == nil {
		return errors.New("setup: no configuration was produced")
	}

	// Post-config guidance and optional service start/pairing.
	if err := runSetupGuidance(ctx, cfg, opts, deps, prompter); err != nil {
		return err
	}
	return nil
}

func writeSetupConfig(configPath string, data []byte, cfg *config.Config, deps setupDeps) error {
	parent := filepath.Dir(configPath)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create config directory %s: %w", parent, err)
	}
	if info, err := os.Stat(parent); err == nil && info.Mode().IsRegular() {
		return fmt.Errorf("config parent is not a directory: %s", parent)
	}

	if existingInfo, err := os.Stat(configPath); err == nil {
		if !existingInfo.Mode().IsRegular() {
			return fmt.Errorf("config path is not a regular file: %s", configPath)
		}
		backupPath := fmt.Sprintf("%s.bak.%s", configPath, deps.now().UTC().Format("20060102T150405Z"))
		for i := 1; ; i++ {
			if _, statErr := os.Lstat(backupPath); os.IsNotExist(statErr) {
				break
			}
			backupPath = fmt.Sprintf("%s.bak.%s.%d", configPath, deps.now().UTC().Format("20060102T150405Z"), i)
		}
		old, readErr := os.ReadFile(configPath)
		if readErr != nil {
			return fmt.Errorf("backup existing config: %w", readErr)
		}
		if writeErr := os.WriteFile(backupPath, old, 0o600); writeErr != nil {
			return fmt.Errorf("write config backup %s: %w", backupPath, writeErr)
		}
		if chErr := os.Chmod(backupPath, 0o600); chErr != nil {
			return fmt.Errorf("chmod config backup: %w", chErr)
		}
		fmt.Fprintf(deps.out, "Previous config backed up: %s\n", backupPath)
	}

	staging, err := os.CreateTemp(parent, ".config.toml.tmp-*")
	if err != nil {
		return fmt.Errorf("create config staging file: %w", err)
	}
	stagingPath := staging.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(stagingPath)
		}
	}()
	if err := staging.Chmod(0o600); err != nil {
		_ = staging.Close()
		return fmt.Errorf("chmod config staging file: %w", err)
	}
	if _, err := staging.Write(data); err != nil {
		_ = staging.Close()
		return fmt.Errorf("write config staging file: %w", err)
	}
	if err := staging.Sync(); err != nil {
		_ = staging.Close()
		return fmt.Errorf("sync config staging file: %w", err)
	}
	if err := staging.Close(); err != nil {
		return fmt.Errorf("close config staging file: %w", err)
	}
	validated, err := validateSetupConfigFile(stagingPath)
	if err != nil {
		return fmt.Errorf("配置校验失败（未写入 %s）: %w", configPath, err)
	}
	_ = validated
	if err := os.Rename(stagingPath, configPath); err != nil {
		return fmt.Errorf("install config %s: %w", configPath, err)
	}
	cleanup = false
	if err := os.Chmod(configPath, 0o600); err != nil {
		return fmt.Errorf("chmod config %s: %w", configPath, err)
	}
	// Confirm the final file still loads/validates after chmod/rename.
	if _, err := validateSetupConfigFile(configPath); err != nil {
		return fmt.Errorf("written config failed validation: %w", err)
	}
	return nil
}

func runSetupGuidance(ctx context.Context, cfg *config.Config, opts setupOptions, deps setupDeps, prompter *setupPrompter) error {
	out := deps.out
	serveURL := "http://127.0.0.1:" + strconv.Itoa(cfg.ListenPort)
	originOK := true
	if dns, err := tailscaleDNSName(ctx, deps); err == nil {
		expected := "https://" + dns
		if cfg.PWAOrigin == expected {
			fmt.Fprintf(out, "Tailscale origin matches: %s\n", cfg.PWAOrigin)
		} else {
			originOK = false
			fmt.Fprintf(out, "WARN: pwa.origin (%s) does not match current Tailscale DNS (%s)\n", cfg.PWAOrigin, expected)
		}
	} else {
		fmt.Fprintf(out, "WARN: could not read Tailscale DNS name: %v\n", err)
	}
	if serveOut, err := deps.runCommand(ctx, "tailscale", "serve", "status"); err != nil {
		fmt.Fprintf(out, "Tailscale Serve status unavailable: %v\n", err)
	} else if strings.TrimSpace(serveOut) == "" || strings.Contains(strings.ToLower(serveOut), "no serve config") {
		fmt.Fprintln(out, "Tailscale Serve has no config yet.")
	} else if strings.Contains(serveOut, "127.0.0.1:"+strconv.Itoa(cfg.ListenPort)) {
		fmt.Fprintln(out, "Tailscale Serve target includes the configured loopback port.")
	} else {
		fmt.Fprintf(out, "WARN: Tailscale Serve does not appear to target 127.0.0.1:%d; check `tailscale serve status`.\n", cfg.ListenPort)
	}

	if !cfg.HosttermEnabled {
		fmt.Fprintln(out, "Host mux discovery (hostterm.v1) is disabled. To discover and reattach existing tmux/screen sessions on this host, enable [hostterm] and restart: platform setup --force --hostterm (or edit the config), then restart platformd.")
	} else {
		found := false
		for _, name := range cfg.HosttermSources {
			if _, err := deps.lookPath(name); err == nil {
				found = true
				break
			}
		}
		if !found {
			fmt.Fprintf(out, "WARN: [hostterm] is enabled but none of %v is on PATH; no host sessions will be advertised.\n", cfg.HosttermSources)
		} else {
			fmt.Fprintf(out, "Host mux discovery enabled: %v (existing tmux/screen sessions only; no kill).\n", cfg.HosttermSources)
		}
	}

	home := deps.getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	unitPath := filepath.Join(home, ".config", "systemd", "user", "platform.service")
	unitExists := false
	if info, err := os.Stat(unitPath); err == nil && info.Mode().IsRegular() {
		unitExists = true
	}
	serviceActive := false
	if !unitExists {
		fmt.Fprintf(out, "User systemd unit not found: %s\n", unitPath)
		fmt.Fprintln(out, "  Install it with: scripts/install-release.sh <release-dir> --install-service")
		if opts.startService && opts.nonInteractive {
			return fmt.Errorf("setup: --start-service requested but unit is missing: %s", unitPath)
		}
	} else {
		if _, err := deps.lookPath("systemctl"); err != nil {
			fmt.Fprintf(out, "systemctl not found; cannot start the user service automatically.\n")
		} else {
			startIt := opts.startService
			if !opts.nonInteractive && !opts.startService {
				var cerr error
				startIt, cerr = prompter.confirm("Enable and start platform.service now?", true)
				if cerr != nil {
					return cerr
				}
			}
			if startIt {
				fmt.Fprintln(out, "Running: systemctl --user daemon-reload")
				if _, err := deps.runCommand(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
					fmt.Fprintf(out, "WARN: systemctl --user daemon-reload failed: %v\n", err)
					fmt.Fprintln(out, "  Start it from a login/user session with: systemctl --user enable --now platform.service")
				} else {
					fmt.Fprintln(out, "Running: systemctl --user enable --now platform.service")
					if _, err := deps.runCommand(ctx, "systemctl", "--user", "enable", "--now", "platform.service"); err != nil {
						fmt.Fprintf(out, "WARN: systemctl --user enable --now failed: %v\n", err)
						fmt.Fprintln(out, "  Check `systemctl --user status platform.service` in a user session.")
					} else {
						serviceActive = true
					}
				}
			}
		}
	}

	var status *adminrpc.Status
	if serviceActive {
		deadline := time.Now().Add(12 * time.Second)
		for {
			st, err := deps.adminStatus(ctx, cfg.RuntimeDir)
			if err == nil {
				status = &st
				break
			}
			if time.Now().After(deadline) {
				fmt.Fprintf(out, "Service started but admin socket is not ready yet (%v).\n", err)
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	} else {
		// A manually-running service may already be reachable.
		if st, err := deps.adminStatus(ctx, cfg.RuntimeDir); err == nil {
			status = &st
		}
	}
	if status != nil {
		serviceActive = true
		fmt.Fprintf(out, "Service status: ready=%t session=%s\n", status.Ready, status.SessionID)
		writePluginSummary(out, status.Plugins)
	}

	if serviceActive && !opts.nonInteractive {
		gen, err := prompter.confirm("Generate a pairing code now?", true)
		if err != nil {
			return err
		}
		if gen {
			res, perr := deps.adminPair(ctx, cfg.RuntimeDir)
			if perr != nil {
				return fmt.Errorf("pair: %w", perr)
			}
			printPairingResult(out, res)
		}
	}

	fmt.Fprintln(out, "\nNext steps:")
	fmt.Fprintln(out, "  1. Ensure the tailnet has Serve/HTTPS enabled, then expose only the loopback port:")
	fmt.Fprintf(out, "       tailscale serve --bg %s\n", serveURL)
	fmt.Fprintln(out, "       tailscale serve status")
	fmt.Fprintln(out, "  2. Keep the user service running without login (if desired):")
	fmt.Fprintln(out, "       loginctl enable-linger \"$USER\"")
	fmt.Fprintln(out, "  3. Check status and pair a device:")
	fmt.Fprintln(out, "       platform status")
	fmt.Fprintln(out, "       platform pair")
	fmt.Fprintln(out, "  4. On Android Chrome open the https origin printed by `platform pair` (or enter the code on the pairing form).")
	if !originOK {
		fmt.Fprintln(out, "  Note: fix pwa.origin so it exactly matches the Tailscale HTTPS URL before pairing.")
	}
	return nil
}

func writePluginSummary(out io.Writer, plugins []adminrpc.PluginStatus) {
	if len(plugins) == 0 {
		fmt.Fprintln(out, "Plugins: (none)")
		return
	}
	for _, p := range plugins {
		state := "healthy"
		if !p.Healthy || p.Failed || p.Disabled {
			state = "unhealthy"
		}
		fmt.Fprintf(out, "Plugin %s: %s (capabilities=%s)\n", p.PluginID, state, strings.Join(p.Capabilities, ","))
	}
}
