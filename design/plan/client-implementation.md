# P0 客户端实现计划（PWA）

| 项目 | 内容 |
|---|---|
| 状态 | 初稿（P0 实现计划工作流，客户端子计划） |
| 日期 | 2026-12-18 |
| 范围 | TypeScript PWA 的模块布局、内部接口、状态机与流程、浏览器适配、客户端自身测试；不含服务端/部署/项目验收 |
| 权威来源 | [顶层架构](../README.md)、[决策 0001](../decisions/0001-p0-baseline.md)、[决策 0002](../decisions/0002-pwa-tls-trust.md)、[协议骨架](../protocol/README.md)、[能力契约](../capabilities/README.md)、[客户端设计](../client/README.md)、[安全设计](../security/README.md) |

本页把 [客户端设计](../client/README.md) 落成可拆分任务的实现计划。能力字段、流内容语义和协议信封不在此重复；已冻结的接口与实现期验证分别见 §7、§8。

## 1. 范围、非目标与设计依据

- **范围**：PWA 壳（视图宿主、标签页/分屏/焦点）、单条 WSS 上的连接/协议层、`pty.v1`/`fs.v1` 两个能力客户端与内置 Renderer、客户端 Host API 的浏览器适配、本地持久化与设备密钥/token 认证、构建与浏览器测试。
- **非目标**：服务端内核/插件、协议字段扩张、客户端扩展运行时/WebView/声明式视图、原生壳、离线业务与离线队列、多页面共享连接、证书固定、自行实现终端模拟协议。P0 不做文件预览/编辑、文件 watch、搜索。
- **依据**：[决策 0001](../decisions/0001-p0-baseline.md) 定客户端为 TypeScript PWA、xterm.js、WebCrypto 设备密钥、短期 token；[决策 0002](../decisions/0002-pwa-tls-trust.md) 定 Tailscale HTTPS 同源入口且不固定证书；[协议骨架](../protocol/README.md) 定帧、请求、流、seq/ack/cursor、重连；[pty 契约](../capabilities/pty/README.md) 与 [fs 契约](../capabilities/fs/README.md) 定能力语义。Renderer 与连接层的边界按 [客户端设计](../client/README.md)、[Renderer 契约](../client/renderers/README.md) 实现，不重新定义。
- **硬约束**：模式与视图管理只归客户端，实例/业务状态归服务端；Renderer 不接触 WebSocket、token 或设备私钥；页面刷新不恢复流游标；非幂等请求不自动重放。

## 2. 模块与目录布局

仓库尚无代码，以下为客户端建议布局（单包，不引入 monorepo；服务端如何嵌入/托管静态资源与部署计划对齐）：

```text
client/
  index.html  package.json  tsconfig.json  vite.config.ts
  src/
    main.ts                    # 组合根：装配连接、Shell、Renderer、Host API
    app/                       # shell/、view-host/、layout-store.ts、ui/（标签页、分屏、状态栏、对话框）
    protocol/                  # envelope.ts、frame-codec.ts、errors.ts、limits.ts（纯类型与编解码）
    transport/                 # connection.ts、request-tracker.ts、stream.ts、heartbeat.ts、reconnect.ts、ws-transport.ts
    capabilities/              # registry.ts、pty/、fs/（薄的能力客户端，不碰 DOM）
    renderers/                 # types.ts、registry.ts、terminal/（xterm.js）、files/（列表/上传/下载）
    host/                      # host-api.ts（接口）、clipboard.ts、files.ts、notify.ts、store.ts
    auth/                      # auth-client.ts、device-key.ts、token-store.ts（内存）
    persistence/               # idb.ts、layout-schema.ts、preferences.ts
  public/                      # manifest.webmanifest、图标、sw.js（可选的最小静态缓存）
  tests/                       # unit/、integration/、e2e/、fixtures/、fake-server/
```

