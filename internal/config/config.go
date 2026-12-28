// Package config 定义服务端配置的类型、默认值与加载/校验入口。
//
// 配置格式与键名以 design/plan/deployment.md §5 为准：TOML 配置文件
// （--config / PLATFORM_CONFIG），来源优先级为
// 内置默认 < 配置文件 < 环境变量 < 单次 CLI 参数。
//
// Load 只负责读取/覆盖（含用户级目录默认值解析），不自动调用 Validate；
// 调用方（cmd/platformd）应在启动早期分别调用 Load 与 Validate。
package config

import (
	"time"

	"platform/pkg/protocol"
)

// PluginSpec 是一个内置插件进程的启动与身份声明。
type PluginSpec struct {
	// ID 是插件的稳定标识（握手 pluginId 与 socket 名使用）。
	ID string
	// Command 是要执行的插件可执行文件；Args 是不含内核附加参数的基础参数。
	// 内核启动时还会附加 --socket 与 --data-dir（见 docs/impl/README.md）。
	Command string
	Args    []string
	// Capability 是该插件提供的能力契约 ID（如 pty.v1）；多能力插件用
	// Capabilities，非空时覆盖 Capability。
	Capability string
	// Capabilities optionally declares a multi-capability plugin contract.
	Capabilities []string
	// HostAPI lists allowed host.* methods for managed/trusted plugins.
	HostAPI []string
	// Managed marks a built-in plugin that pluginmgr may enable/disable.
	Managed bool
	// RestartPolicy is ""/"auto" (existing policy) or "never".
	RestartPolicy string
	// Version 是期望的插件语义化版本，用于握手校验。
	Version string
}

// PluginRepo is a locally configured trusted plugin repository (P1f). Repo
// URLs and trusted Ed25519 public keys are local-only configuration; remote
// admin clients can only reference an existing repoId.
type PluginRepo struct {
	RepoID     string   `toml:"repoId"`
	IndexURL   string   `toml:"indexUrl"`
	PublicKeys []string `toml:"publicKeys"`
}

// WorkspaceSeed is the optional config seed for a workspace (only used to
// bootstrap the runtime Workspace Registry; once workspaces.json exists the
// registry is authoritative and these values are ignored).
type WorkspaceSeed struct {
	WorkspaceID string   `toml:"workspaceId"`
	Label       string   `toml:"label"`
	Root        string   `toml:"root"`
	Scopes      []string `toml:"scopes"`
}

// Limits 是协议、流、并发与资源限制。
type Limits struct {
	MaxHeader             int
	MaxPayload            int
	StreamWindow          int
	RetainBytes           int
	HeartbeatIntervalMs   int
	HeartbeatTimeoutMs    int
	NoAttachRetention     time.Duration
	ControlRequestTimeout time.Duration
	PluginApplyTimeout    time.Duration
	MaxConnections        int
	MaxInflightRequests   int
	MaxStreams            int
	MaxStreamBytes        int
	MaxPTYInstances       int
}

// Timeouts 是控制面、插件与认证材料相关的超时/TTL。
type Timeouts struct {
	ControlRequest  time.Duration
	PluginHandshake time.Duration
	PluginShutdown  time.Duration
	PluginPing      time.Duration
	PairingCodeTTL  time.Duration
	ChallengeTTL    time.Duration
	TokenTTL        time.Duration
	UploadIdleTTL   time.Duration
}

