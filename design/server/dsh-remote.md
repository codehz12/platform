# DSH 语义远程客户端（Wave 4 调研 / 设计草案）

| 项目 | 内容 |
|---|---|
| 状态 | 调研/设计（2026-12-20）；**Phase 0 只读 Go client + developer CLI 已实现**（`internal/dshremote`、`cmd/platform-dshremote-poc`，不进 release）；PWA 语义视图未实现 |
| 范围 | 以 DSH 0.2.1-rc.2 的实际远程 API 为依据，设计比 5.4 MB DSH Web iframe 更低带宽的会话/消息/任务进度客户端路径 |
| 相关文档 | [Web 应用首切片](webapps.md)、[客户端 Webapp View](../client/webapp-view.md)、[DSH 侦察](../../docs/recon/webapp-code-server-dsh.md)、[交接 §6.2](../../docs/handoff.md) |
| 关键结论 | DSH 0.2.1-rc.2 **有可用的本机远程 API**；平台 server-side bridge 可行；`headless` 不是远程服务；官方包集中未见独立的 "DSH Remote" 服务器插件；dsh-Go 的 `/dsh-go/v1/*` 是社区运行时补丁/桥，不是官方 DSH 0.2.1 内建接口 |

本文不改变现有 Web UI attach 方案。attach 是当前“平板续接已有 sessions/tasks”的可用解；本文设计的是其低带宽补充路径。

## 1. 问题与目标

### 1.1 已测基线

在当前主机、真实 DSH Web（`127.0.0.1:3080`）与尾网入口上实测：

| 场景 | 初始传输 | 请求数 | 首屏/说明 |
|---|---:|---:|---|
| PWA 自身 | 约 613 KB | 6 | 约 90 ms 就绪 |
| DSH Web（隔离空 profile，Wave 3 launch 模式） | **约 5.40 MB** | 32 | 引导页约 0.72 s；最大单资源为 DSH 客户端插件 bundle≈4.34 MB（encoded） |
| DSH Web（attach 到当前用户已有 profile） | **约 14.36 MB** | 93 | 含用户已装插件：4.35 MB 插件 bundle、2.74 MB 插件 bundle、2.83 MB 字体、1.13 MB `pluginManager/listBundles`、pet 视频等 |
| 浏览器缓存后的第二次打开（空 profile） | 约 629 KB | 32 | 依赖浏览器缓存 |
| 空闲（空 profile，20 s） | 0 HTTP 字节 | 0 | WebSocket 也无帧 |
| DSH 进程 RSS | 约 300 MB | — | platformd 约 19 MB；同 UID、无沙箱 |

另外，当前真实 `POST /api/session/list` 返回 **717,913 字节 / 136 条 Session**（55 个根、64 个 subagent、其余为其他父子关系；平均约 5.3 KB/条）。响应包含 `projections`（标题、goal、tokenUsage、contextPressure 等）和大量元数据；`SessionListRequest` 虽带 `cursor` 字段，但 0.2.1-rc.2 的 `list()` 实现忽略请求参数，返回全部可见 Session。对移动端这是比“首屏 JS”更直接的持续/按需成本来源。

这些数字说明：Web UI 的固定客户端 bundle 是最大首屏成本，而已有 profile 的插件进一步放大；只把 iframe 换成更轻的壳而不改变“下载 DSH Web 客户端”这一点，无法达到低带宽目标。

### 1.2 目标

- 平板只接收少量语义数据：Session 列表、选中 Session 的消息/事件增量、任务 running/审批/用户问题状态。
- 不在平板加载 DSH Web 的插件 bundle、字体、视频、客户端 UI；不把 DSH owner cookie/secret 交给浏览器。
- 继续使用平台现有 WSS 设备认证与配对，不新增公网/局域网监听端口；DSH 只通过本机回环访问。
- 复用现有 attach 的 DSH 实例与 session store，继续共享桌面任务，而不是新起第二个 DSH。
- 先验证只读链，再决定是否实现输入/审批/完整聊天 UI。

