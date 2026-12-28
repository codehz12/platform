# `dshremote.v1`：DSH 语义任务视图协议（C1 设计）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 5 C1 已实现（2026-12-20）：`internal/dshremote` proxy-backed service + kernel `dshremote.v1` + PWA 任务视图；`sessions.page`/实时/写操作未实现 |
| 范围 | 平台保留 capability `dshremote.v1` 的服务端协议、授权/集成、读模型与验收 |
| 相关 | [dsh-remote.md](dsh-remote.md)、[webapps.md](webapps.md)、[webapps-plugin.md](webapps-plugin.md)、[client/dshremote-view.md](../client/dshremote-view.md) |
| 结论 | 新增**平台保留** `dshremote.v1`，通过 managed DSH 插件的回环认证代理读取 `/api`；首片只读 `sessions.list` + `sessions.snapshot`（最新窗口），无实时流、无自动轮询、无 prompt/审批、无 `session/page`（待 live 验证后 Phase 1b） |

## 1. 目标与边界

目标：让平板/浏览器在不下载 DSH Web 客户端 bundle（空 profile 约 5.4 MB，已有 profile 实测约 14.4 MB）的情况下，读取同一 DSH 实例的会话列表、运行状态和最新消息窗口。DSH 仍在服务器上执行任务，手机只接收裁剪后的语义 JSON。

首片只读：

- `sessions.list`：会话摘要列表（时间倒序、offset/limit 分页）。
- `sessions.snapshot`：指定会话的最新消息窗口（最多 50 条，响应有硬上限）。
- 无 `sessions.prompt`、`sessions.cancel`、审批答复、附件上传、附件下载。
- 无实时 follow/events；无自动轮询。新鲜度来自用户手动“刷新”/重新进入视图；不建立长连接。
- 无 `session/page`（更早历史）：Phase 0 只验证了 `session/follow` snapshot，`session/page` 只有源码依据；须先 live probe（见 §9）再把 `sessions.page` 作为 Phase 1b 加入。首片遇到 `hasMore:true` 只展示“还有更早记录”提示，不提供加载按钮，也不伪造历史。

## 2. 架构与数据源（与 Wave 4 A1 对齐）

Wave 4 A1 中 DSH 已经是 `pluginhost` 管理的 **受管内置插件** `platform-dsh`：

- 插件内部持有 `internal/dsh`（launch/attach）和 `internal/dshproxy`（插件自有回环认证代理，注入 DSH cookie、重写 Host/Origin）。
- 插件通过 Host API `host.webapp.register` 注册 app `dsh`，`UpstreamURL` 就是该回环代理。
- DSH cookie/secret **不经过 Host API、内核或客户端**；平台核心不再直接读取 `.credentials.yaml`。
- `webapp.v1` 的平台网关把浏览器认证与 DSH 认证分开。

因此 **`dshremote.v1` 不能回到 platformd 直接读 `secret_file` 的实现**：launch 模式根本拿不到 DSH 端口/token，attach 模式也不应重新持有 secret。语义服务改为调用**已注册的 DSH 插件回环代理**：

```text
PWA (WSS dshremote.v1)
  └─ kernel DSHRemote dispatch（平台保留，不走插件能力表）
       └─ internal/dshremote.Service（platformd，无 DSH cookie/secret）
            └─ 通过 webapp registry 取得 dsh 的受管 proxy URL（仅 appId/pluginId=dsh）
                 └─ platform-dsh dshproxy（插件持有 DSH cookie/secret）
                      └─ DSH loopback /api/session/list、/api/remote.mux
```

- `platformd` 在 `webapp.Service` 上增加**内部只读查询 + 变更观察**接口（不暴露给客户端/AdminService）：
  - `LookupApp(appID)` 返回 `PluginID` 与 loopback `UpstreamURL`（仅供平台核心；不写入 `webapp.v1`/welcome/admin）。
  - `SetAppObserver(fn)`：注册/注销 app 时通知；回调在锁外执行。平台核心用它在 DSH 注册时探测、注销时清除语义服务。
  - 只接受 `appID="dsh" && pluginID="dsh"`。即使其他插件误注册 `dsh` 也不被 `dshremote` 采用（A1 本身也限制根 app 冲突）。
