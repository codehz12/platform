package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// 环境变量名（design/plan/deployment.md §5；PLATFORM_WEB_DIR 为实现期补充）。
const (
	envStateDir      = "PLATFORM_STATE_DIR"
	envRuntimeDir    = "PLATFORM_RUNTIME_DIR"
	envWorkspaceRoot = "PLATFORM_WORKSPACE_ROOT"
	envListenAddr    = "PLATFORM_LISTEN_ADDR"
	envListenPort    = "PLATFORM_LISTEN_PORT"
	envPWAOrigin     = "PLATFORM_PWA_ORIGIN"
	envLogLevel      = "PLATFORM_LOG_LEVEL"
	envWebDir        = "PLATFORM_WEB_DIR"
)

// fileConfig 只包含 deployment.md §5 允许的八个 TOML 键。
//
// 指针字段用于区分“键未出现”和“显式写了零值/空串”。没有 plugins/limits/
// timeouts 字段，配合 MetaData.Undecoded 检查，用户无法通过 TOML 修改内置
// 插件命令/能力或协议/超时默认值。
type fileConfig struct {
	Listen struct {
		Addr *string `toml:"addr"`
		Port *int    `toml:"port"`
	} `toml:"listen"`
	PWA struct {
		Origin *string `toml:"origin"`
	} `toml:"pwa"`
	Web struct {
		Dir *string `toml:"dir"`
	} `toml:"web"`
	Hostterm struct {
		Enabled *bool     `toml:"enabled"`
		Sources *[]string `toml:"sources"`
	} `toml:"hostterm"`
	WebApps struct {
		Enabled *bool   `toml:"enabled"`
		Origin  *string `toml:"origin"`
		Listen  *string `toml:"listen"`
	} `toml:"webapps"`
	DSH struct {
		Enabled    *bool   `toml:"enabled"`
		Command    *string `toml:"command"`
		Home       *string `toml:"home"`
		Attach     *string `toml:"attach"`
		SecretFile *string `toml:"secret_file"`
	} `toml:"dsh"`
	CodeServer struct {
		Enabled          *bool   `toml:"enabled"`
		Origin           *string `toml:"origin"`
		Listen           *string `toml:"listen"`
		Command          *string `toml:"command"`
		Workspace        *string `toml:"workspace"`
		UserDataDir      *string `toml:"user_data_dir"`
		ExtensionsDir    *string `toml:"extensions_dir"`
		Auth             *string `toml:"auth"`
		SyncProfile      *bool   `toml:"sync_profile"`
		ProfileSource    *string `toml:"profile_source"`
		SyncExtensions   *bool   `toml:"sync_extensions"`
		ExtensionsSource *string `toml:"extensions_source"`
	} `toml:"code-server"`
	Browser struct {
		Enabled *bool   `toml:"enabled"`
		Command *string `toml:"command"`
	} `toml:"browser"`
	State struct {
		Dir *string `toml:"dir"`
	} `toml:"state"`
	Runtime struct {
		Dir *string `toml:"dir"`
	} `toml:"runtime"`
	WorkspaceRoot *string `toml:"workspaceRoot"`
	Log           struct {
		Level *string `toml:"level"`
	} `toml:"log"`
	Admin struct {
		Mode   *string `toml:"mode"`
		Remote *bool   `toml:"remote"`
	} `toml:"admin"`
	Workspaces  []fileWorkspaceSeed `toml:"workspaces"`
	PluginRepos []filePluginRepo    `toml:"pluginRepos"`
}

type filePluginRepo struct {
	RepoID     string   `toml:"repoId"`
	IndexURL   string   `toml:"indexUrl"`
	PublicKeys []string `toml:"publicKeys"`
}

type fileWorkspaceSeed struct {
	WorkspaceID string   `toml:"workspaceId"`
	Label       string   `toml:"label"`
	Root        string   `toml:"root"`
	Scopes      []string `toml:"scopes"`
}

