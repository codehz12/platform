package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Validate 校验配置（回环监听、必填 pwa.origin、日志级别、目录可用性、
// workspaceRoot、内置插件声明等）。Validate 不创建任何目录，也不读写
// state.json；已有 Session 的 workspaceRoot 由 session.LoadOrCreate 校验。
//
// 多个问题会合并返回（errors.Join），每个错误都带字段名，便于启动日志定位。
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config: nil config")
	}
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}

	add(validateListenAddr(c.ListenAddr))
	if c.ListenPort < 1 || c.ListenPort > 65535 {
		add(fmt.Errorf("listen.port must be between 1 and 65535, got %d", c.ListenPort))
	}
	add(validatePWAOrigin(c.PWAOrigin))
	add(validateLogLevel(c.LogLevel))

	add(validateStateOrRuntimeDir("state.dir", c.StateDir))
	add(validateStateOrRuntimeDir("runtime.dir", c.RuntimeDir))
	if c.StateDir != "" && c.RuntimeDir != "" &&
		filepath.Clean(c.StateDir) == filepath.Clean(c.RuntimeDir) {
		add(errors.New("state.dir and runtime.dir must be different directories"))
	}

	if c.WebDir != "" {
		add(validateExistingDir("web.dir", c.WebDir))
	}
	// P1: workspaceRoot/[[workspaces]] are structural legacy/seed fields only.
	// Existence is checked by platformd migration when a registry is actually
	// seeded; once workspaces.json exists these config values are ignored.
	if c.WorkspaceRoot != "" {
		if strings.ContainsRune(c.WorkspaceRoot, '\x00') {
			add(errors.New("workspaceRoot must not contain a NUL byte"))
		}
		if !filepath.IsAbs(c.WorkspaceRoot) {
			add(fmt.Errorf("workspaceRoot must be an absolute path, got %q", c.WorkspaceRoot))
		}
	}
	add(validateWorkspaceSeeds(c.Workspaces))
	add(validatePluginRepos(c.PluginRepos))
	add(validateWebApps(c))
	add(validateAdminMode(c.AdminMode))
	add(validateBrowser(c))

	for _, id := range []string{ptyPluginID, fsPluginID} {
		if _, ok := c.Plugins[id]; !ok {
			add(fmt.Errorf("plugins: built-in plugin %q declaration is required", id))
		}
	}
	if err := validateHosttermSources(c.HosttermSources); err != nil {
		add(err)
	}
	if c.HosttermEnabled {
		spec, ok := c.Plugins[hosttermPluginID]
		if !ok || spec.Capability != "hostterm.v1" || spec.Command == "" {
			add(errors.New("plugins: enabled hostterm plugin declaration is missing or invalid"))
		}
	}

	return errors.Join(errs...)
}

// validateAdminMode accepts the empty legacy value as managed, plus the two
// explicit access policies. Unknown values fail closed.
func validateAdminMode(mode string) error {
	switch mode {
	case "", "managed", "owner":
		return nil
	default:
		return fmt.Errorf("admin.mode must be \"managed\" or \"owner\", got %q", mode)
	}
}

func validateWorkspaceSeeds(seeds []WorkspaceSeed) error {
	var errs []error
	seenIDs := make(map[string]bool, len(seeds))
	seenRoots := make(map[string]bool, len(seeds))
	validScope := func(scope string) bool {
		switch scope {
		case "fs.read", "fs.write", "fs.delete", "pty.exec":
			return true
		default:
			return false
		}
	}
	for i, seed := range seeds {
		field := fmt.Sprintf("workspaces[%d]", i)
		if seed.WorkspaceID == "" {
			errs = append(errs, fmt.Errorf("%s.workspaceId is required", field))
		} else if !validWorkspaceID(seed.WorkspaceID) {
			errs = append(errs, fmt.Errorf("%s.workspaceId %q must match ^ws-[a-z0-9][a-z0-9-]{0,62}$", field, seed.WorkspaceID))
		} else if seenIDs[seed.WorkspaceID] {
			errs = append(errs, fmt.Errorf("%s.workspaceId %q is duplicated", field, seed.WorkspaceID))
		}
		if seed.WorkspaceID != "" {
			seenIDs[seed.WorkspaceID] = true
		}
		if strings.TrimSpace(seed.Label) == "" {
			errs = append(errs, fmt.Errorf("%s.label is required", field))
		}
		if seed.Root == "" {
			errs = append(errs, fmt.Errorf("%s.root is required", field))
		} else if strings.ContainsRune(seed.Root, '\x00') {
			errs = append(errs, fmt.Errorf("%s.root must not contain a NUL byte", field))
		} else if !filepath.IsAbs(seed.Root) {
			errs = append(errs, fmt.Errorf("%s.root must be an absolute path", field))
		} else {
			clean := filepath.Clean(seed.Root)
			if seenRoots[clean] {
				errs = append(errs, fmt.Errorf("%s.root duplicates another workspace root", field))
			}
			seenRoots[clean] = true
		}
		for j, scope := range seed.Scopes {
			if !validScope(scope) {
				errs = append(errs, fmt.Errorf("%s.scopes[%d] %q is unsupported (allowed: fs.read, fs.write, fs.delete, pty.exec)", field, j, scope))
			}
		}
	}
	return errors.Join(errs...)
}