### 1.3 非目标（第一片）

- 全功能 DSH Web 替代品；原生插件视图/`/dsh-go/v1/*` 全量桥；图片/附件/附件上传；审批答复、用户问题回复、prompt 编辑；多用户/多租户；远程 DSH（非本机）；OS 沙箱；Android 原生客户端；dsh-Go 源码集成。
- 不改变现有 DSH Web attach；两条视图可以共存。

## 2. DSH 0.2.1-rc.2 实际能力（源码与实测）

检查路径：`~/.npm/_npx/1e7f6d9597241db0/node_modules/@deepseek-ai`（DSH 0.2.1-rc.2；当前桌面进程 `dsh web` 在 `127.0.0.1:3080`，`DSH_HOME` 默认为 `~/.dsh`）。

### 2.1 首页/浏览器认证与 `/connect`

- Web 首页由 `dsh-client-connection` 的 `BrowserAuth` 保护：
  - `GET /?token=<launch-token>`（launch token 来自 `dsh web` 启动输出）→ `303 /`，设置 `dsh-auth-<sha256(authority)>` 的 **v1** 签名 cookie；payload 为 `{version:1, authority, issuedAt, expiresAt}`（毫秒），HMAC-SHA256(32B secret) 覆盖 base64url JSON body。
  - 绑定 `authority`（HTTP 为 `Host`，HTTPS 为 origin）；`Host`/`Origin` 由 `trustedHosts` 与 loopback 校验（`client-connection` 的 browser trust fence）。
  - secret 来自 `$DSH_HOME/.credentials.yaml` 的 `records["client-connection/browser-session"].payload.secret`（0600）；当前 attach adapter 已用它派生 v1 cookie。
- `GET /connect?token=<launch-token>&interactions=answer|none`（`CONNECT_PATH`）：
  - 仅接受启动 launch token；默认 `interactions=none`。
  - 成功：`302 ./api/remote.mux`，设置 **v2** cookie；v2 payload 带一个 `id`，由 `publishPeer(interactions)` 创建 owner `Peer`。
  - `interactions=answer` 才允许 `$events`/`$stream` 交互；`none` 只适合单向/无事件 API 客户端。
  - v2 Peer 在 `admitConnection` 中占用 `ownsSocket`，同一 v2 凭据第二次打开 WebSocket 会得到 `409`；v1 使用共享 `browserPeer`（不记录 `ownsSocket`），可并存多个 WS。**实测**：当前已有桌面 DSH Web 在运行，平台用派生 v1 cookie 同时打开 `/api/remote.mux` 成功。
- 当前 attach 模式没有 launch token，但可从 `.credentials.yaml` 派生 v1；**v1 owner 身份对 `/api` 和 `/api/remote.mux` 足够**（见 2.3/2.4 实测）。`/connect` 主要用于启动时拿到 launch token 的独立 API operator；不是 attach 桥的必需步骤。
- `trusted-host`/`--public-url` 是 Web 入口配置；本机 fast path 是 `Host: 127.0.0.1:3080`、`Origin: http://127.0.0.1:3080`。

### 2.2 Headless profile

`dsh --profile headless --help` 实测选项：

```text
Usage: dsh --profile headless [options] [task...]
  --json              write newline-delimited run events to stdout
  --session-id <id>   adopt the persisted Session with this id; an unknown id is an error
  "-" (task)          read task from stdin
```

`@deepseek-ai/dsh-headless` 的描述明确为 “one-shot direct Agent/Session runner over dsh-base with no Host, HTTP, or browser layer”：它运行一轮任务、采用 `--session-id` 指定的持久 Session、输出最终文本或 NDJSON，然后退出。**它不是常驻服务/远程 API**，不能用于多客户端实时查看；在已有活跃 Session/Agent 时还可能遇到 writer/ownership 冲突。可考虑作为以后“后台单次继续任务”的 CLI fallback，不作为本文的远程客户端基础。