| 模块 | 职责 | 允许依赖 |
|---|---|---|
| `protocol/` | 帧编码/解码、信封与错误类型、`welcome.limits` 类型；不依赖其他模块 | 无 |
| `transport/` | 唯一 WebSocket 持有者：握手/认证、请求-结果关联、流注册表、seq/ack、未确认缓冲、`stream.attach`、心跳与重连 | `protocol/`、`auth/` 的接口 |
| `capabilities/` | 把 `request` 包成 `ptyClient`/`fsClient`；结果中的流描述转为带类型的 `StreamHandle`；能力参数/结果类型照 [pty 操作](../capabilities/pty/operations.md)、[fs 操作](../capabilities/fs/operations.md)，不复制 schema | `transport/` 的 `Connection` 接口、`protocol/` |
| `renderers/` | 终端/文件 UI 与能力交互；按契约解释 payload 并决定何时算“已应用” | `RendererContext`、`HostAPI`；不依赖 transport 内部 |
| `host/` | 剪贴板、文件选择/保存、通知、本地偏好、视图标题的浏览器实现；按接口注入 | 浏览器 Web API、`persistence/` |
| `auth/` | 设备密钥生成/读取、配对、挑战签名、token 获取与内存缓存 | WebCrypto、IndexedDB、认证 HTTPS 端点 |
| `persistence/` | 布局/View 定义 schema 版本、UI 偏好；不存流、屏幕、列表、请求状态 | 浏览器存储 |
| `app/` | Shell/View Host、布局/焦点、组合上述模块、连接状态呈现 | 全部；只有它是组合根 |

依赖方向是 `app → (transport, capabilities, renderers, host, auth, persistence)`；`renderers → (capabilities 接口, HostAPI, RendererContext)`；`transport → protocol`；`host/auth/persistence` 不依赖 `transport`。能力客户端不 import 任何 renderer 或 DOM API，Renderer 不 import `transport/connection.ts` 或认证模块。

**构建选择**：Vite + TypeScript（strict）+ xterm.js（`@xterm/xterm`，`fit` 插件；可选 `unicode11`），P0 不引入 UI 框架和 WebGL 渲染插件，保持包体与调试面最小。单元/集成用 Vitest；浏览器测试用 Playwright；包管理器与锁文件、静态产物路径（供 Go 嵌入或反代）在实现启动时与部署计划冻结。

## 3. 关键接口与类型（示意，不是实现）

```ts
type Unsubscribe = () => void
type ConnectionState = 'disconnected' | 'connecting' | 'authenticating' | 'ready' | 'reconnecting' | 'blocked'
type Direction = 'server->client' | 'client->server'

// 协议字段与 Error 形状不在本页重复；ClientError 的 code 使用 protocol §7 或 client.* 本地码。
interface Connection {
  readonly status: ConnectionState
  readonly sessionId?: string
  readonly limits?: Limits                  // 来自 welcome；五项字段见 §7
  onStatusChange(fn: (s: ConnectionState, err?: ClientError) => void): Unsubscribe
  request(capability: string, op: string, init?: RequestInit): Promise<RequestOutcome> // stream.attach 等平台操作走内部入口
}

interface RequestInit {
  instanceId?: string; target?: string; params?: Record<string, unknown>
  payload?: Uint8Array; idempotencyKey?: string; timeoutMs?: number
}

interface RequestOutcome {
  result: unknown; payload?: Uint8Array
  streams: Record<string, StreamHandle>     // 键名由能力定义；连接层按 result.streams 原样注册
}

interface PendingRequest {                  // 连接内 requestId → 等待者
  requestId: string; capability: string; op: string
  timeout: number; resolve(o: RequestOutcome): void; reject(e: ClientError): void
  idempotencyKey?: string
}

interface StreamHandle {
  readonly id: string; readonly direction: Direction
  readonly content: string; readonly state: 'open' | 'ended' | 'expired' | 'detached'
  onFrame(fn: (f: IncomingFrame) => void | Promise<void>): void   // 应用成功（Promise resolve）后连接层才 ack
  onEnded(fn: (end: EndInfo) => void): void
  onExpired(fn: (e: ClientError) => void): void
  onAck(fn: (ackedSeq: number, confirmedBytes: number) => void): void // 已裁决：确认进度（累计 seq/字节），供进度与 drain
  write(payload: Uint8Array, opts?: { digest?: string }): Promise<void> // 已进入未确认缓冲即 resolve，非“服务端已应用”
  end(): Promise<void>                      // 同样进入缓冲；之后不再写数据
  drain(): Promise<void>                    // 等待该方向含 end 在内的全部帧被 ack；失败时 reject
  detach(): Promise<void>                   // 退订；不停止实例
}
interface IncomingFrame { seq: number; mode: 'delta' | 'snapshot' | 'reset' | 'end'; content: string; payload: Uint8Array; digest?: string; error?: ProtoError }

interface RendererContext {
  viewId: string                            // Shell 分配，RendererContext.request 自动带上
  request(capability: string, op: string, init?: RequestInit): Promise<RequestOutcome>
  host: HostAPI
  connection: Readonly<Pick<Connection, 'status' | 'limits' | 'onStatusChange'>> // 不给 request/socket
  lifecycle: { onVisibilityChange(fn: (visible: boolean) => void): Unsubscribe }
}

interface Renderer {
  readonly id: 'terminal' | 'files'
  mount(container: HTMLElement, ctx: RendererContext, binding: ViewBinding): Promise<void>
  unmount(): Promise<void>
}

interface ViewBinding { capability: 'pty.v1' | 'fs.v1'; instanceId: string; target?: string }
interface ViewDefinition { schemaVersion: 1; viewId: string; renderer: Renderer['id']; binding: ViewBinding; title: string }

interface HostAPI {
  view: { setTitle(viewId: string, title: string): void }
  clipboard: { readText(): Promise<string>; writeText(text: string): Promise<void> }
  files: { pick(opts: { multiple?: boolean; accept?: string }): Promise<File[]>; save(file: { name: string; blob: Blob }): Promise<void> }
  store: LocalStore
  notify?: (n: { title: string; body?: string }) => Promise<void>
}

interface LocalStore {                     // UI 偏好；布局/View 定义另走 schema 化持久化
  get<T>(namespace: string, key: string): Promise<T | undefined>
  set(namespace: string, key: string, value: unknown): Promise<void>
  remove(namespace: string, key: string): Promise<void>
}

interface AuthClient {                      // 只被连接层使用；token 不出 auth 模块
  readDeviceId(): string | undefined
  pair(code: string, deviceName: string): Promise<void>          // 生成不可导出密钥并注册设备
  ensureToken(): Promise<{ token: string; expiresAtMs: number }>  // 挑战→签名→签发；内存缓存
  invalidateToken(): void
  state(): 'unpaired' | 'ready' | 'revoked' | 'error'
}
```