func validWorkspaceID(id string) bool {
	if !strings.HasPrefix(id, "ws-") || len(id) > 66 {
		return false
	}
	for i, r := range id[3:] {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || (r == '-' && i > 0) {
			continue
		}
		return false
	}
	return len(id) > 3
}

func validateHosttermSources(sources []string) error {
	if len(sources) == 0 {
		return errors.New("hostterm.sources must contain at least one of tmux, screen")
	}
	for _, source := range sources {
		switch source {
		case "tmux", "screen":
		default:
			return fmt.Errorf("hostterm.sources contains unsupported source %q (allowed: tmux, screen)", source)
		}
	}
	return nil
}

// validateListenAddr 只允许回环：IPv4/IPv6 回环字面量，或解析结果全部为
// 回环地址的 localhost。0.0.0.0、::、局域网/公网地址与其他主机名一律拒绝。
func validateListenAddr(addr string) error {
	if addr == "" {
		return errors.New("listen.addr is required and must be a loopback address")
	}
	if ip := net.ParseIP(addr); ip != nil {
		if ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("listen.addr %q is not a loopback address (use 127.0.0.0/8, ::1, or localhost)", addr)
	}
	if strings.EqualFold(addr, "localhost") {
		ips, err := net.LookupIP(addr)
		if err != nil {
			return fmt.Errorf("listen.addr %q: localhost does not resolve: %w", addr, err)
		}
		if len(ips) == 0 {
			return fmt.Errorf("listen.addr %q: localhost resolved to no addresses", addr)
		}
		for _, ip := range ips {
			if !ip.IsLoopback() {
				return fmt.Errorf("listen.addr %q: localhost resolves to non-loopback address %s", addr, ip)
			}
		}
		return nil
	}
	return fmt.Errorf("listen.addr %q must be a loopback IP address or localhost", addr)
}

// validatePWAOrigin 要求 pwa.origin 是精确的 https://host[:port] 源：
// 必须有主机、使用 https、端口合法，且不含 userinfo、路径、查询、片段或
// 尾斜杠。错误信息不回显原值，避免把可能误填的凭据写入日志。
func validatePWAOrigin(origin string) error {
	const want = "pwa.origin must be an https origin of the form https://host[:port] with no path, query, fragment, or trailing slash"
	if origin == "" {
		return errors.New("pwa.origin is required (e.g. https://<node>.<tailnet>.ts.net)")
	}
	if strings.TrimSpace(origin) != origin || strings.ContainsAny(origin, " \t\r\n\\") {
		return errors.New(want)
	}
	u, err := url.Parse(origin)
	if err != nil {
		return errors.New(want)
	}
	if u.Scheme == "" || !strings.EqualFold(u.Scheme, "https") {
		return errors.New("pwa.origin must use the https scheme")
	}
	if u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("pwa.origin must be an https origin with a host and no userinfo")
	}
	// net/url 对空查询（问号）和空片段（井号）不一定体现在字段上，
	// 同时检查原文，并拒绝任何路径（包括单个尾斜杠）。
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(origin, "?#") {
		return errors.New("pwa.origin must not contain a path, query, fragment, or trailing slash")
	}
	if strings.HasSuffix(u.Host, ":") {
		return errors.New("pwa.origin has an empty port")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("pwa.origin port must be between 1 and 65535")
		}
	}
	return nil
}