- `internal/dshremote` 增加 proxy-backed client 构造（复用同一 `ListSessions`/`Snapshot` 逻辑，不设置 DSH cookie；由插件代理注入）。Phase 0 的 `New(attachOrigin, secretFile)` 仅供 developer CLI/POC；平台服务使用 proxy 构造，**不读取 secret**。
- 源 readiness = DSH app 已注册且代理可用 + 一次 `session/list` 语义探测成功。launch 与 attach 都走同一路径：attach 共享桌面 DSH；launch 使用插件自有的隔离 DSH。任何路径都不启动第二个 DSH、不新增监听端口。
- 现有 DSH Web（`webapp.v1` + attach）保持不变；语义视图是补充/低带宽路径，不替代完整 Web UI。

## 3. 协议

`dshremote.v1` 是**平台保留 capability**，不是插件能力，不在插件管理 catalog，不出现在 `hello.capabilities` 的客户端支持列表；只作为 `welcome.capabilities` 服务端广告项。`webapp.runtime.v1` 仍被过滤，不会进入 welcome。

### 3.1 广告条件

- `platformd` 构造可选的 `DSHRemote` 服务并注入 kernel。
- 当且仅当 **DSH managed plugin 已注册 app `dsh`** 且 **DSH remote 服务完成一次成功 `sessions.list` 探测** 时 `Ready()=true`，welcome 才追加 `dshremote.v1`。
- 初始插件注册是异步的：welcome 是连接时快照，新连接在探测成功后才会看到该能力；已有连接不热刷新，需重连/刷新（与 `webapp.v1` 一致）。
- DSH 插件停止/禁用、app 注销、探测失败或 DSH 协议形状不匹配：`Ready()=false`；新连接不再看到该 capability。已有连接保留快照，但相关 op 返回 `dshremote.unavailable`/`dshremote.unsupported`，客户端必须显示可见错误，不把旧数据当成功。
- 探测失败时允许低频重试（建议 5s，失败退避至 30s）；**Ready 后不做后台轮询**，只在操作失败时降级并重新探测。不得在空闲时周期性请求 DSH session 数据。
- `[webapps]` 关闭 / DSH 插件禁用 / 未注册 app 时：语义服务不 Ready；不产生新端口或 DSH 子进程。

### 3.2 授权

- 所有**已认证配对设备**（operator 与 admin）可调用，和 `webapp.v1` 一致；不新增 admin 门控。
- 这是 **DSH owner 级只读视图**：插件代理使用 owner browser-session cookie，绕过 DSH 的 non-owner 限制；可见性完全由平台配对决定。必须按受信任单用户部署理解；不宣称 DSH per-peer 权限生效。
- 不按 workspace 隔离；不返回 `cwd`/host 路径。没有 per-device session 状态，操作无缓存会话；设备撤销关闭 WSS 即可，无需额外撤销表。
- 请求不传 URL/upstream/cookie/secret；服务只使用注册表解析出的 DSH proxy。

### 3.3 通用信封与限制

请求/响应沿用现有 WSS `request`/`result` 信封；结果字段为 lowerCamel JSON。所有参数必须严格校验（拒绝未知字段、负数、越界、空 sessionId）。服务端对 DSH 的调用使用独立 HTTP/WS timeout（默认 15s），并受连接 context 取消约束。

- `sessionId`：`[A-Za-z0-9._:-]{1,200}`；只作为 DSH address 的 session 部分，绝不拼入 URL path/query。
- 单次 `sessions.list` 结果硬上限：50 条；默认 20。
- 单次 `sessions.snapshot` 消息数硬上限：50 条；默认 20；响应 JSON 硬上限 **64 KiB**。
- 缓存：首片不缓存 DSH 原始 session/list（该响应本身约 7xx KiB/当前 138 条）；每个 list 请求会由服务端向本机 DSH 取一次并裁剪。HTTP 响应解码上限 8 MiB；超限/畸形 fail closed。
- 日志绝不记录 cookie/secret、原始 DSH 响应、消息正文、`cwd`、projections/tokenUsage/contextPressure/tool 参数/附件内容；只记录 operation、deviceId（审计可接受）、sessionId（如需要）、字节数、错误码、耗时。错误响应不包含原始 DSH message（只映射到固定错误码，必要时附白名单安全 reason）。