**所有权与并发规则**（`Connection`/`StreamHandle` 的语义，按 [connection.md](../client/connection.md) 实现）：

1. 只有 `transport/connection.ts` 持有 socket、`requestId` 计数、流注册表；`streamId → {owner, handle, direction, state, cursor}`，一条流同一时刻只有一个 owner。流由能力操作结果注册并由服务端自动附着到发起请求的连接；客户端不为新流调用 `stream.attach`，也不提供客户端直接开流的 API。
2. 服务端保证包含流描述的 `result` 先于该流首个 `frame`；客户端收到 result 即注册流与句柄。流注册后、owner 调用 `onFrame` 前到达的帧进入该流的有界预处理器队列；`onFrame` 绑定后按 `seq` 交付。连接层不因未绑定回调而 ack，也不把队列算作已应用；队列超过窗口/保留上限时按流过期处理并通知 owner，不静默丢弃。
3. 同一流一次只交付一个帧：连接层 await handler 的 Promise，成功后才推进 `appliedSeq`、批量发送累计 `ack`（不超过已应用序号）；handler 抛错或 reject 时不 ack，标记流错误并 detach/通知 owner。不同流可并行 apply；同一流严格按 `seq`，`reset`/`snapshot` 先于其后帧生效，低于期望序号的重复帧忽略且不回退 ack。
4. `end` 帧仍经过同一 apply/ack 路径，ack 后才触发 `onEnded`；带 `error` 的 end 原样交给 owner。`onExpired` 与 `onEnded` 互斥到达一次，之后 handle 不可写。
5. `client->server` 流由连接层分配 `seq`（从 1 起），发送后保留在未确认缓冲；缓冲字节数受 `limits.streamWindow` 约束，窗口满时 `write`/`end` 等待 ack 释放，不丢未确认帧。`write` 只表示已入缓冲；`drain` 等待全部确认；`end` 也保留到 ack。收到 ack 时只释放 `≤ ackedSeq` 的缓冲，`drain` 的等待者被唤醒。
6. 重连时 `stream.attach` 的 `fromSeq` 是权威起点：server→client 从 `fromSeq` 接收补发，低于本地期望的重复帧忽略；client→server 从缓冲区重发 `seq ≥ fromSeq`（沿用原序号）。若 `fromSeq` 超出本地可能范围或流返回 `stream.expired`/`stream.not_found`，丢弃缓冲并通知 owner，绝不把旧未确认数据发到新流。连接层不自动重放请求。

## 4. 状态机与流程顺序

**连接/重连/鉴权**（状态与错误呈现见 [connection.md](../client/connection.md)、[传输认证](../security/transport.md)）：