### 2.3 `/api` RPC（unary）

`client-connection` 在 `/api` 挂载共享 Fetch/RPC 通道；`api-gateway` 是 Typert Remote Host dispatcher。实测请求格式：

```http
POST /api/session/list HTTP/1.1
Host: 127.0.0.1:3080
Origin: http://127.0.0.1:3080
Content-Type: application/json
Cookie: dsh-auth-<sha256(authority)>=v1.<body>.<hmac>

{"type":"client-request","rpcId":"1","method":"session/list","payload":{"args":{"_request":{}}}}
```

成功响应（HTTP 200）：

```json
{"type":"server-response","rpcId":"1","result":{"ok":true,"value":{"items":[]}}}
```

业务错误也是 HTTP 200，`result.ok=false`，带 `{code,message,details}`；非 200 是传输/准入失败。`payload.args` 的参数名由每个 Remote 方法的 descriptor 决定；**实测 `session/list` 用 `_request`，而 `session/follow` 流用 `request`**（见 2.4）。不能按统一命名假设。

其他已确认存在、尚未逐一 live-probe 的 Session 接口（源码）：`session/search`、`session/list`、`session/page`、`session/follow`、`session/control`、`session/prompt`、`session/cancel`、`session/selectModel`、`session/projections`、`session/updateQueue` 等；`session/follow`/`session/control` 是流方法，`session/page` 负责历史分页。`session/page` 的 `throughSeq` 来自 `follow`/snapshot 的 cursor；它需要 `address` 与 `beforeSeq`/`maxMessages`/`turnWindow`。

### 2.4 `/api/remote.mux`（流复用 WebSocket）

- exact route：`/api/remote.mux`；`api-gateway` 用 `RemoteStreamMuxServer` 管理逻辑流。
- 实测连接（v1 cookie，`Origin: http://127.0.0.1:3080`）成功；打开 `$events` 后首帧：

```json
{"type":"item","streamId":"s1","value":{"type":"ready","clientId":"...","host":{"home":"~"}}}
```

- 客户端逻辑帧：`{"type":"open","streamId":"<id>","endpoint":"<endpoint>","payload":{"args":...}}`，也支持 `item`/`cancel`/`end`；服务端 `item`/`end`/`error`。流 id 与 endpoint 由平台维护，不应接受客户端任意 endpoint。
- 实测 `session/follow`（v1 cookie）：

```json
{"type":"open","streamId":"f1","endpoint":"session/follow",
 "payload":{"args":{"request":{"address":{"kind":"session","sessionId":"<id>"},
 "maxMessages":2}}}}
```

收到 `type:"item"`，`value.type:"snapshot"`，字段为 `{type,header,cursor,records,hasMore,projections}`；随后是 durable event 增量（本调查只验证 snapshot/首帧，未读取内容用于设计）。这证明 DSH 0.2.1-rc.2 的“消息/事件”通道真实存在，不需要解析 Web UI DOM。
- `$events` 的转发事件 allowlist 来自 `dsh-api-remotes`，包含 `agent-preset/selected`、`approval/request`、`user-questions/request`、`api-session/added/removed/status/error/activity`、`plugin-manager/*`、`schedule/changed` 等（适合后续任务进度/审批，不在第一片实现）。
- 读取 `session/list` 全量返回的观感：即使只读 Session 列表，当前响应也 717 KB；`session/follow` 的 `maxMessages` 可限制快照窗口，历史通过 `session/page` 懒加载。

### 2.5 `dsh-Go` / DSH Remote

