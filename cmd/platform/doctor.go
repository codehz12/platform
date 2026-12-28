package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"platform/internal/adminrpc"
	"platform/internal/config"
)

const doctorUsageText = `usage: platform doctor [options]

Read-only, host-local doctor: checks config, release web assets, state/runtime
directories, hostterm/tmux-screen discovery, configured plugin repositories,
plugin-store/catalog integrity, the admin socket, the user systemd unit/service,
Tailscale DNS/Serve configuration, and (when reachable) platform status/plugin
health. It never writes config/state, starts/stops services, downloads plugin
indexes, or changes Tailscale.

options:
  --config PATH   config file (default: PLATFORM_CONFIG or ~/.config/platform/config.toml)
  --json          print structured JSON instead of text lines
  --strict        treat warnings as failures
  -h, --help      show this help
`

type doctorOptions struct {
	configPath string
	json       bool
	strict     bool
}

type doctorCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // ok | warn | fail
	Message string `json:"message"`
}

type doctorReport struct {
	OK     bool          `json:"ok"`
	Checks []doctorCheck `json:"checks"`
}

type doctorDeps struct {
	getenv       func(string) string
	runCommand   func(ctx context.Context, name string, args ...string) (string, error)
	lookPath     func(string) (string, error)
	executable   func() (string, error)
	adminStatus  func(ctx context.Context, runtimeDir string) (adminrpc.Status, error)
	adminDevices func(ctx context.Context, runtimeDir string) ([]adminrpc.DeviceInfo, error)
}

func defaultDoctorDeps(getenv func(string) string) doctorDeps {
	if getenv == nil {
		getenv = os.Getenv
	}
	return doctorDeps{
		getenv:     getenv,
		runCommand: runHostCommand,
		lookPath:   exec.LookPath,
		executable: os.Executable,
		adminStatus: func(ctx context.Context, runtimeDir string) (adminrpc.Status, error) {
			client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
			defer func() { _ = client.Close() }()
			return client.Status(ctx)
		},
		adminDevices: func(ctx context.Context, runtimeDir string) ([]adminrpc.DeviceInfo, error) {
			client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
			defer func() { _ = client.Close() }()
			return client.ListDevices(ctx, true)
		},
	}
}

func runDoctor(ctx context.Context, args []string, getenv func(string) string, runtimeDir string, out io.Writer) error {
	return runDoctorWith(ctx, args, defaultDoctorDeps(getenv), runtimeDir, out)
}

func parseDoctorOptions(args []string) (doctorOptions, error) {
	var opts doctorOptions
	fs := flag.NewFlagSet("platform doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.configPath, "config", "", "config file")
	fs.BoolVar(&opts.json, "json", false, "JSON output")
	fs.BoolVar(&opts.strict, "strict", false, "warnings are failures")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, errDoctorHelp
		}
		return opts, fmt.Errorf("doctor: %w", err)
	}
	if fs.NArg() != 0 {
		return opts, fmt.Errorf("doctor: unexpected argument %q", fs.Arg(0))
	}
	return opts, nil
}

var errDoctorHelp = errors.New("doctor help")

// releaseWebDirFromExecutable mirrors platformd's release layout derivation for
// the platform CLI: <release>/bin/platform -> <release>/web (and same-dir
// web/ fallback). It is read-only and used by doctor when web.dir is empty.
func releaseWebDirFromExecutable(executablePath string) (string, bool) {
	if strings.TrimSpace(executablePath) == "" {
		return "", false
	}
	exeAbs, err := filepath.Abs(executablePath)
	if err != nil {
		return "", false
	}
	dirs := make([]string, 0, 2)
	if resolved, rerr := filepath.EvalSymlinks(exeAbs); rerr == nil {
		if resolvedAbs, aerr := filepath.Abs(resolved); aerr == nil {
			dirs = append(dirs, filepath.Dir(resolvedAbs))
		}
	}
	if len(dirs) == 0 || dirs[0] != filepath.Dir(exeAbs) {
		dirs = append(dirs, filepath.Dir(exeAbs))
	}
	seen := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		for _, candidate := range []string{
			filepath.Join(dir, "..", "web"),
			filepath.Join(dir, "web"),
		} {
			candidate = filepath.Clean(candidate)
			if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
				if _, readErr := os.ReadDir(candidate); readErr == nil {
					return candidate, true
				}
			}
		}
	}
	return "", false
}

