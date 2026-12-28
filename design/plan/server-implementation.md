# 服务端 P0 实现计划

| 项目 | 内容 |
|---|---|
| 状态 | 初稿（2026-12-18）；已按主会话裁决对齐；不写实现代码、不改设计树 |
| 负责范围 | Go 服务端包划分、接口/数据、并发/错误、服务端测试；不含客户端、验收测试矩阵与部署步骤 |
| 依据 | [顶层架构](../README.md)、[决策 0001](../decisions/0001-p0-baseline.md)、[决策 0002](../decisions/0002-pwa-tls-trust.md)、[协议骨架](../protocol/README.md)、[能力通用约定](../capabilities/README.md)、[服务端设计](../server/README.md)、[插件设计](../plugins/README.md)、[安全设计](../security/README.md) |
| 工作流约束 | [P0 实现计划总约束](README.md) |

## 1. 范围、非目标与依赖

- **范围**：一个服务端主进程（单内核）、每插件一个子进程的宿主、流管理器、默认 Session、认证/配对、回环 HTTP/WSS 入口、内置 pty/fs 插件、管理 CLI，以及让上述组件可测试的接口。
- **非目标**：Extension/WebView/插件母、Agent/Chat、串口、多 Session、第三方插件安装与沙箱、持久化流缓存、业务快照、本地 CA/TLS 终结、服务端主动出网。均按 [顶层架构 §1/§8](../README.md) 排除。
- **依赖**：字段与语义以 [协议骨架 §2/§5/§7](../protocol/README.md)、[pty.v1](../capabilities/pty/README.md)、[fs.v1](../capabilities/fs/README.md)、[内核](../server/kernel.md)、[Session](../server/session.md)、[流管理器](../server/streams.md)、[存储](../server/storage.md)、[插件宿主](../server/plugins/README.md)、[本地 RPC](../server/plugins/rpc.md)、[Host API](../server/plugins/host-api.md) 为准；本文只补实现结构，不重复这些 schema。
- **硬边界**：内核不解析能力 `op`/`params`/payload；视图生命周期在客户端；Session 只有一个默认实例；默认 Session 的 `workspaceRoot` 只存在于服务端。服务端只监听回环，外部 HTTPS/WSS 由 Tailscale 入口提供（[网络](../security/network.md)）。

## 2. Go 模块与包布局

P0 建议**单仓库、单 Go module**（首方插件随服务端构建，不做独立发版）；Go 1.24+，以便文件插件用 `os.Root` 做锚定解析，否则用 `openat2`。插件仍是独立进程，靠进程边界而非 Go module 边界隔离。二进制约为 `platformd`、`platform`、`platform-pty`、`platform-fs`（源码目录同名），由部署文档统一安装路径。

```text
（仓库根）
├─ go.mod
├─ cmd/platformd/      # 内核二进制 platformd：配置、装配、信号、启动/关闭
├─ cmd/platform/       # CLI 二进制 platform：pair / devices / revoke / status
├─ cmd/platform-pty/   # pty.v1 插件，二进制 platform-pty
├─ cmd/platform-fs/    # fs.v1 插件，二进制 platform-fs
├─ pkg/protocol/       # 客户端协议帧/信封/错误/限制；TS 端按同一文档手写
├─ pkg/rpc/            # 4 字节长度+JSON 头+payload 编解码、双向请求复用
├─ pkg/pluginkit/      # 插件 SDK：host.* 客户端 + plugin.* 分派与并发读
├─ plugins/pty/        # PTY/进程组/输出泵/输入应用；只依赖 pluginkit 与 PTY 库
├─ plugins/fs/         # 根锚定路径/上传临时文件/分块；只依赖 pluginkit 与 os.Root
└─ internal/
   ├─ config/          # 配置加载、默认值、校验
   ├─ store/           # 状态目录锁、state.json/devices.json 原子读写、插件临时目录
   ├─ session/         # 默认 Session 的加载/创建/只读快照
   ├─ auth/            # 配对码/挑战/token/设备记录/限速
   ├─ httpapi/         # 回环 HTTP：静态 PWA、配对端点、WSS 升级、Origin 校验
   ├─ kernel/          # 连接、握手、路由、平台操作、生命周期装配
   ├─ stream/          # 流管理器（数据面）
   ├─ instance/        # 实例注册表
   ├─ pluginhost/      # 子进程监管、本地 RPC、健康检查、重启退避
   ├─ hostapi/         # host.* 方法实现（Session/实例/流）
   └─ adminrpc/        # 本地管理 socket 的服务端/客户端
```