1. 启动时读本地布局与设备记录：无密钥/无 `deviceId` → 配对界面；有记录 → 先 `ensureToken`（内存 token 仍在有效期则复用，过期则挑战→签名→签发），再建 WSS，进入 `connecting`。配对码来自 CLI 入口 URL 的 fragment `#pair=…`（读取后立即 `history.replaceState` 清除，不进入查询串/日志），也可手工输入。认证 API 用已冻结的 `POST /api/pair`、`/api/auth/challenge`、`/api/auth/token`，错误体为 `{error:{code,message,retryable?,details?}}`；客户端按 `error.code` 处理（`auth.rate_limited` 退避、`auth.expired` 重新申请挑战、`auth.failed`/`auth.revoked`/`auth.invalid_request` 停止并提示）。
2. `connecting` 只使用同源 HTTPS 上的 WSS（`/ws`，由 `location` 推导，见 §5）；TLS/入口错误进入 `blocked`（`client.tls`），不降级明文、不静默重试。打开后进入 `authenticating`，发 `hello`（`auth:{deviceId,token}`，带支持的 `capabilities`）；`welcome` 后校验协议版本、`sessionId`、能力与 `limits`。版本/必要能力不符即报明确错误，不假装可用。
3. 断线进入 `reconnecting`：退避约 0.5 s 起倍增、上限 30 s、带抖动；`online` 或页面恢复可见立即尝试一次。重连前若 token 已过期/将过期则先刷新；握手失败按 Close code 处理：`4408`（`auth.expired`，含服务端重启后未知 token）刷新 token 后重试 **一次**，仍失败停止；`4429`（`auth.rate_limited`）按退避后重试；`4401`/`4403`/`4400`/`4426`/`1008` 停止并提示（重新配对/设备已撤销/协议或客户端错误/升级/检查入口源）；token 在连接存续期内到期不主动断开。签名失败/第二次认证失败同样停止，绝不进入无限循环。
4. 认证成功后先恢复流，再允许普通请求：对内存中仍 active 的流逐个发 `platform.v1/stream.attach {streamId, cursor}`（绕过普通请求的状态门控）；server→client 用已应用序号作 `cursor`（服务器校验超出窗口返回 `stream.expired`），client→server 的 `fromSeq` 完全由服务端 `appliedSeq` 决定、本地游标不用于回退。同一流的新附着替换旧连接。全部 attach 尝试完成后置 `ready`，再把本轮的 `stream.expired`/`stream.not_found`/`sessionId` 变化通知交给 Shell/Renderer。恢复期间 Shell 显示“恢复中”，Renderer 尚未收到通知；旧连接上的 pending 请求已按 `client.connection_lost` 失败。若 `sessionId` 变化或 `capabilities`/`limits` 变化，按新握手更新，旧流状态全部丢弃并通知 Shell。
5. 请求丢失：disconnect 时所有 pending 立即失败，`details.outcome = "unknown"`；本地 30 s 软超时以 `client.timeout` 失败，同样不表示未执行。只读请求可由调用方显式重试；`pty.create`、`stop`、`rename`、`remove`、`upload`、`uploadCommit` 等不在连接层自动重放。结果未知的非幂等操作进入 UI 的“结果未知”状态，让用户查询（如 `pty.list`）或确认后再试。

**Shell 启动与 View 恢复**：

1. 读本地布局（[shell.md](../client/shell.md)）：schema 版本不符或数据损坏则丢弃并提示，不影响服务端；布局/View 定义带 `schemaVersion`，不保存 `streamId`/`cursor`/屏幕/列表/请求状态。
2. 先渲染本地布局与 View 占位（loading/未连接），不假装数据还在；连接 ready 后终端 View 用保存的 `instanceId` 重新 `pty.attach`，文件 View 先 `fs.instances` 解析默认实例再按保存路径 `fs.list`。`instance.not_found`/`instance.stopped` 标为已结束/失效，提供关闭或由用户新建；不自动 `create`。

**打开终端**（流程按 [shell.md](../client/shell.md)、[pty 生命周期](../capabilities/pty/lifecycle.md)）：