## 4. 操作

### 4.1 `sessions.list`

params（均可省略）：

```json
{"limit": 20, "offset": 0}
```

- `limit` 1..50（默认 20）；`offset` 0..10000（默认 0）。越界/非整数 → `dshremote.invalid_request`。
- 服务端调用 DSH `POST /api/session/list`（`payload.args._request={}`），按 `updatedAt` 降序、`sessionId` 升序稳定排序，然后 `[offset, offset+limit)` 切片。
- 由于 DSH 0.2.1-rc.2 的 `list` 忽略 cursor，分页是**平台服务端对全量裁剪列表的 offset 切片**；`total` 是全量条数。每次请求仍会向 DSH 取全量，设备端只拿到切片。
- result：

```json
{
  "sessions": [
    {
      "sessionId": "session-...",
      "title": "可选标题（≤160 runes）",
      "updatedAt": 1790000000000,
      "running": true,
      "blank": false,
      "agentAvailable": true,
      "formatStatus": "current",
      "parentSessionId": "session-...",
      "origin": "subagent"
    }
  ],
  "total": 138,
  "offset": 0,
  "limit": 20,
  "hasMore": true,
  "nextOffset": 20,
  "generatedAtMs": 1790000000123
}
```

- 字段：`sessionId`、`title`（可省；来自 DSH projection 的 title，截断）、`updatedAt`（毫秒）、`running`、`blank`、`agentAvailable`、`formatStatus`（可省）、`parentSessionId`/`origin`（可省，subagent 关系）。
- **不返回**：`cwd`、`projections`、`tokenUsage`、`contextPressure`、`goal`、任何消息/附件/工具内容。
- `nextOffset` 仅在 `hasMore` 时出现；`generatedAtMs` 是服务端生成响应时间（毫秒），用于“上次刷新”提示。`hasMore` 为 `offset+len(sessions) < total`。

### 4.2 `sessions.snapshot`

params：

```json
{"sessionId": "session-...", "maxMessages": 20}
```

- `sessionId` 必填且合法；`maxMessages` 1..50（默认 20）。
- 服务端通过插件代理调用 DSH `WS /api/remote.mux` open `session/follow`（`payload.args.request`，地址 `{kind:"session",sessionId}`，`maxMessages`），只读取 opening `snapshot`，收到 snapshot 后立即 `cancel` 并关闭 WS；**不订阅后续 events、不保持长连接**。使用现有 `internal/dshremote` 的 envelope/stream 校验逻辑，但新增内容投影（Phase 0 的 metadata-only 摘要不满足语义视图）。
- result：

```json
{
  "sessionId": "session-...",
  "cursor": 632,
  "hasMore": true,
  "messages": [
    {
      "kind": "user",
      "seq": 610,
      "time": 1790000000000,
      "text": "修一下构建脚本",
      "truncated": false
    },
    {
      "kind": "assistant",
      "seq": 611,
      "time": 1790000000123,
      "text": "我先查看...",
      "toolCalls": ["bash"]
    },
    {
      "kind": "tool_call",
      "seq": 612,
      "time": 1790000000200,
      "toolName": "bash"
    },
    {
      "kind": "tool_result",
      "seq": 613,
      "time": 1790000000300,
      "toolName": "bash",
      "isError": false,
      "text": "exit code 0"
    }
  ],
  "omittedRecords": 0,
  "truncated": false,
  "generatedAtMs": 1790000000400
}
```

- `cursor` 是 DSH snapshot `cursor`（数值，非秘密；用于未来 `session/page` 的 `throughSeq`）。
- `hasMore` 是 DSH snapshot 的“还有更早记录”；`truncated` 表示服务端因 `maxMessages`/64KiB/文本上限裁剪过（若服务端丢弃了最旧 messages，强制 `hasMore:true`）；`omittedRecords` 是被过滤的非消息类记录数（不返回其内容）。
- messages 按 DSH `seq` 升序（旧→新）；没有 `seq` 的合成记录按 DSH 原顺序，保持稳定。
- **page 不在首片**：`hasMore:true` 时 UI 只提示“还有更早记录”。Phase 1b 在 live 验证 DSH `session/page` 后新增 `sessions.page`（params 将包含 `{sessionId, throughSeq, beforeSeq?, maxMessages}`，返回同样 messages/`oldestSeq`/`hasMore`）；在此之前不注册该 op，不伪造。