依赖方向必须单向，接口放在下层包中避免循环：

```text
cmd/platformd → httpapi → kernel → stream / instance / session / pluginhost / hostapi
                   │         └────→ pkg/protocol（帧类型与校验）
                   └→ auth → store
hostapi → stream / instance / session
pluginhost → pkg/rpc（通过 HostAPI 接口入站，不 import kernel）
stream → 仅 Attachment / Applier 接口（由 kernel/pluginhost 实现）
cmd/platform-pty / cmd/platform-fs → plugins/* → pkg/pluginkit → pkg/rpc
cmd/platform → adminrpc
```

- `internal/kernel` 是装配层；`httpapi` 只做 HTTP/Origin，`hostapi` 只做宿主侧方法，避免把协议解析和业务塞进同一包。
- 插件代码**不得** import `internal/*`；用一条 `go test` 的 import 检查守住该边界，否则“插件可脱离内核”的设计会退化为进程内调用。
- 首方插件：pty 用成熟 PTY 库，另用进程组/会话隔离与退出回收；fs 用根锚定 API，且上传临时文件放在目标同文件系统。两插件都通过 `pluginkit` 以全双工方式运行，等待 `host.stream.write` 背压时仍须继续读取内核的 `plugin.request`/`plugin.stream.apply`。

## 3. 关键结构、接口与并发

### 3.1 类型与接口骨架（Go 风格伪代码）

```go
// Config 是唯一配置来源；ListenAddr 必须解析到回环地址
type Config struct {
    ListenAddr, StateDir, RuntimeDir, PWADir, PWAOrigin string
    WorkspaceRoot string // 仅首次创建默认 Session 时使用；已有 Session 以 state.json 为准
    LogLevel     string
    Plugins  map[string]PluginSpec // 内置 pty.v1/fs.v1 → 命令、能力、版本
    Limits   Limits
    Timeouts Timeouts
}

// Session：字段见 server/session.md；加载后不可变，内核只读共享
type Session struct { ID, WorkspaceRoot string; CreatedAtMs int64; SchemaVersion int }

type Store interface {
    Lock() error                                    // 单实例排他锁（同一状态目录只允许一个内核）
    LoadSession() (Session, error); SaveSession(Session) error
    LoadDevices() ([]Device, error); SaveDevices([]Device) error
    PreparePluginDir(pluginID string) (string, error)
}

type Connection struct {
    id, deviceID, sessionID string
    out     chan outbound     // 有界；只由写循环消费
    pending map[string]*pending // requestId → 等待者；连接派发侧加锁
    ctx     context.Context; cancel context.CancelFunc
}

// Stream：字段见 server/streams.md；这里是实现附加的并发/附着状态
type Stream struct {
    mu sync.Mutex
    state StreamState; nextSeq, ackedSeq, appliedSeq, sentSeq uint64
    frames []Frame; retainedBytes int      // server→client，未确认
    inbound []InFrame; inboundBytes int    // client→server，待 apply
    attach Attachment; attachGen uint64
    signal chan struct{}                    // cap 1；状态推进/关闭时唤醒
}

type StreamManager interface {
    Open(ctx context.Context, pluginID string, spec OpenSpec) (streamID string, err error)
    Write(ctx context.Context, pluginID, streamID string, f OutFrame) (seq uint64, err error)
    Attach(conn Attachment, streamID string, cursor uint64) (fromSeq uint64, err error)
    Detach(conn Attachment, streamID string) error
    Ack(conn Attachment, streamID string, seq uint64) error
    Ingest(conn Attachment, f InFrame) error
    CloseInstance(pluginID, instanceID string, cause error)
    ClosePlugin(pluginID string, cause error)
}
type Attachment interface { ID() string; Send(raw []byte) error }
type Applier interface { Apply(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error }

type InstanceRegistry interface {
    Register(pluginID string, meta InstanceMeta) error
    Unregister(pluginID, instanceID string) error
    Lookup(sessionID, capability, instanceID string) (InstanceMeta, error)
    DropPlugin(pluginID string) []InstanceMeta
}

// PluginHost 管进程；PluginRPC 是它到单个插件的双向本地连接
type PluginHost interface {
    Start(ctx context.Context) error
    Call(ctx context.Context, pluginID string, req PluginRequest) (Result, error)
    Apply(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error
    Healthy(pluginID string) bool
    Stop(ctx context.Context) error
}
type PluginRPC struct {
    proc *exec.Cmd; conn net.Conn
    pending map[string]chan Result // 双向 request/result 复用
    writeCh chan []byte            // 唯一写循环
    host    HostAPI                // 入站 host.* 回调
}

// HostAPIServer 实现 HostAPI：校验调用插件身份，再转 Registry/StreamManager/Session
type HostAPIServer struct { /* 见 internal/hostapi */ }
type HostAPI interface {
    SessionGet(pluginID string) (Session, error)
    InstanceRegister(pluginID, capability, instanceID string) error
    InstanceUnregister(pluginID, instanceID string) error
    StreamOpen(pluginID string, spec OpenSpec) (string, error)
    StreamWrite(ctx context.Context, pluginID, streamID string, f OutFrame) (seq uint64, err error)
}

type Auth interface {
    NewPairingCode(ttl time.Duration) (code string, expiresAtMs int64, err error)
    Pair(ctx context.Context, code, name string, publicKeyJWK []byte) (deviceID string, err error)
    Challenge(ctx context.Context, deviceID string) (nonce string, expiresAtMs int64, err error)
    IssueToken(ctx context.Context, deviceID, nonce string, signature []byte) (token string, expiresAtMs int64, err error)
    Authenticate(ctx context.Context, deviceID, token string) (Device, error)
    Revoke(ctx context.Context, deviceID string) error // 保留记录并写 revokedAtMs
    ListDevices(includeRevoked bool) ([]Device, error)
    OnRevoke(fn func(deviceID string))
}
```