1. “新建终端”：Shell 生成 `viewId`，先建本地 View（loading），用默认尺寸/`cwd=""` 发 `pty.create`；成功后用返回的 `instanceId` 挂载 Terminal Renderer，发 `pty.attach`（带当前 `cols`/`rows` 与 `viewId`），拿到 `output`/`input` 后**立即**注册 `onFrame`/`onEnded` 并绑定输入；这两条是服务端自动附着的新流，不再调用 `stream.attach`。输出首帧 `reset` 清屏后处理队列；随后 fit 并发送 `resize`（去抖、仅合法 1–1000）。
2. `create` 失败：View 标错，可重试或关闭，不留假实例。`create` 在 P0 不支持幂等；结果未知（超时/断线）时不自动重试，提示用户通过 `pty.list` 查找可能已创建的实例，再决定 attach 或新建。
3. `attach` 返回 `instance.stopped`/`not_found`：按“终端已结束”处理；不要自动 `stop`/`create`。输出 `end`：按 [终端 Renderer](../client/renderers/terminal.md) 先写退出信息再 ack，然后进入 ended、停止输入并 detach 输入流。`end` 带 `error`（如 `pty.io`）显示错误并结束。
4. 流恢复：连接层透明地 `stream.attach` 成功时，若 `fromSeq` 连续则终端保留屏幕继续追加；若失败/过期，Renderer 由 `onExpired` 触发，先 detach 另一条流，再 `pty.attach` 重建整对并接受新 `reset`（旧画面丢失，**PTY 继续运行**），期间显示“正在恢复终端”并禁止输入；若 `pty.attach` 报实例已结束，转入结束状态。input/output 任一方向过期都按此处理（P0 无单方向重建）。
5. “结束终端”只由 Shell 菜单/确认触发：确认文案需说明会结束该实例上的所有 View（本机及其他设备）；发 `pty.stop`（幂等）；结果未知时用 `pty.list` 对账，不自动重复。关闭 Tab 只 `detach` 两个流并销毁 xterm，不调用 `stop`。
6. 卸载顺序：停止输入与 ResizeObserver/定时器 → Renderer `unmount` detach 流 → 丢本地状态 → 更新布局。连接未 ready 时 detach 只做本地清理，服务端按流的保留期回收，不把 detach 当作必须补发的请求。

**文件流程**（按 [文件 Renderer](../client/renderers/files.md)、[fs 流](../capabilities/fs/streams.md)）：

1. 打开文件 View：取默认文件实例（每连接缓存一次；重连/页面刷新重新 `fs.instances`），创建本地 View，按当前路径 `fs.list` 第一页；导航/刷新时用每 View 的请求代次丢弃过期响应，避免慢响应覆盖新路径。列表游标只在本 View 内存；操作后刷新受影响目录。
2. 上传：`files.pick` 选文件，目标 = 当前目录 + 名称；先以 `overwrite=false` 调 `upload`，`fs.exists` 时让用户选择覆盖（`overwrite=true` 重试）或改名。拿到 `uploadId`/`offset` 后从 `offset` 切块读 `File.slice()`，每块 ≤ `limits.maxPayload`，带帧 `digest`，`write` 遵守窗口；进度用 `onAck` 的累计已确认 seq/字节。全部发完 `end()`，等 `drain()` 确认（含 end）后再 `uploadCommit`；`uploadCommit` 幂等，超时/断线后可显式重试。错误按 fs 错误码处理：`size_mismatch` 可恢复后重试；`hash_mismatch` 重传；`upload_not_found` 重新开始。
3. 上传取消/失败恢复：取消时停止读取，`detach` 上传流并 `uploadCancel`；不能连接时只做本地清理并明确告知服务端临时文件待保留期回收。`stream.expired` 或断线后先 `upload` 带 `uploadId` 取新流和当前 `offset` 续传；不得把旧缓冲发到新流。关闭 View/刷新时若有活动上传先确认，刷新后任务不恢复。
4. 下载：`download {path, offset}` 得到 `size`/`mtimeMs` 和 `data` 流；逐帧校验 `digest`，追加到本地块缓冲（P0 内存 Blob 组装），**保存/校验成功后**才让 `onFrame` resolve 以触发 ack；`end` 后核对接收总字节数 = `size - offset`，再 `files.save`。`end` 带错误或校验失败则显示错误并丢弃损坏缓冲。断线保留期内透明续接；过期后用已收字节数作为新 `offset` 重新 `download`，若新 `size`/`mtimeMs` 与此前不一致，提示文件已变化并由用户选择重下。取消只 `detach` 并丢缓冲；页面刷新丢弃未保存部分，从 0 开始。
5. 页面重载：连接从零建立、流全部失效；Shell 按保存的布局重建 View，终端重新 `attach`（接受 `reset`），文件重新 `instances`/`list`；不得用旧游标续接。
6. 卸载 View：停止本地输入/轮询，取消未完成任务并 detach 相关流；不停止终端/文件实例。文件 View 当前路径、选择、滚动和上传任务只在内存（路径可由 View 定义持久化）。