// Load 从 path 读取 TOML 配置，并应用环境变量与内置默认值。
//
// 优先级：内置默认（含按 XDG/HOME 推导的用户级 state/runtime 目录）
// < 配置文件 < 环境变量。单次 CLI 参数由调用方在 Load 之后覆盖。
// path 为空时不读取配置文件；非空文件不存在、不可读或 TOML 解析失败都返回
// 明确错误（不会回退到默认值继续启动）。未知 TOML 键同样报错，避免错键被
// 静默忽略。Load 不自动调用 Validate，调用方应随后调用 cfg.Validate()。
func Load(path string, getenv func(string) string) (*Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	cfg := Default()
	// 目录默认值属于“内置默认”层级，先解析再让配置文件覆盖。
	applyDirectoryDefaults(cfg, getenv)

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config: read %s: %w", path, err)
		}
		var fc fileConfig
		md, err := toml.Decode(string(data), &fc)
		if err != nil {
			return nil, fmt.Errorf("config: parse TOML %s: %w", path, err)
		}
		if undecoded := md.Undecoded(); len(undecoded) > 0 {
			keys := make([]string, len(undecoded))
			for i, k := range undecoded {
				keys[i] = k.String()
			}
			sort.Strings(keys)
			return nil, fmt.Errorf("config: unknown key(s) in %s: %s", path, strings.Join(keys, ", "))
		}
		applyFile(cfg, &fc)
	}

	if err := applyEnv(cfg, getenv); err != nil {
		return nil, err
	}
	applyOptionalPlugins(cfg)
	return cfg, nil
}

// applyDirectoryDefaults 填入用户级部署的目录默认值。
//
// state.dir：$XDG_STATE_HOME/platform，否则 $HOME/.local/state/platform。
// runtime.dir：$XDG_RUNTIME_DIR/platform。XDG_RUNTIME_DIR 缺失时不猜系统级
// /run/platform（那通常是 root 目录、普通用户不可写），而是留空，由 Validate
// 给出明确错误，提示配置 runtime.dir、PLATFORM_RUNTIME_DIR 或 XDG_RUNTIME_DIR。
func applyDirectoryDefaults(cfg *Config, getenv func(string) string) {
	if cfg.StateDir == "" {
		if xdg := getenv("XDG_STATE_HOME"); xdg != "" {
			cfg.StateDir = filepath.Join(xdg, "platform")
		} else if home := getenv("HOME"); home != "" {
			cfg.StateDir = filepath.Join(home, ".local", "state", "platform")
		}
	}
	if cfg.RuntimeDir == "" {
		if xdg := getenv("XDG_RUNTIME_DIR"); xdg != "" {
			cfg.RuntimeDir = filepath.Join(xdg, "platform")
		}
	}
}