### 3.2 所有权、goroutine、锁/通道边界与背压

- **Connection**：每条连接一个读 goroutine、一个写 goroutine（WebSocket 唯一写者，消费有界 `out`）、零到多个请求 goroutine；`pending` 以互斥锁保护。连接断开只取消连接上下文，不取消已转发给插件的请求。
- **Session**：启动时加载/创建一次，之后不可变；修改只发生在启动初始化和关闭阶段。`Store` 是唯一磁盘写者，内部串行化、临时文件+fsync+rename，状态损坏时拒绝启动（[存储](../server/storage.md)）。
- **流**：`StreamManager` 独占所有 `Stream`；流内状态在 `mu` 下修改。每条 server→client 流有一个发送协程，按 `signal` 与客户端 ack 推进 `sentSeq`；每条 client→server 流有一个 apply 协程，严格按序把帧交给插件，成功后才推进 `appliedSeq` 并发 `ack`。**持流锁时不调用网络发送、插件 RPC 或写连接队列**。
- **附着**：一个流同一时刻只属于一个连接；`Attach` 更换附着时递增 `attachGen` 并取消旧发送协程，旧连接的迟到 `ack` 按代次丢弃。新建流由内核在 `result` 发送后自动附着到发起请求的连接；附着登记与“放行发送”分两步，保证 `result` 先于该流任何 `frame` 入连接写队列。客户端重连仍显式 `stream.attach`。
- **插件 RPC**：每条插件连接也是单读单写 + 每请求一个 goroutine + 独立写队列；读循环只解码和派发，绝不在读循环里等待流背压。`plugin.stream.apply` 由流管理器按流串行发起；`host.*` 入站请求也各起 goroutine，避免与 `plugin.request` 等待互锁。
- **背压链**：`host.stream.write` 先检查保留字节上限，满则等待 `signal`（由客户端 ack、流结束或关闭唤醒）后才分配 seq/入缓存；发送又受 `streamWindow` 与连接 `out` 队列约束。因此客户端变慢会依次阻塞 sender、填满保留缓存、阻塞插件的 write、最终让 PTY 停止读取；客户端→服务端方向由客户端遵守窗口，服务端只按未确认字节排队，插件慢则不发 ack。
- **唤醒/超时**：用带缓冲的 `signal` 通道而不是忙轮询；等待都带 context，可在流关闭、连接关闭、插件停止时退出。流过期由 `StreamManager` 的周期扫描（或可取消的逐流 timer）统一处理，避免定时器泄漏。`plugin.stream.apply` 失败时不 ack、停止该方向后续交付并关闭/标记该流失败；apply 超时按插件不健康走宿主清理/重启（P0 不加反向 error 帧）。
- **全局限制**：连接数、单连接在途请求数、单连接/单 Session 流数、总保留字节与总队列都设硬上限；超限在进入缓存前拒绝并记日志，不能等 OOM 才发现。