## 5. PWA 运行时（与 [pwa.md](../client/pwa.md)、[sandbox.md](../security/sandbox.md) 一致）

- **同源 HTTPS**：PWA 静态资源、认证端点与 WSS 由同一个 Tailscale HTTPS 源提供（[决策 0002](../decisions/0002-pwa-tls-trust.md)、[网络](../security/network.md)）；客户端用相对路径取静态资源、用 `location` 推导同源 WSS，不硬编码主机、不跨域、不加载 CDN/第三方脚本。入口不是 HTTPS 或 TLS 不受信任时明确报错，不降级。
- **设备密钥与 token**：首次配对在 WebCrypto 生成 ECDSA P-256 密钥对，私钥 `extractable:false` 存入 IndexedDB，设备 ID 与密钥同源保存；公钥仅导出 JWK 交服务端注册。挑战签名只经 auth 层；token 仅存内存（刷新即用设备密钥重新换取），不写 localStorage/sessionStorage/URL/日志，不交给 Renderer/Host API。签名/编码细节见 §7；密钥丢失或存储被清理时清理 `deviceId` 并进入重新配对；入口源变化后旧源密钥不可读，同样按新设备重新配对。
- **CSP 与注入防护**：部署/服务端设置严格 CSP（默认、脚本、连接、worker 等均只允许自身；禁止 `eval` 与第三方来源）；实现期在 Android Chrome 实测 xterm.js 对 `style-src` 与同源 WSS `connect-src` 的兼容性并冻结最小策略（必要时对受控 `style-src` 放宽并记录原因，属实现期验证）。文件名、路径、错误 `message`、终端标题一律按文本渲染，不用 `innerHTML` 插入服务端字符串；不动态加载代码。
- **xterm.js/输入**：`onData` 按 UTF-8 编码走输入流；IME 组合交给 xterm，只发最终字节；粘贴走 xterm 输入路径并切块遵守窗口；复制用 Host API 剪贴板（需手势，失败提示）；保留可见的复制/粘贴按钮兜底被浏览器拦截的快捷键。屏幕/滚动/选区仅内存；尺寸用 ResizeObserver + fit，去抖后 `resize`。终端输出不本地预测回显。
- **文件选择与保存**：上传用 `<input type="file">`/File API，按块 `slice`，不一次读入内存；下载用内存 Blob 组装后经临时链接触发浏览器保存，接受大文件占内存、不能流式落盘的限制；P0 不依赖 File System Access/OPFS。
- **后台与心跳**：前台按 `welcome.limits` 做 ping/pong，超时视为连接失效并重连；页面不可见时浏览器会节流定时器甚至冻结，不把节流误判为断线；`visibilitychange` 恢复可见或 `online` 时立即检查 socket/最近活动并尝试重连。保持已打开 View 仍 mounted 并消费输出（[shell.md](../client/shell.md)）；若后台 xterm 写入回调延迟导致窗口/保留期溢出，接受按流过期重建，不假装终端仍在原画面。
- **本地持久化**：IndexedDB 存设备密钥与设备记录；localStorage/IndexedDB 存布局/View 定义与 UI 偏好，均带 schema 版本、读取失败回退默认值；不存 token、流游标、屏幕、文件内容或服务端业务状态。可选 Service Worker 只预缓存静态资源并处理版本更新，不缓存业务数据/凭据/认证响应，不提供离线写入或后台同步。

## 6. 客户端自身测试策略

测试计划/验收口径见另一页；本节只列客户端需要的测试类别与手段。