- 读取 [dsh-Go architecture](https://github.com/ccch1mneyyy/dsh-Go/blob/main/docs/architecture.md)（社区项目，AGPL-3.0）确认其结构：
  - `packages/dsh_client` 是纯 Dart DSH Web API 客户端：`DshHttpCarrier` 直连 `127.0.0.1` token→cookie（或 SSH 本地转发），`POST /api/session/prompt` 做 unary，`WS /api/remote.mux` 的 `$events` 做事件/转写；`DshClient`/`DshMux`/`ChatTranscript` 等在其上做语义层。
  - `packages/dsh_remote` 是传输层：SSH 本地转发、Relay WS、WebRTC、Noise IK、`RemoteTunnelCarrier`；会话仍由 PC 侧 DSH 执行，手机只同步列表/消息/进度。
  - `runtime/bridge/dsh-go-bridge` 暴露 `/dsh-go/v1/*`（capabilities/inventory/views/invoke/assets/stream/session 删除/插件配置/companion/voice 等），并带 `runtime/patches/*` 补丁；这是 dsh-Go 自己的运行时增强，不是官方 DSH 0.2.1 自带。当前官方包集中未发现独立的 "DSH Remote" 服务器插件；当前 `~/.dsh/profiles/web` 也没有 `dsh-go` bridge。
  - 结论：dsh-Go 对它自己的 App 确实支持“手机续接 PC 会话/任务”，但它是个独立客户端 + 自有 bridge/补丁；不能把它的代码/协议直接当作本平台现成插件。可借鉴其事实：DSH 原生 `/api` + `/api/remote.mux` 足以构建语义客户端，dsh-Go 的 bridge 主要用于插件/伴侣/OS 功能。
- 研究记录：[docs/handoff.md §6.2](../../docs/handoff.md)、[research-report](../../docs/background/research-report.md)。

### 2.6 版本与稳定性

DSH 的 `@deepseek-ai/*` 包提供 `./remote`、`./typert` 等子导出，但 `/api`/Typert 方法并未作为跨版本稳定公共 API 承诺；当前 0.2.1-rc.2 已能通过本机 cookie 使用。实现 POC 必须锁 0.2.1-rc.2，写契约测试，并在 DSH 升级时重新验证 endpoint、参数名、事件/投影形状和 cookie/secret 记录格式。任何依赖 DSH Web 私有内部字段的实现应明确标注。

## 3. 方案对比

| 方案 | 做法 | 优点 | 代价/风险 | 结论 |
|---|---|---|---|---|
| A. 保留 Web UI attach | 当前 `dsh.attach` + iframe | 零新协议；功能最全；已经可用并续接 sessions/tasks | 5.4 MB（空 profile）/实测约 14.4 MB（已有插件 profile）首屏；约 300 MB RSS；手机浏览器加载完整 DSH UI/插件资源 | 保留为完整功能/兜底 |
| B. **平台 server-side 语义桥** | `internal/dshremote` 以 v1/attach cookie 调 DSH `/api` + `/api/remote.mux`；平台剪裁后通过新 WSS capability（如 `dshremote.v1`）提供列表/快照/增量 | 手机只收小 JSON；复用已有 attach/共享 sessions；无新端口；cookie 留服务端；可懒加载；可与 Web UI 并存 | 依赖 DSH 内部 API（锁版本）；需实现语义投影、审批/事件、断线重连、权限策略；读 owner 数据权限大 | **推荐先做 read-only CLI/live POC，再决定 PWA** |
| C. Headless/CLI | 调 `dsh --profile headless --session-id <id>`/NDJSON | 无 HTTP/UI；可后台单次执行 | 一次性退出；无实时多客户端；可能与活跃 Agent/Session 冲突；不能作为“查看/续接 UI” | 仅未来 batch fallback，不作远程 API |
| D. 集成 dsh-Go | 用 dsh-Go 作为 Android App；PC 装其 Remote/bridge | 已有移动语义客户端；会话/任务续接；低带宽 | 独立 App、独立认证/账号、AGPL-3.0、需 dsh-Go bridge/补丁；不接入本平台配对/插件体系 | 不在本切片；仅参考 |

## 4. 推荐第一片（Wave 4 POC）：read-only CLI -> PWA

不从 PWA 全量聊天开始。先证明“平台服务端能安全地以低带宽读取同一 DSH 的 sessions/messages/task status”。

### 4.1 Phase 0：Go 客户端 + CLI POC（不发布）

建议新增（仅 POC 阶段）：

- `internal/dshremote`：Go client，**复用现有 `internal/dsh` attach 的 cookie/authority 能力**（不要复制 secret 解析逻辑；必要时把 v1 cookie 派生封装成包内接口）。
  - `ListSessions(ctx) ([]SessionSummary, error)`：`POST /api/session/list`，`args._request={}`；**在服务端裁剪**为 `{sessionId,title,updatedAt,running,blank,agentAvailable,origin?,parentSessionId?}`；不返回 `projections`、`tokenUsage`、`contextPressure`、`cwd`（POC 先不暴露宿主路径）；默认限 20–50 条，按 `updatedAt` 排序；不把 717 KB 原样下发。
  - `FollowSession(ctx, sessionID, maxMessages)`：`WS /api/remote.mux`；open `session/follow`，参数 `args.request`；读取首帧 `snapshot` 和后续增量；POC 只输出白名单事件/计数，不落盘，不把原始 `projections` 全量传给手机。验证 `session/follow` 的 `request` 参数名与 `maxMessages`。
  - `PageSession`（可选，源码存在但本调查未 live-probe）：用 `throughSeq`/`beforeSeq`/`maxMessages` 做历史懒加载；先完成 `follow` snapshot 再实现 `page`。
  - 先不实现 `prompt`/审批答复/附件。
- `cmd/platform-dshremote-poc`（临时/开发用，不进 release）：读取现有 `[dsh] attach`/`secret_file` 配置，子命令：
  ```text
  platform-dshremote-poc --config ~/.config/platform/config.toml list [--limit 20]
  platform-dshremote-poc --config ~/.config/platform/config.toml follow <sessionId> --max-messages 20
  ```
  stdout 仅输出裁剪后的 JSON；stderr 只记错误码/计数；不打印 cookie/secret/消息内容（follow 内容如需显示，明确仅本机调试并脱敏）。
- 保持 `webapp.v1`/attach 当前行为不变；不新增 listener、不修改 DSH session、不启动 DSH 子进程（复用既有 attach 配置的 DSH）。
- 实测验收目标：
  - list 与当前 DSH Web 的 session 数量/标题/updatedAt 一致（当前 136 条可用作基准；root/subagent 只按需输出）；
  - phone-facing list 目标 **< 30 KB**（对比原始 717 KB），初始 POC 无 DSH Web bundle 下载；
  - follow 能拿到 snapshot 并持续接收增量；`maxMessages` 生效；
  - desktop DSH Web 仍可同时打开；不产生 409/不夺走 session；
  - 日志/输出无 cookie、secret、token、附件内容；无新增公网监听；
  - DSH 进程/内存不因 POC 新增第二个 Web UI 资源负载（RSS 不重复增加一个 300 MB Web 进程）。

### 4.2 Phase 1：PWA 语义视图（POC 成功后）

建议新增平台保留 capability `dshremote.v1`（名称待冻结），通过现有 WSS 设备认证，不引入新端口：

- `sessions.list {limit?,before?}` → 上述 trimmed summaries（可先只读）。
- `sessions.snapshot {sessionId,maxMessages}` → 小窗口消息 + `hasMore`/`cursor`（不返回 DSH projections 全量）。
- `sessions.page {sessionId,beforeSeq,maxMessages}` → 向上懒加载。
- 实时任务进度/事件：优先复用平台现有流/通知机制；**不要在相位 1 直接做高频轮询**。可先把 `api-session/status/activity`、审批/用户问题事件路由到平台 WSS；具体平台流 API 需另立接口设计，不凭本文假定。
- `sessions.prompt`、审批答复、附件上传：后置；需要明确 owner 权限、请求幂等（DSH `requestId`）和错误语义。
- PWA 只做轻量“任务/对话”视图，不嵌入 DSH Web iframe；DSH Web attach 仍保留为完整/兜底。

### 4.3 为什么不让手机直接连 `/api/remote.mux`

- 手机需要持有 DSH owner cookie 或 v1/v2 凭据；与平台设备认证分离，泄露面大。
- 需要手机实现 Typert RPC/流协议、事件投影、session/approval 组合；UI 依赖 DSH 内部契约，版本升级易碎。
- 服务端已持有 attach cookie，可在服务端完成裁剪、重连、审计与权限控制；手机只收稳定的小语义数据。这也是 dsh-Go 的 `dsh_client`/bridge 思路对平台的可迁移部分（代码不复用）。

## 5. 安全与权限

- **认证**：继续使用平台设备配对/WSS；DSH 远程 API 只在 127.0.0.1 由 platformd 调用；不新增 LAN/公网端口；手机不持有 DSH secret/cookie。
- **权限**：当前 attach 的 v1 cookie 是 DSH owner browser peer，绕过 DSH `remoteAccess` 的 non-owner 限制。因此语义桥的可见性完全由平台决定。第一片 read-only 建议与现有 DSH Web attach 一致：已认证配对设备（operator/admin）；但必须明确这是“owner 级只读视图”，不要把 DSH remote 的 per-peer 策略当作已生效。后续若提供 prompt/审批，需平台侧角色/逐 Session 授权与审计。
- **Secret/cookie**：`.credentials.yaml` 只提取 `client-connection/browser-session`；不读取 API key；cookie 只在 platformd 内存/服务端；日志、错误、PWA 布局、URL 均不得出现 secret、v1/v2 cookie、launch token、`dsh-auth-*` 值或原始私有消息内容。
- **授权地址**：只允许配置的 loopback DSH base；不把手机传入的 URL 拼进请求；sessionId 用白名单/长度校验并映射 DSH 地址；不暴露 `cwd`（POC 先省略）。
- **审批/用户问题**：DSH 的 `approval/request`、`user-questions/request` 是 waterfall/交互事件；POC 只读不自动答复。任何自动答复都是高风险，必须显式策略与用户可见性。
- **多客户端**：v1 browserPeer 可与桌面 Web 共存（已实测 WS + `/api`）；POC 不得发送 `session/prompt`、`session/cancel`、`session/create` 等写操作；不要调用 `/connect` 建立新 v2 peer（会创建 operator/占 socket）；不创建第二个 DSH 进程。
- **数据生命周期**：手机端不缓存原始消息/secret；POC 输出需显式脱敏；平台日志可记 sessionId/字节数/错误码，不记消息正文。

## 6. 验收与测试

### Phase 0（CLI POC）验收

- 单元：fake DSH HTTP/WS 验证 `/api` 信封、`args._request` vs `args.request`、`server-response` 成功/业务错误、WS `open/item/end/error`、`$events` ready、v1 cookie authority/Host/Origin；错误 secret/不可达/畸形响应 fail closed，错误信息不含 cookie/path。
- live（本机既有 DSH 0.2.1-rc.2，attach 到当前 3080）：
  1. `session/list` 可列出与 Web UI 一致的 sessions（当前 136 条基准）；裁剪后字节数目标 <30 KB。
  2. `session/follow` snapshot 和增量可读；`maxMessages` 生效；`session/page` 在 live 验证后才纳入 POC。
  3. 桌面 DSH Web 同时可用；无新增 DSH 子进程、无新监听端口、无 409。
  4. 日志/输出无 secret/cookie/消息泄漏。
- 性能记录：CLI 首请求字节、snapshot 字节、idle 期间是否 0 帧、CPU/RSS 与现有 platformd/DSH 增量。不要用 QEMU TCG 的 CPU 时间作为真实性能结论。

### Phase 1（PWA）验收（后续）

- 现有 PWA 设备认证与布局；DSH 消息不进入布局/日志；断开/重连恢复 cursor 与 `hasMore`；session 列表更新事件去重；不出现 5.4 MB DSH Web bundle 请求。
- 以真实桌面 DSH 同时运行验证多客户端；旧 Web UI attach 回归不退化。
- 版本门禁：启动时或 doctor 检测 DSH 版本/协议形状不匹配时给出明确不可用原因（fail closed），不猜测。

## 7. 限制/开放问题

1. DSH endpoint/参数名、投影和事件形状没有稳定跨版本契约；0.2.1-rc.2 锁定 + 升级回归是必需工作。
2. `session/page`、`session/control`、`session/prompt`、审批答复尚未在本次调查中逐一 live-probe；POC 先实现已验证的 `list` + `follow`，其他按需验证。
3. `session/list` 返回全部 sessions 且带 projections（当前 717 KB）；服务端可裁剪，但会失去部分 UI 功能（token 用量/goal 等）；后续可按需引入投影字段或懒加载。
4. 原始 `SessionWireEvent` 到“消息/任务进度”的语义映射需要确定（user/assistant/tool/approval/goal 等）；不要直接把平台 UI 绑定到内部事件名。
5. 实时事件走平台哪种传输（现有 WSS 流/通知 vs 新通道）需另立接口设计；避免在手机端高频轮询。
6. 用户已有 profile 的插件（pet/字体/视频等）是否在语义视图显示由平台决定；第一片完全绕过它们，不显示 DSH 插件 UI。
7. dsh-Go 是 AGPL-3.0 的独立项目；本平台可以参考其公开协议/架构，但不应未经许可复用代码。若未来选择集成 dsh-Go，应作为独立 Android App/授权评估，而非本文 POC。
8. `/connect` v2 的 launch token 当前 attach 模式没有；如未来需要 non-owner/受限 peer，需设计平台如何安全获取 launch token（或由 platformd 启动 DSH 时保存），不能从 `.credentials.yaml` 伪造 v2 operator。

## 8. 参考与已观察命令

- DSH 0.2.1-rc.2 包：`@deepseek-ai/dsh-client-connection`（BrowserAuth / `/api`、`/connect`）、`@deepseek-ai/dsh-api-gateway`（Typert Remote `/api/remote.mux`）、`@deepseek-ai/dsh-api-remote-access`、`@deepseek-ai/dsh-api-remotes`、`@deepseek-ai/dsh-api-session-controller`、`@deepseek-ai/dsh-headless`。
- 关键源码：`client-connection/lib/index.js`（BrowserAuth、authorizeConnect、admit/admitConnection、`/api`、`/connect`）；`api-gateway/lib/index.js`（`REMOTE_STREAM_MUX_PATH`/mux）、`api-gateway/lib/client.node.js`（RPC/流客户端）；`api-session-controller/lib/types/types.d.ts`（SessionList/Page/Follow）。
- 实测命令（cookie 为本地临时派生，不写入版本库/日志）：
  - `POST http://127.0.0.1:3080/api/session/list` with body as 2.3 → 200，717,913 bytes / 136 items。
  - `WS ws://127.0.0.1:3080/api/remote.mux` + `$events` open → ready。
  - `WS .../api/remote.mux` + `session/follow` open (`args.request`) → snapshot。
  - `dsh --profile headless --help` → `--json`, `--session-id`；one-shot。
- 参考：[dsh-Go](https://github.com/ccch1mneyyy/dsh-Go)、[architecture.md](https://github.com/ccch1mneyyy/dsh-Go/blob/main/docs/architecture.md)、[OpenCode Mobile](https://opencode.ai/zh/mobile)、现有 [Web 应用首切片](webapps.md)、[客户端 Webapp View](../client/webapp-view.md)。