## 4. 关键流程的实现顺序

1. **启动**：加载并校验配置 → 获取单实例排他锁 → 加载/首次创建 `state.json` 与 `devices.json`（任一损坏、`state.json` 存在却丢失设备文件或两者不一致则拒绝启动并保留现场；已有 Session 的工作区缺失亦拒绝，不静默重建；首次启动要求工作区已由部署/初始化流程确认存在）→ 清理并准备插件目录/socket → 启动 `PluginHost` 并等待各内置插件握手（失败则禁用该插件并明确报错，服务仍启动）→ 启动回环 HTTP/WSS 与管理 socket → 报告就绪。文件插件在握手后经 `host.session.get` 创建默认实例并注册；pty 不预创建实例。
2. **关闭**：停止接受新连接 → 关闭现有连接 → 停止管理 socket → 通知插件优雅退出（5 秒后 SIGTERM，再超时 SIGKILL）→ 关闭状态与清理流/实例 → 释放状态目录锁。关闭会杀死所有 PTY；Session 元数据保留。
3. **WSS 握手与设备认证**：校验配置内的 PWA 来源 `Origin`；对非配置来源采用完成 WebSocket 升级后立即以 1008 `permission.denied` 关闭、不处理 `hello` 的方式，使客户端能读到受控结束码；其余连接进入未认证态并设握手超时。首帧必须是 `hello`，按 [传输认证](../security/transport.md) 校验 `{deviceId, token}`（token 只存哈希、查设备与过期、设备未撤销）；成功后返回 `welcome`（默认 Session、当前健康能力、`limits`），绑定设备并按 `heartbeatIntervalMs` 发 ping、以 `heartbeatTimeoutMs` 判失效；失败不进入请求阶段，按 [协议 §3](../protocol/README.md) 以 Close code + 错误码 reason（4400/4401/4403/4408/4426/4429/1008）结束，正常关闭用 1000/1001。**活跃连接不因 token 到期被断开**；撤销设备时认证层回调内核，以 4403 `auth.revoked` 关闭该设备全部活跃连接。
4. **请求路由**：逐帧校验帧格式/版本/Session/连接状态 → `platform.v1` 交内核（目前仅 `stream.attach`/`stream.detach`）→ 按 `capability` 查提供者与健康状态 → 带 `instanceId` 的请求先查注册表（Session、能力、插件、存在）→ 用原 `requestId` 登记等待者，异步调用 `plugin.request` 并原样转发 params/payload。任何失败按 [内核错误映射](../server/kernel.md) 返回；`params`、`op` 合法性完全交给插件。
5. **流的创建/写入/应用/确认**：插件在能力请求处理中 `host.stream.open`（校验能力与实例归属）→ 写入时 `host.stream.write` 分配 seq、入缓存并可能在保留上限处等待 → 插件把流描述放进操作结果 → 内核成功返回带 `result.streams` 的 result 时，只读取其中的流描述并把**新建流自动附着到发起该请求的连接**（不解析其他 result 字段），保证 result 先于该流任何 frame 入写队列，客户端无需为新流调用 `stream.attach` → server→client 从缓存按 seq 发送，客户端累计 ack 后才释放；client→server 帧由连接读循环校验方向/seq/窗口后入队，apply 协程逐帧调 `plugin.stream.apply`，插件成功返回后才向客户端发累计 ack，`end` 也同样要应用成功。apply 失败时不 ack、停止该方向交付并关闭/标记该流失败；apply 超时按插件不健康处置；P0 不引入反向 error 帧。
6. **客户端 attach/重连**：重连后逐流调用 `stream.attach`，校验 Session、流存在与方向；对 server→client 校验客户端已应用 cursor 是否在保留窗口内，对 client→server 以服务端 `appliedSeq` 决定 `fromSeq`（通常 +1，cursor 不用于回退），同一流新附着顶掉旧连接。附着后先入 result（server→client 再按 `fromSeq` 补发；client→server 接收客户端从 `fromSeq` 重发）。过期/游标越界返回 `stream.expired`；重复帧不重复应用，低于期望的帧可忽略但应重发当前累计 ack。`stream.detach`/连接断开只解除附着，流按无附着保留期计时；不停止实例。
7. **插件崩溃/重启与清理**：检测到 socket 断开、进程退出或 ping 超时即标记不健康并拒绝新请求（`capability.unavailable`）→ 注销该插件全部实例、将未结束的 server→client 流以带错误（能力不可用）的 `end` 结束并保留到 ack/过期、关闭 client→server 流、失败在途请求 → 按 1 秒起倍增、上限 30 秒的抖动退避重启，1 分钟内 5 次失败则标记 `failed` 停止自动重启。重启成功只恢复能力，不恢复实例/流；文件插件重建默认实例，客户端须重新发现。
8. **CLI 配对/撤销**：CLI 只通过 `<runtimeDir>/admin.sock`（0600、同 UID、本地 RPC 帧）调用运行中的内核；服务未运行时 CLI 报错，CLI 不直接读写 `devices.json`。CLI 输出配对码、`https://<origin>/#pair=<code>` 入口 URL（fragment 不进请求/日志）与终端二维码；P0 不输出服务端公钥指纹。配对码在内存中只存哈希，同一服务端仅一个活动码，生成新码使旧码失效。`/api/pair`、`/api/auth/challenge`、`/api/auth/token` 按 [配对](../security/pairing.md) 的冻结字段/错误体/签名（JWK；挑战 32 字节/2 分钟；`platform-auth-v1`+0x00+nonce，P1363 r‖s base64url；token 256 位/1 小时）实现，并走同一 HTTPS 来源与 Origin 校验；成功后原子写设备记录。限速以配对码哈希/deviceId/全局计数为主，不信任未经验证的转发头。撤销设备时保留记录并写 `revokedAtMs`，清空其 token/挑战，再以 4403 关闭活跃连接；设备不可重新激活，重新配对生成新 `deviceId`。