func validateLogLevel(level string) error {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug", "info", "warn", "warning", "error":
		return nil
	default:
		return fmt.Errorf("log.level must be one of debug, info, warn, error, got %q", level)
	}
}

// validateStateOrRuntimeDir 要求非空绝对路径；目录允许尚不存在（由 store
// 启动时创建），但若路径已存在则必须是目录，且 Validate 自身不创建目录。
func validateStateOrRuntimeDir(field, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%s is required", field)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s must be an absolute path, got %q", field, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("cannot inspect %s %q: %w", field, path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s %q exists and is not a directory", field, path)
	}
	return nil
}

// validateExistingDir 要求路径必须已存在且是目录；Validate 从不创建它。
func validateExistingDir(field, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s %q does not exist", field, path)
		}
		return fmt.Errorf("cannot inspect %s %q: %w", field, path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s %q is not a directory", field, path)
	}
	return nil
}

func validatePluginRepos(repos []PluginRepo) error {
	var errs []error
	seen := make(map[string]bool, len(repos))
	for i, repo := range repos {
		field := fmt.Sprintf("pluginRepos[%d]", i)
		if strings.TrimSpace(repo.RepoID) == "" {
			errs = append(errs, fmt.Errorf("%s.repoId is required", field))
		} else if strings.ContainsAny(repo.RepoID, " \t\r\n/\\") {
			errs = append(errs, fmt.Errorf("%s.repoId %q is invalid", field, repo.RepoID))
		} else if seen[repo.RepoID] {
			errs = append(errs, fmt.Errorf("%s.repoId %q is duplicated", field, repo.RepoID))
		}
		if repo.RepoID != "" {
			seen[repo.RepoID] = true
		}
		if repo.IndexURL == "" {
			errs = append(errs, fmt.Errorf("%s.indexUrl is required", field))
		} else {
			parsed, perr := url.Parse(repo.IndexURL)
			if perr != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
				errs = append(errs, fmt.Errorf("%s.indexUrl must be an https URL without userinfo or fragment", field))
			}
		}
		if len(repo.PublicKeys) == 0 {
			errs = append(errs, fmt.Errorf("%s.publicKeys must contain at least one trusted Ed25519 public key", field))
		}
		for j, key := range repo.PublicKeys {
			valid := false
			for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
				if raw, derr := enc.DecodeString(key); derr == nil && len(raw) == 32 {
					valid = true
					break
				}
			}
			if !valid {
				errs = append(errs, fmt.Errorf("%s.publicKeys[%d] must be a base64-encoded 32-byte Ed25519 public key", field, j))
			}
		}
	}
	return errors.Join(errs...)
}