// applyFile 把出现过的 TOML 键覆盖到 cfg；未出现的键保持默认/推导值。
func applyFile(cfg *Config, fc *fileConfig) {
	if fc.Listen.Addr != nil {
		cfg.ListenAddr = *fc.Listen.Addr
	}
	if fc.Listen.Port != nil {
		cfg.ListenPort = *fc.Listen.Port
	}
	if fc.PWA.Origin != nil {
		cfg.PWAOrigin = *fc.PWA.Origin
	}
	if fc.Web.Dir != nil {
		cfg.WebDir = *fc.Web.Dir
	}
	if fc.State.Dir != nil {
		cfg.StateDir = *fc.State.Dir
	}
	if fc.Runtime.Dir != nil {
		cfg.RuntimeDir = *fc.Runtime.Dir
	}
	if fc.WorkspaceRoot != nil {
		cfg.WorkspaceRoot = *fc.WorkspaceRoot
	}
	if fc.Log.Level != nil {
		cfg.LogLevel = *fc.Log.Level
	}
	if fc.Hostterm.Enabled != nil {
		cfg.HosttermEnabled = *fc.Hostterm.Enabled
	}
	if fc.Hostterm.Sources != nil {
		cfg.HosttermSources = append([]string(nil), (*fc.Hostterm.Sources)...)
	}
	if fc.WebApps.Enabled != nil {
		cfg.WebAppsEnabled = *fc.WebApps.Enabled
	}
	if fc.WebApps.Origin != nil {
		cfg.WebAppsOrigin = *fc.WebApps.Origin
	}
	if fc.WebApps.Listen != nil {
		cfg.WebAppsListen = *fc.WebApps.Listen
	}
	if fc.DSH.Enabled != nil {
		cfg.DSHEnabled = *fc.DSH.Enabled
	}
	if fc.DSH.Command != nil {
		cfg.DSHCommand = *fc.DSH.Command
	}
	if fc.DSH.Home != nil {
		cfg.DSHHome = *fc.DSH.Home
	}
	if fc.DSH.Attach != nil {
		cfg.DSHAttach = *fc.DSH.Attach
	}
	if fc.DSH.SecretFile != nil {
		cfg.DSHSecretFile = *fc.DSH.SecretFile
	}
	if fc.CodeServer.Enabled != nil {
		cfg.CodeServerEnabled = *fc.CodeServer.Enabled
	}
	if fc.CodeServer.Origin != nil {
		cfg.CodeServerOrigin = *fc.CodeServer.Origin
	}
	if fc.CodeServer.Listen != nil {
		cfg.CodeServerListen = *fc.CodeServer.Listen
	}
	if fc.CodeServer.Command != nil {
		cfg.CodeServerCommand = *fc.CodeServer.Command
	}
	if fc.CodeServer.Workspace != nil {
		cfg.CodeServerWorkspace = *fc.CodeServer.Workspace
	}
	if fc.CodeServer.UserDataDir != nil {
		cfg.CodeServerUserDataDir = *fc.CodeServer.UserDataDir
	}
	if fc.CodeServer.ExtensionsDir != nil {
		cfg.CodeServerExtensionsDir = *fc.CodeServer.ExtensionsDir
	}
	if fc.CodeServer.Auth != nil {
		cfg.CodeServerAuth = *fc.CodeServer.Auth
	}
	if fc.CodeServer.SyncProfile != nil {
		cfg.CodeServerSyncProfile = *fc.CodeServer.SyncProfile
	}
	if fc.CodeServer.ProfileSource != nil {
		cfg.CodeServerProfileSource = *fc.CodeServer.ProfileSource
	}
	if fc.CodeServer.SyncExtensions != nil {
		cfg.CodeServerSyncExtensions = *fc.CodeServer.SyncExtensions
	}
	if fc.CodeServer.ExtensionsSource != nil {
		cfg.CodeServerExtensionsSource = *fc.CodeServer.ExtensionsSource
	}
	if fc.Browser.Enabled != nil {
		cfg.BrowserEnabled = *fc.Browser.Enabled
	}
	if fc.Browser.Command != nil {
		cfg.BrowserCommand = *fc.Browser.Command
	}
	if fc.Admin.Mode != nil {
		cfg.AdminMode = *fc.Admin.Mode
	}
	if fc.Admin.Remote != nil {
		cfg.AdminRemote = *fc.Admin.Remote
	}
	if len(fc.PluginRepos) > 0 {
		cfg.PluginRepos = make([]PluginRepo, 0, len(fc.PluginRepos))
		for _, repo := range fc.PluginRepos {
			cfg.PluginRepos = append(cfg.PluginRepos, PluginRepo{
				RepoID:     repo.RepoID,
				IndexURL:   repo.IndexURL,
				PublicKeys: append([]string(nil), repo.PublicKeys...),
			})
		}
	}
	if len(fc.Workspaces) > 0 {
		cfg.Workspaces = make([]WorkspaceSeed, 0, len(fc.Workspaces))
		for _, ws := range fc.Workspaces {
			cfg.Workspaces = append(cfg.Workspaces, WorkspaceSeed{
				WorkspaceID: ws.WorkspaceID,
				Label:       ws.Label,
				Root:        ws.Root,
				Scopes:      append([]string(nil), ws.Scopes...),
			})
		}
	}
}

// ApplyOptionalPlugins re-derives the optional built-in plugin declarations
// (hostterm, dsh, code-server, browser) from cfg's feature switches. Load
// already calls this; Wave 17 callers that apply a non-secret overlay to a
// loaded config call it again so derived plugin args follow the effective
// values. It is idempotent and does not read or write files.
func ApplyOptionalPlugins(cfg *Config) {
	applyOptionalPlugins(cfg)
}