## 5. 配置、状态与限制

| 类别 | 内容与归属 |
|---|---|
| 配置来源 | **采用 TOML 配置文件**（`--config`/`PLATFORM_CONFIG`），优先级为 内置默认 < 配置文件 < 环境变量 < 单次 CLI 参数；键名固定为 [deployment 文档](deployment.md) §5 的 `listen.addr`、`listen.port`、`pwa.origin`、`web.dir`、`state.dir`、`runtime.dir`、`workspaceRoot`、`log.level`。`Config` 只在 `internal/config` 构造；`ListenAddr` 必须校验为回环，否则拒绝启动；已有 Session 的 `workspaceRoot` 与配置不一致时报错，P0 不支持运行中更换。 |
| 目录 | `<stateDir>`（0700）放状态与插件临时目录；`<runtimeDir>` 放插件 socket、管理 socket 与锁文件。`PWADir` 是静态资源目录；`PWAOrigin` 用于 Origin 白名单。 |
| 持久状态 | 仅 `state.json`（默认 Session）与 `devices.json`（设备记录；撤销保留记录并写 `revokedAtMs`），格式与原子写按 [存储](../server/storage.md)、[配对](../security/pairing.md)；未知 `schemaVersion`、文件损坏/丢失或两者不一致时拒绝加载并保留现场。 |
| 临时/内存 | `plugins/<pluginId>/` 每次启动清空；配对码/挑战/token 仅内存，重启全部丢失；设备记录保留；PTY 实例、文件实例、流缓存、上传临时状态均在内存或临时目录，重启丢失。 |
| 协议限制 | `maxHeader` 64 KiB、`maxPayload` 64 KiB、`streamWindow` 256 KiB、每条输出流保留 1 MiB（P0 每实例默认一视图）、无附着保留 5 分钟（[协议 §9](../protocol/README.md)、[流管理器](../server/streams.md)）；`welcome.limits` 固定字段为 `maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`（30000）、`heartbeatTimeoutMs`（10000）；超限硬拒绝并记日志。 |
| 超时 | 控制请求与 `plugin.stream.apply` 软超时默认 30 秒（apply 超时按插件不健康处理）；`host.stream.write` 的背压等待**不适用**短超时；心跳间隔 30 秒/pong 超时 10 秒；配对码 5 分钟、挑战 2 分钟、token 1 小时（安全文档默认）；插件握手、优雅退出、重启退避与失败阈值按 [插件宿主](../server/plugins/README.md)。 |
| 并发/配额 | 单连接在途请求数、单连接/单 Session 流数、总流数/总缓存、每 Session 终端实例数 16（pty 契约）、单连接读写缓冲区均配置化；具体数值由 deployment/test 子计划收口，实现不得硬编码在逻辑里。 |