// validateWebApps enforces the Wave 3 first-party remote Web app (DSH Web)
// configuration contract: disabled by default, independent HTTPS app origin
// (same hostname as pwa.origin, different port/origin), loopback gateway
// listener distinct from the main listener, and DSH enabled together with it.
func validateWebApps(c *Config) error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	if c == nil {
		return nil
	}

	// DSH legacy binding origin/listen are optional when DSH is disabled but
	// must still be syntactically valid/conflict-free when supplied.
	if c.WebAppsEnabled || c.WebAppsOrigin != "" || (c.WebAppsListen != "" && c.WebAppsListen != "127.0.0.1:8790") {
		if c.WebAppsOrigin != "" {
			if err := validateAppOrigin(c.WebAppsOrigin, c.PWAOrigin); err != nil {
				add(fmt.Errorf("webapps.origin: %w", err))
			}
		}
		if c.WebAppsListen != "" {
			if err := validateWebAppsListen(c.WebAppsListen, c.ListenAddr, c.ListenPort); err != nil {
				add(fmt.Errorf("webapps.listen: %w", err))
			}
		}
	}
	if c.CodeServerOrigin != "" {
		if err := validateAppOrigin(c.CodeServerOrigin, c.PWAOrigin); err != nil {
			add(fmt.Errorf("code-server.origin: %w", err))
		}
	}
	if c.CodeServerListen != "" {
		if err := validateWebAppsListen(c.CodeServerListen, c.ListenAddr, c.ListenPort); err != nil {
			add(fmt.Errorf("code-server.listen: %w", err))
		}
	}
	if c.WebAppsEnabled {
		if !c.DSHEnabled && !c.CodeServerEnabled {
			add(errors.New("webapps.enabled=true requires at least one of dsh.enabled or code-server.enabled"))
		}
	}
	if !c.WebAppsEnabled {
		if c.DSHEnabled {
			add(errors.New("dsh.enabled=true requires webapps.enabled=true"))
		}
		if c.CodeServerEnabled {
			add(errors.New("code-server.enabled=true requires webapps.enabled=true"))
		}
	}
	if c.DSHEnabled {
		if c.WebAppsOrigin == "" {
			add(errors.New("webapps.origin is required when dsh.enabled=true"))
		}
		if c.WebAppsListen == "" {
			add(errors.New("webapps.listen is required when dsh.enabled=true"))
		}
	}
	if c.CodeServerEnabled {
		if c.CodeServerOrigin == "" {
			add(errors.New("code-server.origin is required when code-server.enabled=true"))
		}
		if strings.TrimSpace(c.CodeServerCommand) == "" {
			add(errors.New("code-server.command is required when code-server.enabled=true"))
		}
	}
	if c.CodeServerCommand != "" {
		if err := validateDSHCommand(c.CodeServerCommand); err != nil {
			add(fmt.Errorf("code-server.command: %w", err))
		}
	}
	if c.CodeServerAuth != "" && c.CodeServerAuth != "none" {
		add(errors.New("code-server.auth must be \"none\""))
	}
	if c.CodeServerWorkspace != "" {
		if !filepath.IsAbs(c.CodeServerWorkspace) {
			add(fmt.Errorf("code-server.workspace must be an absolute path, got %q", c.CodeServerWorkspace))
		} else if info, err := os.Stat(c.CodeServerWorkspace); err != nil || !info.IsDir() {
			add(errors.New("code-server.workspace must be an existing absolute directory"))
		}
	}
	for label, path := range map[string]string{
		"code-server.user_data_dir":  c.CodeServerUserDataDir,
		"code-server.extensions_dir": c.CodeServerExtensionsDir,
	} {
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			add(fmt.Errorf("%s must be an absolute path, got %q", label, path))
		} else if isPersonalCodeServerDir(path) {
			add(fmt.Errorf("%s must not point at or inside user personal code-server data/config", label))
		}
	}
	// Wave 16 profile sync sources. Sources are validated whenever supplied
	// (like workspace) so a stale/invalid local path is rejected even while the
	// corresponding switch is off; the switch additionally makes the source
	// required. The one-way copy targets are the isolated code-server dirs, so
	// a source may never overlap its target.
	userDataTarget, extensionsTarget := codeServerSyncTargets(c)
	for _, item := range []struct {
		label, flag, path       string
		required                bool
		targetLabel, targetPath string
	}{
		{"code-server.profile_source", "sync_profile", c.CodeServerProfileSource, c.CodeServerSyncProfile, "code-server.user_data_dir", userDataTarget},
		{"code-server.extensions_source", "sync_extensions", c.CodeServerExtensionsSource, c.CodeServerSyncExtensions, "code-server.extensions_dir", extensionsTarget},
	} {
		if item.path == "" {
			if item.required {
				add(fmt.Errorf("%s is required when code-server.%s=true", item.label, item.flag))
			}
			continue
		}
		switch {
		case strings.ContainsRune(item.path, 0):
			add(fmt.Errorf("%s must not contain a NUL byte", item.label))
		case !filepath.IsAbs(item.path):
			add(fmt.Errorf("%s must be an absolute path, got %q", item.label, item.path))
		case isPersonalCodeServerDir(item.path) || isPersonalCodeServerDir(resolvedPath(item.path)):
			add(fmt.Errorf("%s must not point at or inside user personal code-server data/config", item.label))
		case !isExistingDir(item.path):
			add(fmt.Errorf("%s must be an existing absolute directory", item.label))
		case pathsOverlap(item.path, item.targetPath):
			add(fmt.Errorf("%s must not overlap %s", item.label, item.targetLabel))
		}
	}
	if c.WebAppsOrigin != "" && c.CodeServerOrigin != "" && sameOrigin(c.WebAppsOrigin, c.CodeServerOrigin) {
		add(errors.New("webapps.origin and code-server.origin must differ"))
	}
	if c.WebAppsListen != "" && c.CodeServerListen != "" && sameListen(c.WebAppsListen, c.CodeServerListen) {
		add(errors.New("webapps.listen and code-server.listen must differ"))
	}
	if c.DSHEnabled {
		if c.DSHAttach != "" {
			if err := validateDSHAttach(c.DSHAttach); err != nil {
				add(fmt.Errorf("dsh.attach: %w", err))
			}
			if c.DSHSecretFile == "" {
				add(errors.New("dsh.secret_file is required when dsh.attach is set"))
			} else if !filepath.IsAbs(c.DSHSecretFile) || strings.ContainsRune(c.DSHSecretFile, 0) {
				add(fmt.Errorf("dsh.secret_file must be an absolute path, got %q", c.DSHSecretFile))
			}
		} else {
			if err := validateDSHCommand(c.DSHCommand); err != nil {
				add(fmt.Errorf("dsh.command: %w", err))
			}
			if c.DSHSecretFile != "" {
				add(errors.New("dsh.secret_file is only valid with dsh.attach"))
			}
		}
		if c.DSHHome != "" {
			if !filepath.IsAbs(c.DSHHome) {
				add(fmt.Errorf("dsh.home must be an absolute path, got %q", c.DSHHome))
			}
			if strings.ContainsRune(c.DSHHome, 0) {
				add(errors.New("dsh.home must not contain a NUL byte"))
			}
			if isPersonalDSHHome(c.DSHHome) {
				add(errors.New("dsh.home must not point at or inside the user's personal ~/.dsh"))
			}
		}
	}
	return errors.Join(errs...)
}