func ownerUID(info os.FileInfo) (uint32, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}

func checkDirPath(path string, requirePrivate bool) (string, string) {
	if strings.TrimSpace(path) == "" {
		return "fail", "path is empty"
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "warn", fmt.Sprintf("%s does not exist yet (will be created by platformd)", path)
		}
		return "fail", fmt.Sprintf("cannot inspect %s: %v", path, err)
	}
	if !info.IsDir() {
		return "fail", fmt.Sprintf("%s exists and is not a directory", path)
	}
	if uid, ok := ownerUID(info); ok && uid != uint32(os.Geteuid()) {
		return "fail", fmt.Sprintf("%s is owned by uid %d, expected current uid %d", path, uid, os.Geteuid())
	}
	if requirePrivate && info.Mode().Perm()&0o077 != 0 {
		return "warn", fmt.Sprintf("%s permissions are %04o; expected 0700 (group/other bits set)", path, info.Mode().Perm())
	}
	return "ok", fmt.Sprintf("%s exists (%04o)", path, info.Mode().Perm())
}

func trimCommandOutput(raw string, max int) string {
	s := strings.TrimSpace(raw)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

const doctorMaxCatalogBytes = 8 << 20

type doctorCatalogShape struct {
	SchemaVersion *int                       `json:"schemaVersion"`
	Plugins       map[string]json.RawMessage `json:"plugins"`
}

type doctorCatalogPluginShape struct {
	Enabled  *bool                      `json:"enabled"`
	Versions map[string]json.RawMessage `json:"versions"`
}

// checkDoctorPluginCatalog validates the basic catalog.json shape read-only. It
// never rewrites, repairs, or removes the store.
func checkDoctorPluginCatalog(path string, info os.FileInfo) (string, string) {
	if info.Size() > doctorMaxCatalogBytes {
		return "fail", fmt.Sprintf("%s is too large (%d bytes); platformd will fail closed (do not silently reset it)", path, info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "fail", fmt.Sprintf("cannot read %s: %v; platformd will fail closed", path, err)
	}
	if len(data) == 0 {
		return "fail", fmt.Sprintf("%s is empty; platformd will fail closed (do not silently reset it)", path)
	}
	var raw doctorCatalogShape
	if err := json.Unmarshal(data, &raw); err != nil {
		return "fail", fmt.Sprintf("%s is corrupt or not valid JSON: %v; platformd will fail closed. Do not delete/reset the store automatically; inspect or restore catalog.json/packages", path, err)
	}
	if raw.SchemaVersion == nil {
		return "fail", fmt.Sprintf("%s is missing schemaVersion; platformd will fail closed (do not silently reset it)", path)
	}
	if *raw.SchemaVersion != 1 {
		return "fail", fmt.Sprintf("%s has unsupported schemaVersion %d (expected 1); platformd will fail closed", path, *raw.SchemaVersion)
	}
	if raw.Plugins == nil {
		return "fail", fmt.Sprintf("%s is missing the plugins object; platformd will fail closed (do not silently reset it)", path)
	}
	for id, entry := range raw.Plugins {
		trimmed := strings.TrimSpace(string(entry))
		if !strings.HasPrefix(trimmed, "{") {
			return "fail", fmt.Sprintf("%s has an invalid plugin entry %q (expected a JSON object); platformd will fail closed", path, id)
		}
		var plugin doctorCatalogPluginShape
		if err := json.Unmarshal(entry, &plugin); err != nil {
			return "fail", fmt.Sprintf("%s has an invalid plugin entry %q: %v; platformd will fail closed", path, id, err)
		}
		if plugin.Enabled == nil || plugin.Versions == nil || len(plugin.Versions) == 0 {
			return "fail", fmt.Sprintf("%s has an incomplete plugin entry %q (need enabled and versions); platformd will fail closed", path, id)
		}
	}
	return "ok", fmt.Sprintf("%s is valid JSON (schemaVersion=1, %d plugin(s)); no repair or reset performed", path, len(raw.Plugins))
}

func runDoctorWith(ctx context.Context, args []string, deps doctorDeps, runtimeDir string, out io.Writer) error {
	if out == nil {
		out = io.Discard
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
	if deps.executable == nil {
		deps.executable = os.Executable
	}
	if deps.adminStatus == nil {
		deps.adminStatus = func(ctx context.Context, runtimeDir string) (adminrpc.Status, error) {
			client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
			defer func() { _ = client.Close() }()
			return client.Status(ctx)
		}
	}
	opts, err := parseDoctorOptions(args)
	if err != nil {
		if errors.Is(err, errDoctorHelp) {
			fmt.Fprint(out, doctorUsageText)
			return nil
		}
		return err
	}
	checks := make([]doctorCheck, 0, 16)
	add := func(name, status, message string) {
		checks = append(checks, doctorCheck{Name: name, Status: status, Message: message})
	}

	configPath, pathErr := resolveSetupConfigPath(opts.configPath, deps.getenv)
	var cfg *config.Config
	if pathErr != nil {
		add("config", "fail", pathErr.Error())
	} else {
		info, statErr := os.Stat(configPath)
		switch {
		case os.IsNotExist(statErr):
			add("config", "fail", fmt.Sprintf("%s does not exist (run `platform setup`)", configPath))
		case statErr != nil:
			add("config", "fail", fmt.Sprintf("cannot inspect %s: %v", configPath, statErr))
		case !info.Mode().IsRegular():
			add("config", "fail", fmt.Sprintf("%s is not a regular file", configPath))
		default:
			loaded, loadErr := config.Load(configPath, deps.getenv)
			if loadErr != nil {
				add("config", "fail", fmt.Sprintf("cannot load %s: %v", configPath, loadErr))
			} else {
				cfg = loaded
				add("config", "ok", fmt.Sprintf("%s loaded (%04o)", configPath, info.Mode().Perm()))
				if verr := loaded.Validate(); verr != nil {
					add("config validate", "fail", verr.Error())
				} else {
					add("config validate", "ok", "listen/pwa.origin/workspace/directories/plugins are valid")
				}
			}
		}
	}

	effRuntime := runtimeDir
	if cfg != nil && cfg.RuntimeDir != "" {
		effRuntime = cfg.RuntimeDir
	}

	addAdminModeCheck := func() {
		if cfg == nil {
			return
		}
		mode := cfg.AdminMode
		if mode == "" {
			mode = "managed"
		}
		if mode == "owner" {
			add("admin mode", "warn", "accessMode=owner: every paired device is an effective owner; use only for a trusted single-user deployment. Repository config and mode switching remain local-only")
			return
		}
		needHint := !cfg.AdminRemote
		if cfg.AdminRemote && deps.adminDevices != nil {
			if devices, derr := deps.adminDevices(ctx, effRuntime); derr == nil {
				hasAdmin := false
				for _, d := range devices {
					if d.RevokedAtMs == 0 && d.Role == "admin" {
						hasAdmin = true
						break
					}
				}
				needHint = !hasAdmin
			}
		}
		if needHint {
			add("admin mode", "warn", "accessMode=managed; remote admin needs an admin-role device and [admin] remote=true; single-user deployments may consider mode=\"owner\"")
		} else {
			add("admin mode", "ok", "accessMode=managed; remote admin enabled (admin-role device required)")
		}
	}
	addAdminModeCheck()

	// Release / PWA web directory.
	if cfg != nil {
		webDir := cfg.WebDir
		derived := false
		if webDir == "" {
			exe, exeErr := deps.executable()
			if exeErr != nil {
				add("web assets", "fail", fmt.Sprintf("web.dir is empty and the executable path is unavailable: %v", exeErr))
			} else if dir, ok := releaseWebDirFromExecutable(exe); ok {
				webDir = dir
				derived = true
			}
		}
		if webDir == "" {
			add("web assets", "fail", "no release web/ directory found (set web.dir or run from an installed release)")
		} else {
			index := filepath.Join(webDir, "index.html")
			info, statErr := os.Stat(index)
			switch {
			case statErr != nil:
				add("web assets", "fail", fmt.Sprintf("PWA web directory %s has no readable index.html: %v", webDir, statErr))
			case !info.Mode().IsRegular():
				add("web assets", "fail", fmt.Sprintf("PWA web index is not a regular file: %s", index))
			default:
				note := ""
				if derived {
					note = " (derived from executable)"
				}
				add("web assets", "ok", fmt.Sprintf("%s/index.html present%s", webDir, note))
			}
		}
	}

	// State/runtime directories (permissions and ownership only; no state file
	// contents are read here).
	if cfg != nil {
		status, msg := checkDirPath(cfg.StateDir, true)
		add("state.dir", status, msg)
		status, msg = checkDirPath(cfg.RuntimeDir, true)
		add("runtime.dir", status, msg)
	}

	// Host mux (hostterm.v1) discovery readiness. Read-only: only checks the
	// configured source executables; never starts/stops/kills a mux session.
	if cfg == nil {
		add("hostterm", "warn", "config unavailable; cannot determine host mux discovery (hostterm.v1) status")
	} else if !cfg.HosttermEnabled {
		add("hostterm", "warn", "disabled: host mux discovery (hostterm.v1) is off; only tmux/screen sessions on this same host and user can be discovered and reattached (no kill). Enable `[hostterm] enabled = true` or run `platform setup --force --hostterm`, then restart platformd")
	} else {
		sources := append([]string(nil), cfg.HosttermSources...)
		available := make([]string, 0, len(sources))
		missing := make([]string, 0, len(sources))
		for _, source := range sources {
			source = strings.TrimSpace(source)
			if source == "" {
				continue
			}
			if _, err := deps.lookPath(source); err == nil {
				available = append(available, source)
			} else {
				missing = append(missing, source)
			}
		}
		switch {
		case len(available)+len(missing) == 0:
			add("hostterm", "fail", "enabled but hostterm.sources is empty; hostterm.v1 will not be advertised. Set sources = [\"tmux\", \"screen\"] (only same-host/same-user mux sessions are discoverable; no kill) and restart platformd")
		case len(available) == 0:
			add("hostterm", "fail", fmt.Sprintf("enabled but none of the configured mux executables were found in PATH (sources: %s); hostterm.v1 will not be advertised. Install tmux and/or screen (only tmux/screen sessions on this same host and user; no kill), then restart platformd", strings.Join(missing, ", ")))
		default:
			message := fmt.Sprintf("enabled: available sources %s", strings.Join(available, ", "))
			if len(missing) > 0 {
				message += fmt.Sprintf("; unavailable sources %s", strings.Join(missing, ", "))
			}
			message += " (only tmux/screen sessions on this same host and user are discoverable; no kill)"
			add("hostterm", "ok", message)
		}
	}

	// Configured plugin repositories (counts + repoIds only; never print URLs,
	// public keys, or fetch the network).
	if cfg == nil {
		add("plugin repos", "warn", "config unavailable; cannot inspect [[pluginRepos]]")
	} else if len(cfg.PluginRepos) == 0 {
		add("plugin repos", "warn", "no [[pluginRepos]] configured; only built-in plugins are available and no plugin marketplace/third-party installs are possible. Add a trusted signed repository in local config to enable plugins")
	} else {
		ids := make([]string, 0, len(cfg.PluginRepos))
		for _, repo := range cfg.PluginRepos {
			ids = append(ids, repo.RepoID)
		}
		add("plugin repos", "ok", fmt.Sprintf("%d configured: %s (local-config only; doctor does not fetch repositories or display URLs/public keys)", len(ids), strings.Join(ids, ", ")))
	}

	// plugin-store/catalog integrity. This mirrors the manager's fail-closed
	// expectations without creating or repairing anything.
	if cfg == nil || strings.TrimSpace(cfg.StateDir) == "" {
		add("plugin store", "warn", "state.dir is unavailable; cannot inspect plugin-store")
	} else {
		storeRoot := filepath.Join(cfg.StateDir, "plugin-store")
		catalogPath := filepath.Join(storeRoot, "catalog.json")
		rootInfo, rootErr := os.Lstat(storeRoot)
		switch {
		case os.IsNotExist(rootErr):
			add("plugin store", "ok", fmt.Sprintf("%s not created yet (no external plugins installed; built-ins only)", storeRoot))
		case rootErr != nil:
			add("plugin store", "fail", fmt.Sprintf("cannot inspect plugin-store %s: %v", storeRoot, rootErr))
		case rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir():
			add("plugin store", "fail", fmt.Sprintf("%s is not a regular directory; platformd will fail closed (do not silently reset it)", storeRoot))
		default:
			catInfo, catErr := os.Lstat(catalogPath)
			switch {
			case os.IsNotExist(catErr):
				// packages/ without a catalog is an inconsistent fail-closed store.
				packagesDir := filepath.Join(storeRoot, "packages")
				if entries, rerr := os.ReadDir(packagesDir); rerr == nil && len(entries) > 0 {
					add("plugin store", "fail", fmt.Sprintf("%s is missing while %s contains installed packages; platformd will fail closed. Do not silently reset/delete packages; restore or repair the catalog", catalogPath, packagesDir))
				} else {
					add("plugin store", "ok", fmt.Sprintf("%s not created yet (no external plugins installed; built-ins only)", catalogPath))
				}
			case catErr != nil:
				add("plugin store", "fail", fmt.Sprintf("cannot inspect %s: %v", catalogPath, catErr))
			case catInfo.Mode()&os.ModeSymlink != 0 || !catInfo.Mode().IsRegular():
				add("plugin store", "fail", fmt.Sprintf("%s is not a regular file; platformd will fail closed (do not silently reset it)", catalogPath))
			default:
				status, message := checkDoctorPluginCatalog(catalogPath, catInfo)
				add("plugin store", status, message)
			}
		}
	}

	// User systemd unit + service state.
	home := deps.getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	unitPath := ""
	unitExists := false
	if home != "" {
		unitPath = filepath.Join(home, ".config", "systemd", "user", "platform.service")
		if info, statErr := os.Stat(unitPath); statErr == nil && info.Mode().IsRegular() {
			unitExists = true
			add("systemd unit", "ok", unitPath+" present")
		} else {
			add("systemd unit", "warn", unitPath+" not installed (scripts/install-release.sh --install-service)")
		}
	} else {
		add("systemd unit", "warn", "HOME is not set; cannot locate user systemd unit")
	}
	if unitExists {
		if _, lookErr := deps.lookPath("systemctl"); lookErr != nil {
			add("systemd service", "warn", "systemctl not found; cannot query the user service")
		} else {
			raw, runErr := deps.runCommand(ctx, "systemctl", "--user", "is-active", "platform.service")
			state := trimCommandOutput(raw, 120)
			switch {
			case runErr == nil && state == "active":
				add("systemd service", "ok", "platform.service is active")
			case strings.Contains(strings.ToLower(raw), "failed to connect") || strings.Contains(state, "bus"):
				add("systemd service", "warn", "cannot query the user systemd bus from this session; verify on a logged-in user session")
			case state != "":
				add("systemd service", "warn", fmt.Sprintf("platform.service state is %q (run `systemctl --user status platform.service`)", state))
			default:
				add("systemd service", "warn", "platform.service is not active (run `systemctl --user enable --now platform.service`)")
			}
		}
	}

	// Admin socket (permissions) and live status.
	socketOK := false
	if effRuntime == "" {
		add("admin socket", "warn", "runtime.dir is unknown; cannot locate admin.sock")
	} else {
		sock := filepath.Join(effRuntime, "admin.sock")
		info, statErr := os.Lstat(sock)
		if os.IsNotExist(statErr) {
			add("admin socket", "warn", fmt.Sprintf("%s not found (service not running?)", sock))
		} else if statErr != nil {
			add("admin socket", "fail", fmt.Sprintf("cannot inspect %s: %v", sock, statErr))
		} else if info.Mode()&os.ModeSocket == 0 {
			add("admin socket", "fail", fmt.Sprintf("%s is not a Unix socket", sock))
		} else if perm := info.Mode().Perm(); perm != 0o600 {
			add("admin socket", "fail", fmt.Sprintf("%s permissions are %04o, want 0600", sock, perm))
		} else if uid, ok := ownerUID(info); ok && uid != uint32(os.Geteuid()) {
			add("admin socket", "fail", fmt.Sprintf("%s is owned by uid %d, expected current uid %d", sock, uid, os.Geteuid()))
		} else {
			socketOK = true
			add("admin socket", "ok", fmt.Sprintf("%s is a 0600 socket owned by this user", sock))
		}
	}
	if socketOK {
		status, statusErr := deps.adminStatus(ctx, effRuntime)
		if statusErr != nil {
			add("admin status", "fail", fmt.Sprintf("admin status failed: %v", statusErr))
		} else {
			if status.Ready {
				add("admin status", "ok", fmt.Sprintf("ready=true session=%s capabilities=%s", status.SessionID, strings.Join(status.Capabilities, ",")))
			} else {
				add("admin status", "fail", fmt.Sprintf("ready=false session=%s capabilities=%s", status.SessionID, strings.Join(status.Capabilities, ",")))
			}
			if len(status.Plugins) == 0 {
				add("plugins", "warn", "no plugin status reported")
			} else {
				bad := make([]string, 0)
				healthy := make([]string, 0)
				for _, p := range status.Plugins {
					if p.Healthy && !p.Failed && !p.Disabled {
						healthy = append(healthy, p.PluginID)
					} else {
						bad = append(bad, fmt.Sprintf("%s(healthy=%t failed=%t disabled=%t code=%s)", p.PluginID, p.Healthy, p.Failed, p.Disabled, p.Code))
					}
				}
				if len(bad) > 0 {
					add("plugins", "fail", "unhealthy: "+strings.Join(bad, "; "))
				} else {
					add("plugins", "ok", "healthy: "+strings.Join(healthy, ","))
				}
			}
		}
	}

	// Tailscale DNS and Serve status (read-only; never invoke serve --bg).
	dnsName, dnsErr := tailscaleDNSWithRunner(ctx, deps.runCommand)
	if dnsErr != nil {
		add("tailscale dns", "warn", fmt.Sprintf("cannot read Tailscale DNS name: %v", dnsErr))
	} else {
		add("tailscale dns", "ok", dnsName)
		if cfg != nil && cfg.PWAOrigin != "" {
			expected := "https://" + dnsName
			if cfg.PWAOrigin == expected {
				add("pwa.origin", "ok", "matches current Tailscale HTTPS origin")
			} else {
				add("pwa.origin", "fail", fmt.Sprintf("does not match current Tailscale DNS name; expected %s", expected))
			}
		}
	}
	if serveOut, serveErr := deps.runCommand(ctx, "tailscale", "serve", "status"); serveErr != nil {
		add("tailscale serve", "warn", fmt.Sprintf("cannot read Tailscale Serve status: %v", serveErr))
	} else if strings.TrimSpace(serveOut) == "" || strings.Contains(strings.ToLower(serveOut), "no serve config") {
		add("tailscale serve", "warn", "Serve is not configured (enable Serve/HTTPS in the tailnet, then `tailscale serve --bg http://127.0.0.1:<port>`)")
	} else if cfg != nil && strings.Contains(serveOut, fmt.Sprintf("127.0.0.1:%d", cfg.ListenPort)) {
		add("tailscale serve", "ok", fmt.Sprintf("Serve configuration references 127.0.0.1:%d", cfg.ListenPort))
	} else {
		add("tailscale serve", "warn", "Serve configuration does not appear to target the configured loopback port")
	}

	failures, warnings := 0, 0
	for _, c := range checks {
		switch c.Status {
		case "fail":
			failures++
		case "warn":
			warnings++
		}
	}
	ok := failures == 0 && (!opts.strict || warnings == 0)
	report := doctorReport{OK: ok, Checks: checks}
	if opts.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		for _, c := range checks {
			label := "ok"
			switch c.Status {
			case "warn":
				label = "warn"
			case "fail":
				label = "FAIL"
			}
			fmt.Fprintf(out, "[%s] %s: %s\n", label, c.Name, c.Message)
		}
		fmt.Fprintf(out, "\ndoctor: %d check(s), %d warning(s), %d failure(s)\n", len(checks), warnings, failures)
	}
	if failures > 0 {
		return fmt.Errorf("doctor: %d check(s) failed", failures)
	}
	if opts.strict && warnings > 0 {
		return fmt.Errorf("doctor: %d warning(s) treated as failure (--strict)", warnings)
	}
	return nil
}