#### 4.2.1 消息投影白名单（DSH 0.2.1-rc.2）

只读取 `SessionHistoryRecord` 的 `type:"event"` / `event:{type,seq,time,data}`；其他 `assistant-stream` 帧全部忽略（不跟随）。

| DSH event.type | `kind` | 投影（安全字段） |
|---|---|---|
| `user/message` | `user`（`data.source.kind=="user"`）否则 `context` | `seq/time`；`text` 由 `data.content` 中 `type=="text"` 的块拼接；`attachments` 只记 image/file 数量；不返回块原数据 |
| `assistant/message` | `assistant` | `text` 只取 `data.message.content` 的 text 块；`toolCalls` 只列 `type=="tool-call"` 的 `name`（**不返回 arguments**）；丢弃 reasoning/usage/stream/source/replayState |
| `tool/call` | `tool_call` | `toolName=data.name`；**不返回 arguments**；记录 callId→toolName 映射到服务端内部（用于下一条 result），响应不返回 callId |
| `tool/result` | `tool_result` | `text` 只取 `data.message.content` 的 text 块；`isError=data.message.isError`；`toolName` 由同窗口前面的 callId 映射；不返回 meta/error.reason/附件字节 |
| `assistant/attempt`、`developer/message`、`system/message`、`model/selection`、`turn/*`、`step/*`、`tool/*` 未知类型 | 丢弃 | 计入 `omittedRecords` 数量；不报错、不返回内容 |

白名单只对上述四种投影；遇到已知类型但所需字段缺失/类型错误：fail closed（`dshremote.unsupported` 或协议错误），不猜测；未知 future event 类型丢弃（向前兼容），但已知类型的危险字段绝不透传。

- `text` 为纯文本预览：每个 message 最多 **2000 Unicode runes**（超出 `truncated:true`，加省略号）；所有 text 只从 `content[type=text].text` 取，不取 reasoning。
- `attachments`（可选）：`{images:number,files:number}`，只计数，不返回字节/路径/文件 id。
- 首片不支持发送 prompt、审批 reply、user-question answer、session control、附件上传；不调用 `session/prompt`、`session/cancel`、`session/control`、`/connect`。
- 原始 DSH 字段 `data`、`cwd`、`projections`、`tokenUsage`、`contextPressure`、`usage`、`meta`、`sourceEventSeqs`、`arguments`、`reasoning`、`replayState` 一律不进入响应。

### 4.3 错误码

| 协议码 | 触发 |
|---|---|
| `dshremote.invalid_request` | 参数非法/越界/未知字段、非法 `sessionId`、未知 op 参数 |
| `dshremote.unavailable` | DSH app 未注册、插件/代理不可用、DSH 连接失败/超时、服务未 ready、DSH 返回 401/5xx（不区分内部细节） |
| `dshremote.session_not_found` | DSH `session/not-found`（或 page/snapshot 明确会话不存在） |
| `dshremote.unsupported` | DSH 响应/帧形状不符合锁定版本、缺少/异常必要字段、未知 op、`session/page` 未实现/不可用 |
| `protocol.unsupported` | `dshremote.v1` 未实现该 op（框架层） |
| `internal` | 仅编码/服务内部错误（不泄露 DSH 内容） |

`RemoteError` 的原始 DSH message 只用于内部日志的安全摘要（截断、无正文；优先只记 code），不直接返回客户端。错误中不得出现 cookie/secret/路径/原始消息。

## 5. 服务/内核集成（实施契约）

### 5.1 `internal/webapp` 内部访问接口

在不改变 `webapp.v1` 契约的前提下增加（仅 Go 包内/平台核心使用，不写入协议或 admin 结果）：

```go
type AppUpstream struct {
    AppID    string
    PluginID string
    Upstream *url.URL // loopback proxy origin
}
func (s *Service) LookupApp(appID string) (AppUpstream, bool)
func (s *Service) SetAppObserver(fn func(AppUpstream, bool)) // bool=registered
```