## 6. 错误映射、幂等、超时、并发与易错点

- **错误映射**：握手/首帧/认证/Origin 失败用 [协议 §3](../protocol/README.md) 的受控 Close code 与错误码 reason，不返回 JSON；进入请求阶段后，协议/信封错误 → `protocol.bad_frame`/`protocol.unsupported`；版本不符 → `protocol.version_mismatch`；认证问题 → `auth.*`；无提供者 → `capability.not_found`；插件不健康/重启中/超时 → `capability.unavailable`（`details.reason="timeout"` 可辨）；版本不匹配被禁用 → `capability.version`；实例未注册 → `instance.not_found`；插件能力错误原样透传；本地 RPC 异常 → `internal` 并记日志。不得把插件内部异常伪装成网络错误。
- **幂等**：`idempotencyKey` 原样转发，内核不缓存、不去重、不自动重放；去重窗口由插件/能力负责（协议 §4.1）。超时只表示结果未知，不表示未执行；断线/超时后的重试由客户端按能力查询或用户确认。`pty.create` 在 P0 不声明幂等：结果未知时客户端用 `pty.list` 对账、不自动重试。
- **超时**：控制请求超时后停止等待并返回错误，但插件可能仍在执行；内核不能因此取消插件或回收它可能正在创建的实例。连接断开也不取消已转发请求。`host.stream.write` 因背压阻塞时只能由 ack、流关闭或取消唤醒。`plugin.stream.apply` 失败不 ack 且关闭该方向交付；apply 超时按插件不健康清理/重启，P0 不返回反向 error 帧。
- **Host API 调用顺序**：`host.session.get` 可在握手后调用；`host.instance.register` 必须在返回 `create` 结果之前；`host.stream.open` 在把流描述放进结果之前；同一流上的 `host.stream.write` 由插件串行等待（SDK 应强制一次一个）以保证 seq 顺序；`mode:"end"` 后不再写；实例结束路径中调用 `host.instance.unregister`；插件关闭时先结束流。内核按接收顺序处理 `host.*`，对同流写入串行化。
- **易错点**：
  - 在 `StreamManager` 锁内发送 WebSocket 或在 `PluginRPC` 读循环里等待背压 → 全局卡死；所有阻塞点必须在锁外、非读循环内。
  - 新流自动附着与 `result` 的先后、补发帧与实时帧的先后、旧连接 ack 干扰新附着；用连接写队列顺序和 `attachGen` 守住。
  - 把未确认的 `end` 帧提前回收、或丢弃最旧帧后仍允许 attach；必须有界缓存并显式标记不可恢复。
  - 连接断开后立即取消插件请求或关闭实例；实例只在 `stop`/插件崩溃/关闭时结束。
  - 客户端帧序校验过松导致重复写入；过严导致重连补发误判。重复帧仅在期望序号之前时忽略并重发累计 ack，不重复 apply。
  - `state.json`/`devices.json` 损坏或不一致时自动重建、插件临时目录不清理、多个内核并发写；启动锁、拒绝启动与保留现场要作为正常路径测试。
  - 管理 socket 或配对端点泄露到网络；日志记录 token/配对码/nonce/路径/payload（[审计](../security/audit.md)）。