func originParts(raw string) (host, port string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", "", false
	}
	port = u.Port()
	if port == "" {
		port = "443"
	}
	return strings.ToLower(u.Hostname()), port, true
}

func sameOrigin(a, b string) bool {
	ah, ap, aok := originParts(a)
	bh, bp, bok := originParts(b)
	return aok && bok && ah == bh && ap == bp
}

func sameListen(a, b string) bool {
	ah, ap, err1 := net.SplitHostPort(a)
	bh, bp, err2 := net.SplitHostPort(b)
	if err1 != nil || err2 != nil || ap != bp {
		return false
	}
	normalize := func(h string) string {
		if strings.EqualFold(h, "localhost") {
			return "127.0.0.1"
		}
		return strings.ToLower(h)
	}
	return normalize(ah) == normalize(bh)
}

// codeServerSyncTargets returns the isolated code-server data directories used
// by Wave 16 profile sync. Defaults mirror cmd/platformd's resolver so
// validation can reject a source that overlaps the directory being written.
func codeServerSyncTargets(c *Config) (userDataDir, extensionsDir string) {
	userDataDir = c.CodeServerUserDataDir
	extensionsDir = c.CodeServerExtensionsDir
	if c.StateDir != "" {
		if userDataDir == "" {
			userDataDir = filepath.Join(c.StateDir, "code-server", "user-data")
		}
		if extensionsDir == "" {
			extensionsDir = filepath.Join(c.StateDir, "code-server", "extensions")
		}
	}
	return userDataDir, extensionsDir
}

// pathsOverlap reports whether a and b are the same path or one is inside the
// other. Empty paths never overlap. It checks the lexical paths first and then
// their real locations (resolving symlinks on the deepest existing prefix) so
// a symlinked source cannot alias its own target.
func pathsOverlap(a, b string) bool {
	if rawPathsOverlap(a, b) {
		return true
	}
	return rawPathsOverlap(resolvedPath(a), resolvedPath(b))
}

func rawPathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

// resolvedPath resolves symlinks in the deepest existing prefix of path while
// preserving any not-yet-created suffix. It returns Clean(path) when nothing
// can be resolved.
func resolvedPath(path string) string {
	if path == "" {
		return ""
	}
	clean := filepath.Clean(path)
	suffix := ""
	cur := clean
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if suffix == "" {
				return resolved
			}
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		suffix = filepath.Join(filepath.Base(cur), suffix)
		cur = parent
	}
}

func isExistingDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isPersonalCodeServerDir(path string) bool {
	home := os.Getenv("HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return false
	}
	clean := filepath.Clean(path)
	for _, rel := range []string{filepath.Join(".local", "share", "code-server"), filepath.Join(".config", "code-server")} {
		personal := filepath.Clean(filepath.Join(home, rel))
		if clean == personal || strings.HasPrefix(clean, personal+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func validateAppOrigin(origin, pwaOrigin string) error {
	const want = "must be an https origin of the form https://host[:port] with no path, query, fragment, userinfo, or trailing slash"
	if origin == "" || strings.TrimSpace(origin) != origin || strings.ContainsAny(origin, " \t\r\n\\") {
		return errors.New(want)
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New(want)
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(origin, "?#") || strings.HasSuffix(u.Host, ":") {
		return errors.New(want)
	}
	if port := u.Port(); port != "" {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 1 || n > 65535 {
			return errors.New("port must be between 1 and 65535")
		}
	}
	// Compare against pwa.origin when it is valid. Same hostname is required;
	// same scheme/host/port (same origin) is rejected.
	if pwaOrigin != "" {
		pu, perr := url.Parse(pwaOrigin)
		if perr == nil && pu.Scheme != "" && pu.Hostname() != "" {
			if !strings.EqualFold(u.Hostname(), pu.Hostname()) {
				return errors.New("must use the same hostname as pwa.origin (different port)")
			}
			if strings.EqualFold(origin, pwaOrigin) {
				return errors.New("must not equal pwa.origin")
			}
			// Normalize default ports so https://h and https://h:443 compare equal.
			appPort := u.Port()
			if appPort == "" {
				appPort = "443"
			}
			pwaPort := pu.Port()
			if pwaPort == "" {
				pwaPort = "443"
			}
			if strings.EqualFold(u.Hostname(), pu.Hostname()) && appPort == pwaPort {
				return errors.New("must use a different origin/port from pwa.origin")
			}
		}
	}
	return nil
}

func validateWebAppsListen(listen, mainAddr string, mainPort int) error {
	host, portStr, err := net.SplitHostPort(listen)
	if err != nil || host == "" || portStr == "" {
		return errors.New("must be a loopback host:port")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	if err := validateListenAddr(host); err != nil {
		return errors.New("must listen on a loopback host (127.0.0.0/8, ::1, or localhost)")
	}
	if port == mainPort && (strings.EqualFold(host, mainAddr) || (isLoopbackListenHost(host) && isLoopbackListenHost(mainAddr))) {
		return errors.New("must differ from the main listen addr/port")
	}
	return nil
}

func isLoopbackListenHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isPersonalDSHHome(path string) bool {
	home := os.Getenv("HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return false
	}
	personal := filepath.Clean(filepath.Join(home, ".dsh"))
	clean := filepath.Clean(path)
	return clean == personal || strings.HasPrefix(clean, personal+string(os.PathSeparator))
}

// validateDSHAttach accepts only a loopback HTTP origin: attach mode proxies
// to an already-running DSH Web process on this host, never a remote server.
func validateDSHAttach(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n\\") {
		return errors.New("must be a loopback http:// origin with no path, query, fragment, or userinfo")
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("must be a loopback http:// origin with no path, query, fragment, or userinfo")
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
		return errors.New("must be a loopback http:// origin with no path, query, fragment, or userinfo")
	}
	if !isLoopbackListenHost(u.Hostname()) {
		return errors.New("must point at a loopback host (127.0.0.1, ::1, or localhost)")
	}
	return nil
}

func validateDSHCommand(command string) error {
	if strings.TrimSpace(command) == "" || strings.TrimSpace(command) != command {
		return errors.New("is required and must not contain surrounding whitespace")
	}
	if strings.ContainsAny(command, " \t\r\n;&|`$<>()\\\"'") {
		return errors.New("must not contain shell metacharacters or whitespace")
	}
	if strings.Contains(command, "/") && !filepath.IsAbs(command) {
		return errors.New("must be an absolute path or a bare command name")
	}
	if command == "." || command == ".." {
		return errors.New("must be an absolute path or a bare command name")
	}
	return nil
}

func validateBrowser(c *Config) error {
	if !c.BrowserEnabled {
		return nil
	}
	if strings.TrimSpace(c.BrowserCommand) == "" {
		return errors.New("browser.command: required when browser.enabled is true")
	}
	if strings.ContainsAny(c.BrowserCommand, "\x00\r\n") {
		return errors.New("browser.command: invalid control character")
	}
	return nil
}