- `LookupApp` 返回已注册 app 的不可变副本；找不到返回 false。
- `SetAppObserver` 在注册/注销后、锁外调用；observer 必须快速返回，不得在回调里阻塞注册/注销。
- 只作为 `internal` 包接口；不改变 `AppRegistration` 的客户端可见字段，不把 upstream 暴露给 `webapp.v1`。

### 5.2 `internal/dshremote` 服务

新增（或扩展现有包）：

```go
type Service struct { /* proxy resolver, current client, readiness, retry */ }
func NewService(opts ServiceOptions) *Service // Resolve via webapp registry; logger
func (s *Service) Ready() bool
func (s *Service) List(ctx, offset, limit int) (ListResult, error)
func (s *Service) Snapshot(ctx, sessionID string, maxMessages int) (SnapshotResult, error)
func (s *Service) Close() // cancel probe/retry, drop client
```

- `ServiceOptions` 注入 `Resolve func() (proxyURL string, ok bool)` 和观察钩子；platformd 用 `webapp.Service.LookupApp` + observer 适配。
- 注册 app 后立即做一次 `session/list` 探测（固定 `limit=1` 语义，但 DSH 会返回全量）；成功才 `Ready=true`；失败则保持 false，按 5s/30s 退避重试，直到成功或 app 注销。
- `Ready()` 只读当前缓存状态，不做网络 I/O（welcome 路径不阻塞）。
- `List`/`Snapshot` 要求 Ready；每次调用使用当前 proxy URL 构造/复用 client；调用错误：
  - 连接/超时/5xx/401 → 标记 unavailable（后续请求/下次重连触发重新探测；不丢弃已有 view），返回 `dshremote.unavailable`。
  - 形状/版本不符 → 标记 not-ready，返回 `dshremote.unsupported`；记录安全码，不记录响应。
- app 注销/插件停止：立即 `Ready=false`，取消重试/探测，清空 client；不保持任何 DSH session/WS 长连接。
- 复用 Phase 0 的 `ListSessions`/envelope/WS 校验；新增内容投影与 proxy-backed 构造（无 cookie）；Phase 0 CLI 保持可用/不进 release。
- 服务不需要新 listener；不写 state；不做 per-device 缓存。

### 5.3 kernel

- `Deps` 增加可选 `DSHRemote` 接口；nil 保持 P0/P1 测试装配不变：

```go
type DSHRemote interface {
    Ready() bool
    List(ctx context.Context, offset, limit int) (any, error)
    Snapshot(ctx context.Context, sessionID string, maxMessages int) (any, error)
}
```

（具体返回类型由 kernel adapter 转成 `any`/map，避免 kernel 依赖 dshremote 类型。）

- `handleRequest` 在 `webapp.v1` 之前/同层识别 `dshremote.v1`：平台保留，不走插件解析、不要 workspace/instance 校验；参数解析严格；`ctx` 用连接 context + 15s timeout（防止单请求无限占用）。
- `handleDSHRemoteRequest` 只分发 `sessions.list`/`sessions.snapshot`；未知 op → `protocol.unsupported`；调用失败 → `asProtocolError`（保留 `dshremote.*`）；结果 typed struct JSON → map 信封（同 `webapp.v1` 的 marshalling 模式）。
- `capabilities()`：健康插件列表过滤 `webapp.runtime.v1`（已有）后，若 `dshremote.Ready()` 追加 `dshremote.v1`；不把内部 runtime 能力暴露。`welcome` 仍然是快照。
- 设备角色：无额外 admin 检查（所有已认证配对设备）；不新增 AdminService op。可选 admin status 追加 capability 不是首片要求。
- P0/P1 装配（`DSHRemote=nil`）行为完全不变。

### 5.4 platformd wiring / lifecycle