// Config 是服务端的唯一配置来源。
//
// 字段与 TOML 键的对应关系（design/plan/deployment.md §5）：
//
//	ListenAddr     listen.addr
//	ListenPort     listen.port
//	PWAOrigin      pwa.origin
//	WebDir         web.dir
//	StateDir       state.dir
//	RuntimeDir     runtime.dir
//	WorkspaceRoot  workspaceRoot
//	LogLevel       log.level
//
// PWAOrigin 没有默认值且必填；WorkspaceRoot 仅用于首次创建默认 Session；
// StateDir / RuntimeDir 的部署目录默认值由 Load 根据 XDG/HOME 环境变量解析。
// Plugins 只由内置默认值填充，TOML 配置文件不能修改（未知键会被拒绝）。
type Config struct {
	ListenAddr    string
	ListenPort    int
	PWAOrigin     string
	WebDir        string
	StateDir      string
	RuntimeDir    string
	WorkspaceRoot string
	LogLevel      string

	// Workspaces optionally seed the P1 Workspace Registry when no
	// workspaces.json exists yet. Empty scopes default to ["fs.read"].
	Workspaces []WorkspaceSeed

	// PluginRepos are locally trusted signed plugin repositories (P1f). Empty
	// means plugin installation is unavailable; built-in plugins still run.
	PluginRepos []PluginRepo

	// AdminMode selects the access policy: "managed" (operator/admin + remote
	// flag; default) or "owner" (all paired devices are effective owner; remote
	// admin management enabled). Empty is treated as managed for old configs;
	// Load/Default populate "managed".
	AdminMode string

	// AdminRemote enables the remote platform.admin.v1 management capability
	// for admin-role devices in managed mode (P1e). Ignored in owner mode.
	// Default false; loopback CLI/admin.sock and `platform console` remain
	// available regardless.
	AdminRemote bool

	// HosttermEnabled/HosttermSources optionally enable the P1 hostterm.v1
	// adapter plugin (default disabled). Sources are restricted to tmux/screen.
	HosttermEnabled bool
	HosttermSources []string

	// Wave 3 first-party remote Web application (DSH Web). Disabled by
	// default; requires a dedicated HTTPS app origin and loopback gateway.
	WebAppsEnabled bool
	WebAppsOrigin  string
	WebAppsListen  string
	DSHEnabled     bool
	DSHCommand     string
	DSHHome        string
	// Wave 3b: attach to an already-running loopback DSH Web instead of
	// launching an isolated child. SecretFile is that DSH home's
	// .credentials.yaml (used only locally to mint a browser-session cookie).
	DSHAttach     string
	DSHSecretFile string

	// Wave 4 A2 first-party code-server app. Disabled by default. The
	// platform owns its HTTPS app origin/gateway binding; the managed builtin
	// plugin owns only the code-server child and loopback proxy.
	CodeServerEnabled       bool
	CodeServerOrigin        string
	CodeServerListen        string
	CodeServerCommand       string
	CodeServerWorkspace     string
	CodeServerUserDataDir   string
	CodeServerExtensionsDir string
	CodeServerAuth          string
	// Wave 16: optional one-way sync of a desktop VS Code profile (and
	// extensions) into the isolated code-server data directories before the
	// plugin starts. Both switches default to false; sources are local-only.
	CodeServerSyncProfile      bool
	CodeServerProfileSource    string
	CodeServerSyncExtensions   bool
	CodeServerExtensionsSource string

	// Wave 7 managed builtin browser plugin (headless Chromium + browser.v1).
	// Disabled by default; command points at a Chromium/Chrome executable.
	BrowserEnabled bool
	BrowserCommand string

	Plugins  map[string]PluginSpec
	Limits   Limits
	Timeouts Timeouts
}

// 内置插件 ID。插件 ID 与能力契约 ID 分开命名（design/plugins/package.md）。
const (
	ptyPluginID           = "pty"
	fsPluginID            = "fs"
	hosttermPluginID      = "hostterm"
	dshPluginID           = "dsh"
	codeServerPluginID    = "code-server"
	browserPluginID       = "browser"
	builtinPluginVersion  = "1.1.0"
	hosttermPluginVersion = "1.0.0"
	dshPluginVersion      = "0.2.0"
	codeServerVersion     = "0.1.0"
	browserVersion        = "0.1.0"
)