- **单元（Node/Vitest，无浏览器）**：帧编解码与长度边界/坏头（含 `maxHeader`/`maxPayload` 拒绝）；信封必需字段/未知 `kind`；错误映射；请求关联（乱序结果、未知/重复 `requestId`、超时、断线时 pending 失败与 outcome=unknown）；连接状态机与退避（假时钟）；认证 API 错误体与握手 Close code 映射；挑战签名输入（`platform-auth-v1`+`0x00`+nonce）、P1363/base64url 编解码（与 Go 端交叉验证向量）；心跳；流注册/预处理器队列；seq 去重/乱序/缺口；累计 ack、`onAck` 进度与绝不确认未应用帧；`write` 窗口/credit、`drain`、end/重发；路径拼接与单段名校验；布局 schema 迁移/损坏回退；工具函数。纯类型层不依赖 DOM。
- **集成（真实浏览器 + 假服务端）**：仓库内 `tests/fake-server/` 用同一帧编解码器起 Node WSS（仅测试环境），Token/Origin 校验放宽或模拟；用 Playwright 页面连接，注入故障：断线、`stream.attach` 返回过期、重复/乱序/缺口帧、结束帧丢失、窗口不推进、认证过期/撤销、握手 Close code（4400/4401/4403/4408/4426/4429/1008）、HTTP 错误体、服务端重启（`sessionId` 不变但流全失效）。验证重连顺序、pending 清理、流重建、不自动重放，以及新流 `result` 先于首个 `frame`、客户端不为新流调用 `stream.attach`。
- **集成（真实 Go 服务端）**：配对→终端 create/attach/输入/输出/resize/退出/stop、文件 list/上传/下载/重命名/删除/冲突、多 View、网络切换重放（浏览器 offline/online、丢包代理）、页面刷新恢复。假服务端用于确定性故障，真实服务端用于契约一致性，两者都不能少。
- **浏览器 E2E（Playwright Chromium，桌面调试 + Android 尺寸/触控模拟）**：配对码输入/入口 URL fragment（读取后地址栏已清除）；设备密钥不可导出（`exportKey` 被拒）且刷新后仍可签名；token 不在存储/URL；关闭码驱动的刷新 token/停止/升级提示；CSP 下无第三方请求、无控制台报错；终端输出/退出/标题、文件选择/Blob 保存（用下载事件断言）、上传/下载 `onAck` 进度；刷新后只恢复布局并按规则重建 View；关闭 View 不触发 `stop`；服务端重启后显示失效而非假存活。
- **Android Chrome 实机（自动化辅助 + 手工清单）**：中文 IME 组合与提交、软键盘/蓝牙键盘、复制粘贴权限被拒、文件选择器、Blob 下载、切后台/锁屏/回前台、Wi-Fi 切换与 Tailscale 重连、多标签页行为。能用 adb/Chrome DevTools 自动化的部分纳入 CI 可选任务，其余写成可复跑清单并记录环境（与测试计划对接）。
- **非功能冒烟（非验收）**：高 RTT/低速模拟下输入延迟、终端流控、内存（未确认缓冲 + 预处理器队列上限）、大文件分块不一次性占满内存；结果交测试计划做正式测量。

## 7. 依赖/交接（已冻结接口）

以下接口/语义已由[主会话裁决](README.md)冻结；客户端按此实现，不再列为待确认。