1. 构建 `webapp.Service`，传给 Host API registrar；构建 managed `platform-dsh` 插件（A1）。
2. 构建 `internal/dshremote.Service`，注入从 `webapp.Service` 解析 dsh app upstream 的函数，并注册 app observer；构建 kernel 时注入 `DSHRemote`。
3. 插件启动（异步）注册 app `dsh` → observer 触发一次探测 → Ready 后新 WSS welcome 广告 `dshremote.v1`。
4. 关闭顺序：停止接受新 WSS/关闭 dshremote（取消探测/关闭 client）→ webapp gateway/插件／DSH 按现有顺序关闭；不产生 DSH 子进程/监听。
5. 不改变 `[webapps]`/`[dsh]` 配置；不把 DSH secret/cookie 复制到 platformd 新变量。若 A1 未启用/插件不可用，语义服务保持 unavailable；launch/attach 均由插件负责。

## 6. 新鲜度/流量决策

- **无实时事件/无 follow 长连接**：`sessions.snapshot` 只读 opening snapshot 后立刻 cancel；不订阅 `$events`/durable events，不创建持久 WS。首片不实现巧妙的“等待新事件”或 long-poll。
- **无自动轮询**：视图挂载时一次 list（+ 选中会话一次 snapshot）；用户点击“刷新”重新请求当前数据；不设定时器/心跳。空闲时 `dshremote.v1` 无请求流量。
- **Reconnect**：连接断线时视图显示断线/过期；重连后执行一次 list（以及当前选中 session 的 snapshot，若 sessionId 仍 stable）；失败显示明确错误，不继续用旧快照当新数据。此重连刷新不是周期轮询。
- 运行状态（running/updatedAt）在两次刷新之间可能陈旧；UI 显示“上次刷新”和只读提示，不宣称实时。后续如需实时，另立**低频（≥10–15s）轮询或平台 capability event/stream**协议（不作为首片）。
- 服务端 readiness 探测只在 app 注册/失败时运行，Ready 后不做空闲轮询；探测不受客户端可见字节影响。

## 7. 安全与隐私

- 继续用平台 WSS 设备认证，无新端口/域名/TLS/CSP frame-src 改动；DSH 仍是本机 loopback 访问。
- DSH cookie/secret 只在 `platform-dsh` 插件（dshproxy）内存；platformd semantic service 仅知道受管代理 URL；不得回读 `.credentials.yaml`（Phase 0 CLI 的显式 attach 构造不用于平台服务）。
- 所有 session/message 内容都是用户私有数据：不得进入日志、错误、welcome、admin 结果、布局、URL、console；只返回白名单投影和截断提示。手机只缓存内存中的最新窗口；不持久化正文/cursor/secret。
- `dshremote.v1` 是 owner 级只读可见性；所有配对设备可读，等同现有 DSH Web attach 的可见性；不提供写/审批。若未来允许写，需重新设计逐 session 授权、审计、幂等；不在首片。
- 版本/协议门禁：DSH 0.2.1-rc.2 锁定；每次启动/探测校验 session/list 形状，操作时校验 snapshot/tool 投影；形状不符 fail closed。DSH 升级必须跑契约测试；不因 UI 兼容而放宽未知字段透传。
- 资源：服务端每次 list 读取原始 ~7xx KiB（loopback），设置 8 MiB 解码上限/15s 超时；设备响应 ≤30 KiB（limit 50 实测 14,050B）；snapshot 响应 ≤64 KiB；`maxMessages` 50；不可用/慢 DSH 不得阻塞 kernel/其它能力（请求在 goroutine，timeout；welcome 不探测网络）。
- 不调用 `/connect`（避免创建 v2 owner/占 socket）；不写入 DSH session；不创建第二个 DSH 进程；不调用 prompt/cancel/control/approval。

## 8. 测试与验收

### 8.1 单元/集成（Go）

- fake proxy/DSH HTTP/WS：`session/list` `_request`、`session/follow` `request`、snapshot/projection、business error (`result.ok=false`)、malformed/未知事件/缺失字段 fail closed；`sessions.list` offset/limit/sort/total/nextOffset；`sessions.snapshot` maxMessages/truncation/64KiB/2000-rune/omittedRecords/attachments/toolName mapping；不输出 cwd/projections/usage/arguments/reasoning/raw data。
- Service：observer 注册→探测 ready；探测失败→not ready/退避；app 注销/插件停止→not ready/client cleared；ready 后无后台网络请求（fake 统计空闲）；请求失败降级与重连探测；proxy URL 更新。
- Kernel：`Deps.DSHRemote=nil` 行为不变；welcome 无/有/ready/not-ready 条件；`dshremote.v1` 不走插件、不出现插件能力；未知 op/参数校验/错误映射；所有配对角色可调用；`webapp.runtime.v1` 仍被过滤；`webapp.v1` 不回归。
- Client：见 [dshremote-view.md](../client/dshremote-view.md) §6。
- 版本契约：固定 0.2.1-rc.2 的 projection fixtures；DSH 升级测试失败必须显式 not-ready/unsupported，不能静默显示错内容。