// Default 返回内置默认配置（TOML 配置、环境变量和 CLI 参数尚未覆盖之前的基线）。
//
// 文档明确给出的默认值都填入真实值：
//   - listen.addr=127.0.0.1、listen.port=8787、log.level=info
//   - 协议限制 64 KiB/64 KiB/256 KiB、心跳 30 秒/10 秒
//   - 每输出流保留 1 MiB、无附着保留 5 分钟、控制请求与 apply 软超时 30 秒
//   - 配对码 5 分钟、挑战 2 分钟、token 1 小时、上传空闲保留 1 小时
//   - 每 Session 终端实例上限 16、插件优雅退出等待 5 秒
//   - 内置 pty.v1 / fs.v1 插件声明（命令名 platform-pty / platform-fs）
//
// 文档未收口的资源上限与插件握手/健康检查时间（MaxConnections、
// MaxInflightRequests、MaxStreams、MaxStreamBytes、PluginHandshake、
// PluginPing）暂取保守值，待后续实现与测试收口。pwa.origin 没有默认值，
// web.dir / state.dir / runtime.dir / workspaceRoot 依赖部署形态，默认留空；
// 其中 state.dir / runtime.dir 的用户级路径由 Load 按 XDG/HOME 解析。
// Default official signed plugin repository (public key is public; private key stays outside the repo).
const (
	DefaultPluginRepoID        = "platform"
	DefaultPluginRepoIndexURL  = "https://raw.githubusercontent.com/codehz12/platform-plugins/main/index.json"
	DefaultPluginRepoPublicKey = "W+FL86/4G+3Lw2PSbCEkG96QIKaP2uZCKKEjdWXMb0g="
)

func Default() *Config {
	return &Config{
		ListenAddr: "127.0.0.1",
		PluginRepos: []PluginRepo{{
			RepoID:     DefaultPluginRepoID,
			IndexURL:   DefaultPluginRepoIndexURL,
			PublicKeys: []string{DefaultPluginRepoPublicKey},
		}},
		ListenPort:        8787,
		PWAOrigin:         "",
		WebDir:            "",
		StateDir:          "",
		RuntimeDir:        "",
		WorkspaceRoot:     "",
		LogLevel:          "info",
		AdminMode:         "managed",
		HosttermEnabled:   false,
		HosttermSources:   []string{"tmux", "screen"},
		WebAppsEnabled:    false,
		WebAppsOrigin:     "",
		WebAppsListen:     "127.0.0.1:8790",
		DSHEnabled:        false,
		DSHCommand:        "dsh",
		DSHHome:           "",
		CodeServerListen:  "127.0.0.1:8791",
		CodeServerCommand: "code-server",
		CodeServerAuth:    "none",
		BrowserCommand:    "chromium",
		Plugins: map[string]PluginSpec{
			ptyPluginID: {
				ID:         ptyPluginID,
				Command:    "platform-pty",
				Capability: "pty.v1",
				Version:    builtinPluginVersion,
			},
			fsPluginID: {
				ID:         fsPluginID,
				Command:    "platform-fs",
				Capability: "fs.v1",
				Version:    builtinPluginVersion,
			},
		},
		Limits: Limits{
			MaxHeader:             64 << 10,
			MaxPayload:            64 << 10,
			StreamWindow:          256 << 10,
			RetainBytes:           1 << 20,
			HeartbeatIntervalMs:   30000,
			HeartbeatTimeoutMs:    10000,
			NoAttachRetention:     5 * time.Minute,
			ControlRequestTimeout: 30 * time.Second,
			PluginApplyTimeout:    30 * time.Second,
			// 以下资源上限文档只要求“保守的固定上限/可配置”，具体数值待收口。
			MaxConnections:      64,
			MaxInflightRequests: 128,
			MaxStreams:          1024,
			MaxStreamBytes:      64 << 20,
			MaxPTYInstances:     16,
		},
		Timeouts: Timeouts{
			ControlRequest:  30 * time.Second,
			PluginHandshake: 5 * time.Second, // 文档未给数值，暂定。
			PluginShutdown:  5 * time.Second, // design/server/plugins/README.md：暂定 5 秒。
			PluginPing:      10 * time.Second,
			PairingCodeTTL:  5 * time.Minute,
			ChallengeTTL:    2 * time.Minute,
			TokenTTL:        1 * time.Hour,
			UploadIdleTTL:   1 * time.Hour, // design/capabilities/fs/streams.md：暂定 1 小时。
		},
	}
}

// ProtocolLimits 返回 welcome.limits 中声明的五项协议限制。
func (c *Config) ProtocolLimits() protocol.Limits {
	return protocol.Limits{
		MaxHeader:           c.Limits.MaxHeader,
		MaxPayload:          c.Limits.MaxPayload,
		StreamWindow:        c.Limits.StreamWindow,
		HeartbeatIntervalMs: c.Limits.HeartbeatIntervalMs,
		HeartbeatTimeoutMs:  c.Limits.HeartbeatTimeoutMs,
	}
}