- **认证与入口**：[配对](../security/pairing.md)/[传输认证](../security/transport.md) 已冻结 `POST /api/pair`、`POST /api/auth/challenge`、`POST /api/auth/token` 与 WSS `/ws`，PWA 静态资源在 `/`，全部同源 HTTPS；非 2xx 统一 `{error:{code,message,retryable?,details?}}`，错误码 `auth.failed`/`auth.expired`/`auth.revoked`/`auth.rate_limited`/`auth.invalid_request`。配对码 5 分钟、nonce 32 字节/2 分钟、token 256 位/1 小时；签名输入为 `ASCII("platform-auth-v1") || 0x00 || nonceBytes`，算法 ECDSA P-256/SHA-256，签名为 WebCrypto P1363（r‖s 64 字节）base64url 无填充，不做 DER 转换，公钥为 JWK（x/y 为 base64url 无填充）；`hello.auth` 为 `{deviceId, token}`。入口 URL 使用 `https://<node>.<tailnet>.ts.net/#pair=<code>`，读取后立即 `history.replaceState` 清除；不得进入查询串/日志。
- **握手失败信号**：[协议骨架](../protocol/README.md) 已冻结 Close code：`4400 protocol.bad_frame`、`4401 auth.failed`、`4403 auth.revoked`、`4408 auth.expired`、`4426 protocol.version_mismatch`、`4429 auth.rate_limited`、`1008 permission.denied`；reason 为错误码，客户端按 §4 刷新 token 一次/退避/停止/升级。
- **流与句柄**：`welcome.limits` 五项为 `maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`（30000）、`heartbeatTimeoutMs`（10000）；`result.streams` 新流由服务端自动附着到发起连接，服务端保证 result 先于该流首个 frame，客户端不为新流调用 `stream.attach`，用有界预处理器队列（§3 规则 1/2）。`onAck`/ackedSeq/confirmedBytes 已确认；`write`/`end` resolve 仅表示入缓冲，`drain` 等全部确认；apply 失败不 ack。重连 `stream.attach`：server→client 用已应用 cursor（越界/校验失败 `stream.expired`），client→server 的 `fromSeq` 由服务端 `appliedSeq` 决定、cursor 不用于回退，新附着替换旧连接。每输出流保留 1 MiB（默认每实例一个视图时约等于每实例 1 MiB，多视图各流独立）。
- **能力与幂等**：终端 input/output 成对流，任一方向过期即 detach 另一条并重新 `pty.attach` 整对（P0 无单方向重建）；`pty.create` 在 P0 不支持幂等，结果未知不自动重试，用 `pty.list` 对账。P0 不为 client→server 流加反向 error 帧，客户端通过能力后续结果、相关输出流 `end` 或重新 attach 的 `stream.expired` 感知。
- **身份、撤销与入口源**：设备撤销保留记录并写 `revokedAtMs`（客户端得到 `auth.revoked`，需重新配对）；P0 不生成服务端长期身份密钥/不输出公钥指纹，PWA 只信任 Tailscale HTTPS；`*.ts.net` 主机名或入口源变化会更换 IndexedDB 源，设备密钥不可迁移，需撤销旧设备并重新配对。
- **服务端实现**：按 [server-implementation.md](server-implementation.md) 落实上述接口（同源静态 `/`、`/ws`、`Origin` 校验、Close code、result→frame 顺序、limits 字段、attach 语义）；客户端没有其他服务端专属接口要求。
- **测试计划与部署**：客户端 §6 的假服务端/帧夹具/故障注入与 [test-plan.md](test-plan.md) 共享；真实 Go 服务端启动方式、Android 实机资源与配对码获取方式由测试计划约定，客户端不另造验收口径。[deployment.md](deployment.md) 负责固定 `*.ts.net` 主机名、Tailscale HTTPS 同源反代、CSP 头、静态资源缓存/Service Worker 更新与回环端口。

## 8. 已裁决项与仍待实现期验证

### 8.1 已裁决（不再作为待确认）

前版 §8 的待确认项已由[主会话裁决](README.md)统一：流注册（新流自动附着、result 先于首帧、客户端不调用 `stream.attach`）、流句柄确认进度（`onAck`/ackedSeq/confirmedBytes）、重连 `stream.attach` 游标语义（server→client 已应用、client→server 由 `appliedSeq` 决定）、终端成对流过期重建、认证端点/错误体/签名编码/Close code（§7）、配对码 URL fragment（§4）、Tailscale 源变化重新配对、`pty.create` 非幂等按 `pty.list` 对账，均已按 §3/§4/§7 的冻结接口实现；CSP/xterm 兼容性与后台节流不再作为设计冲突，转为 §8.2 的实现期验证。`welcome` 前失败、limits 字段、1 MiB 保留、设备撤销记录留存与 P0 不生成服务端长期身份密钥见 §7。本页不再提出修改架构/协议的建议。

### 8.2 仍待实现期验证（不阻塞设计）

- **CSP 与 xterm.js/同源 WSS**：在 Android Chrome 实测并冻结最小策略（外部样式、无 eval，`style-src` 是否需受控放宽，`connect-src 'self'` 对同源 WSS 的匹配）；CSP 由服务端/部署注入，客户端不运行时拼接。
- **后台节流与终端 ack**：Android Chrome 切后台/锁屏后 xterm 写入完成回调可能被节流；确认此时仍以 apply 成功后再 ack，窗口/保留期溢出时回前台按流过期与 `reset` 流程恢复，不把节流误判为断线、不引入脱离渲染的“假 ack”。
- **Android 实机与自动化**：中文 IME/软键盘/蓝牙键盘、剪贴板权限、文件选择器、Blob 下载、Wi-Fi 切换与 Tailscale 重连；adb/Chrome DevTools/CDP 能自动化的部分进 CI 可选任务，其余形成可复跑手工清单并记录环境，与 [test-plan.md](test-plan.md) 对齐。
- **大文件与 Service Worker**：Blob 组装的内存上限在目标设备实测；可选 Service Worker 只缓存静态资源，其版本更新行为在部署环境验证，不改变 P0 不做离线业务的边界。