// applyOptionalPlugins 根据可选配置把 hostterm 插件加入内置插件启动表。
// 默认关闭时不修改内置 pty/fs 集合；启用时由内核按 capability 路由到该插件。
func applyOptionalPlugins(cfg *Config) {
	if cfg == nil {
		return
	}
	if cfg.Plugins == nil {
		cfg.Plugins = make(map[string]PluginSpec)
	}
	if cfg.HosttermEnabled {
		cfg.Plugins[hosttermPluginID] = PluginSpec{
			ID:         hosttermPluginID,
			Command:    "platform-hostterm",
			Args:       []string{"--sources", strings.Join(cfg.HosttermSources, ",")},
			Capability: "hostterm.v1",
			Version:    hosttermPluginVersion,
		}
	} else {
		delete(cfg.Plugins, hosttermPluginID)
	}
	if cfg.DSHEnabled {
		home := cfg.DSHHome
		if home == "" && cfg.StateDir != "" {
			home = filepath.Join(cfg.StateDir, "dsh")
		}
		args := []string{"--mode=launch", "--command=" + cfg.DSHCommand, "--home=" + home}
		if cfg.DSHAttach != "" {
			args = []string{"--mode=attach", "--attach=" + cfg.DSHAttach, "--secret-file=" + cfg.DSHSecretFile}
		}
		cfg.Plugins[dshPluginID] = PluginSpec{
			ID:            dshPluginID,
			Command:       "platform-dsh",
			Args:          args,
			Capability:    "webapp.runtime.v1",
			Capabilities:  []string{"webapp.runtime.v1"},
			HostAPI:       []string{"host.webapp.register", "host.webapp.unregister"},
			Managed:       true,
			RestartPolicy: "never",
			Version:       dshPluginVersion,
		}
	} else {
		delete(cfg.Plugins, dshPluginID)
	}
	if cfg.CodeServerEnabled {
		args := []string{"--mode=launch", "--command=" + cfg.CodeServerCommand}
		if cfg.CodeServerWorkspace != "" {
			args = append(args, "--workspace="+cfg.CodeServerWorkspace)
		}
		if cfg.CodeServerUserDataDir != "" {
			args = append(args, "--user-data-dir="+cfg.CodeServerUserDataDir)
		}
		if cfg.CodeServerExtensionsDir != "" {
			args = append(args, "--extensions-dir="+cfg.CodeServerExtensionsDir)
		}
		cfg.Plugins[codeServerPluginID] = PluginSpec{
			ID:            codeServerPluginID,
			Command:       "platform-code-server",
			Args:          args,
			Capability:    "webapp.runtime.v1",
			Capabilities:  []string{"webapp.runtime.v1"},
			HostAPI:       []string{"host.webapp.register", "host.webapp.unregister"},
			Managed:       true,
			RestartPolicy: "never",
			Version:       codeServerVersion,
		}
	} else {
		delete(cfg.Plugins, codeServerPluginID)
	}
	if cfg.BrowserEnabled {
		profileDir := filepath.Join(cfg.StateDir, "browser", "profiles")
		args := []string{"--command=" + cfg.BrowserCommand, "--profile-dir=" + profileDir}
		cfg.Plugins[browserPluginID] = PluginSpec{
			ID:            browserPluginID,
			Command:       "platform-browser",
			Args:          args,
			Capability:    "browser.v1",
			Capabilities:  []string{"browser.v1"},
			Managed:       true,
			RestartPolicy: "never",
			Version:       browserVersion,
		}
	} else {
		delete(cfg.Plugins, browserPluginID)
	}
}

// applyEnv 应用 PLATFORM_* 环境变量覆盖；空值视为未设置。
func applyEnv(cfg *Config, getenv func(string) string) error {
	if v := getenv(envListenAddr); v != "" {
		cfg.ListenAddr = v
	}
	if v := getenv(envListenPort); v != "" {
		port, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("config: %s must be an integer: %w", envListenPort, err)
		}
		// 范围由 Validate 统一校验（Load 不自动 Validate）。
		cfg.ListenPort = port
	}
	if v := getenv(envPWAOrigin); v != "" {
		cfg.PWAOrigin = v
	}
	if v := getenv(envWebDir); v != "" {
		cfg.WebDir = v
	}
	if v := getenv(envStateDir); v != "" {
		cfg.StateDir = v
	}
	if v := getenv(envRuntimeDir); v != "" {
		cfg.RuntimeDir = v
	}
	if v := getenv(envWorkspaceRoot); v != "" {
		cfg.WorkspaceRoot = v
	}
	if v := getenv(envLogLevel); v != "" {
		cfg.LogLevel = v
	}
	return nil
}