## 7. 服务端自身测试策略

- **单元**：帧编解码（长度/上限/未知字段/二进制 payload/坏 JSON）、信封校验、错误映射与握手 Close code、token/配对码哈希与过期/一次性/限速、设备撤销记录、注册表归属、状态文件原子写与损坏/不一致拒绝、流 seq/ack/窗口/保留窗口/过期/附着代次；路径解析等插件领域行为由插件自身与验收测试覆盖，不在本层重复。
- **集成（同进程/回环）**：用 `httptest` 或回环端口启动 `httpapi`+`kernel`，用可控的假插件子进程（测试用二进制，支持注入延迟、阻塞、崩溃、静默）跑真实本地 RPC；客户端 WSS 测试器执行握手、请求、attach、ack、断线重连。覆盖正常终端/文件流生命周期、多连接、并发请求乱序完成。
- **故障注入**：杀插件/断其 socket、插件握手不匹配、插件永不回结果、`plugin.stream.apply` 返回失败或超时、客户端长时间不 ack、连接中途断开、超大/畸形帧、历史连接迟到 ack、状态/设备文件损坏或不一致、状态文件不可写、磁盘满（模拟）、SIGTERM 关闭；断言能力错误、流转 `end`、实例注销、重启退避和最终 `failed` 状态。用假时钟测试 TTL/保留期/退避，避免真实 sleep。
- **并发/资源**：`go test -race`；并发多流与背压下的内存上界、goroutine 泄漏（连接/插件/流关闭后计数回落到基线）、关闭顺序无死锁。对帧解析和流状态机做 fuzz（只喂解析层，不触发作业务）。
- **安全相关**：Origin 拒绝（1008 `permission.denied`）、认证/版本/限速 close code 是否正确区分、撤销设备写 `revokedAtMs` 并关闭活跃连接、token 不进日志、状态目录/socket 权限、静态资源与 API 的缓存头。完整验收、安全清点、性能/RDP 对照由 test-plan 负责，此处只保证服务端可测性与不变量。

## 8. 依赖/交接

- **给客户端实现（连接/流）**：回环 WSS `/ws`（Tailscale 反代为同源 HTTPS/WSS）与 `/api/pair`、`/api/auth/challenge`、`/api/auth/token`；配对字段、签名（P1363 r‖s、`platform-auth-v1`+0x00+nonce）与错误体按 [配对](../security/pairing.md)、[传输认证](../security/transport.md) 冻结。`welcome` 前失败使用协议 Close code 表（4400/4401/4403/4408/4426/4429/1008；正常 1000/1001）；`welcome.limits` 固定为 `maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`（30000）、`heartbeatTimeoutMs`（10000）。`hello` 认证材料为 `{deviceId, token}`。新建流在 `result.streams` 后由服务端自动附着，客户端无需对新流调用 `stream.attach`；重连时逐流 `stream.attach`，server→client 用已应用 cursor、client→server 按 `fromSeq` 重发；仅确认已应用帧，不重放非幂等请求，发现 `stream.expired` 后用能力操作重建。`pty` 输入/输出成对：任一方向过期须 detach 另一条并重新 `pty.attach` 整对，不能只重建单方向。
- **给测试计划**：可依赖本文的假插件/假时钟/故障注入接口与 §7 的不变量；服务端对外可测的边界是“WSS 帧 + HTTP 认证端点 + 管理 socket”，不提供测试专用网络端点。管理 socket 提供 `status`（就绪、Session、插件/能力健康）供本地健康检查；`pkg/protocol` 提供与客户端共用的 golden frames。验收必须覆盖插件重启/重启后实例消失、流过期、连接断开不取消实例、窗口背压。
- **给部署文档**：二进制约为 `platformd`、`platform`、`platform-pty`、`platform-fs`；需要统一 `Config` 字段（`ListenAddr`、`StateDir`、`RuntimeDir`、`PWADir`、`PWAOrigin`、`WorkspaceRoot`、`LogLevel`、插件命令）与 TOML 键名（`listen.addr`、`listen.port`、`pwa.origin`、`web.dir`、`state.dir`、`runtime.dir`、`workspaceRoot`、`log.level`），状态/运行目录布局、`admin.sock` 权限、回环监听与 Tailscale 反代配置、PWA 静态资源 `/`、`/ws` 与配对端点、systemd 启停/日志。**已确认假设**：内核不终结 TLS，只在 127.0.0.1 提供 HTTP/WS，由 Tailscale 入口终结 TLS；反向代理必须保留 `Origin`、`Host` 与 WebSocket Upgrade。配对输出使用 `<origin>/#pair=<code>`，不含服务端公钥指纹。
- **给主会话**：跨文档裁决已对齐；§9 只剩实现期验证项，不阻塞 M1 编码。