### 8.2 live（真实 DSH 0.2.1-rc.2，既有 attach 或 launch）

- 先跑 Phase 0 基准：`session/list` raw 规模（当前约 752 KiB/138 条）；裁剪 list limit 20/50 目标 ≤30 KiB（Phase 0 已得 5,542/14,050B）；snapshot maxMessages 20/50 目标 ≤64 KiB，验证实际文本/工具/附件投影。
- 无新 DSH 子进程、无新监听端口、无 `/connect` v2、桌面 DSH Web 同时可用；在 launch 模式也通过插件代理验证。
- 设备端初始语义视图不请求 `:8443`/DSH Web bundle；list+snapshot 总字节远小于 5.4 MB；空闲 10s 无新请求；refresh 只发一次 list/snapshot。
- app 插件禁用/DSH 停止：新连接无 `dshremote.v1`；已有视图显示 unavailable；恢复后重新探测/新连接可用。secret/cookie/正文不出现在日志/错误。
- 若 live 验证 `session/page` 成功，再进入 Phase 1b；若失败，保持首片无 page，记录原因。

### 8.3 E2E（关联客户端）

- 真实 attach 桌面 DSH（或 launch 临时 DSH）：PWA 点击“任务”→ 会话列表 → 选中 → 最新消息窗口；仅 WSS `dshremote.v1`，不加载 DSH Web iframe；刷新/重连/错误路径见客户端文档。
- 现有 14 项 E2E（含 DSH Web launch、managed DSH toggle、CSP）必须保持；新增 E2E 不新建 DSH 子进程（launch 模式由 managed 插件按现有方式启动）。

## 9. Phasing 与非目标

- **C1a（首片）**：`dshremote.v1` list+snapshot 只读；服务/内核/客户端/视图；手动刷新；无 page/实时/写。
- **C1b**：live 验证 `session/page` 后加 `sessions.page` 与“更早”；验证事件形状后再考虑实时任务状态（低频或平台事件）；不默认开启。
- **后续**：prompt/审批/附件/写操作、多 DSH 源/多用户、OS 沙箱、原生客户端、dsh-Go 集成、DSH Remote 完整桥。
- 非目标：不替代完整 DSH Web；不把 DSH 私有事件/插件 UI 暴露给 PWA；不支持 code-server/多 app；不做实时流/高频轮询；不引入新网络入口。

## 10. 开放风险

1. DSH `/api` 与 `session/follow` 内部字段并无跨版本稳定承诺；首片绑定 0.2.1-rc.2，必须 contract test + live probe；版本不匹配 fail closed。
2. Phase 0 的 `session/follow` 只验证 metadata；消息投影需用真实 snapshot 校验 `user/message`/`assistant/message`/`tool/*` 的 JSON 形状（尤其 `content` 块/空内容/附件），实现时必须脱敏探针，不把正文写日志。
3. DSH `session/list` 全量原始 payload 约 752 KiB/138 条，服务端每次 list 都会读取；若未来 session 数量很大，需在本机加有界缓存/singleflight，但不得把原始 payload 下发给设备或在本进程长期保留正文。
4. `platform-dsh` 的 proxy URL 是内部回环认证代理；`dshremote.Service` 通过 webapp registry 访问它是新的核心↔插件协作面。必须只允许受管 dsh app，不能变成任意 plugin → 任意 URL 的平台读取通道。
5. 所有配对设备可读 owner 级 DSH 会话；如设备角色模型收紧，需要为 `dshremote.v1` 引入 per-app/角色策略并重新评审。
6. `session/page`、`tool/result` 关联、图片/文件/工具消息的形状尚未全部 live 验证；Phase 1b 前必须补真实样本与脱敏 fixtures。