## 9. 已裁决/仍待验证

### 9.1 已裁决（2026-12-18，实现遵循；canonical 见 [主会话裁决](README.md)）

- **管理通道与命令行**：CLI 经 `<runtimeDir>/admin.sock`（0600、同 UID、本地 RPC 帧）调用运行中的内核；服务未运行时 CLI 报错；不直接写 `devices.json`。命令为 `platform pair`、`devices list/revoke`、`status`。
- **握手失败信号**：`welcome` 前用受控 WebSocket Close code + 错误码 reason（4400 `protocol.bad_frame`、4401 `auth.failed`、4403 `auth.revoked`、4408 `auth.expired`、4426 `protocol.version_mismatch`、4429 `auth.rate_limited`、1008 `permission.denied`）；正常关闭 1000/1001；不保证 JSON 错误体。
- **新流注册**：`result.streams` 由内核读取并在 result 之后自动附着到发起请求的连接，先 result 后该流任何 frame；客户端无需对新流调用 `stream.attach`；内核不解析其他业务 result 字段。
- **配对 API**：`POST /api/pair`、`/api/auth/challenge`、`/api/auth/token` 与 WSS `/ws`；字段、错误体、签名按 [配对](../security/pairing.md)：JWK、P1363 `r‖s` 64 字节 base64url、`platform-auth-v1`+0x00+nonce、配对码 5 分钟、nonce 2 分钟、token 1 小时，且仅内存；入口 `#pair=<code>`；限速以配对码哈希/deviceId/全局计数为主，不信任未经验证的转发头。
- **保留与限制**：每条输出流保留 1 MiB（P0 默认每实例一视图，多视图各自独立）；`welcome.limits` 固定为 `maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`（30000）、`heartbeatTimeoutMs`（10000）。
- **服务端身份**：P0 不生成长期身份密钥，配对输出不含公钥指纹（Tailscale HTTPS 提供传输信任）；原生 pinning 留后。
- **apply 失败/超时**：`plugin.stream.apply` 失败时不 ack、停止该方向交付并关闭/标记该流失败；超时按插件不健康处理；P0 不加反向 error 帧，由能力后续结果、相关输出流结束或重新 attach 的 `stream.expired` 体现。
- **命名与配置**：`platformd`、`platform`、`platform-pty`、`platform-fs`；TOML；配置键按 deployment §5；内核只监听回环 HTTP/WS，Tailscale 终结 TLS。
- **撤销与状态文件**：设备撤销保留记录并写 `revokedAtMs`；`state.json`/`devices.json` 损坏、丢失或互相不一致时拒绝启动并保留现场，不自动重置。
- **幂等**：内核不缓存、不去重 `idempotencyKey`；`pty.create` P0 不声明幂等，结果未知时客户端用 `pty.list` 对账且不自动重试。

### 9.2 仍待验证（不阻塞设计）

- Tailscale Serve 反代下的 `Origin`、WebSocket Upgrade、配对/认证限速与来源计数的实际行为；限速阈值、退避与锁定参数需实测调优。
- 流缓存、队列、并发流/请求等资源上限与背压阈值；8 小时稳定性与 RDP 对照的性能校准。
- 状态/设备文件损坏、缺失与不一致的恢复演练；一致性判定的具体边界（含备份恢复/显式恢复流程）在实现测试中固化。
- 审计日志事件名/字段与测试约定；协议 golden frames 在实现后做一次客户端/服务端双端联调确认。
- `admin.sock status` 之外的健康检查或 `platform doctor` 是否在 M1 之后增加；P0 先保证 `status`。
