# PWA DSH 语义任务视图（`dshremote.v1`）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 5 C1 已实现（2026-12-20）：`dshremote` renderer/`dshremote.v1`、Shell“任务”入口、只读列表/详情/刷新/重连；无自动轮询/写操作 |
| 范围 | PWA `dshremote` capability client、`dshremote` Renderer、Shell 入口、只读会话/消息 UI、错误/重连与布局 |
| 相关 | [server/dshremote-protocol.md](../server/dshremote-protocol.md)、[webapp-view.md](webapp-view.md)、[shell.md](shell.md)、[plugin-center.md](plugin-center.md) |
| 原则 | 轻量语义 DOM；不加载 DSH Web/iframe；只读首片；无自动轮询；布局只存稳定 ID |

本文定义 `dshremote.v1` 的客户端侧。服务端字段/授权/裁剪以 [dshremote-protocol.md](../server/dshremote-protocol.md) 为准。完整 DSH Web 仍由 `webapp` Renderer 提供，两者可并存；本视图用于低带宽查看任务，不替代完整交互。

## 1. 目标与首片范围

**目标**

- 在已认证的平台 WSS 上发现并打开一个只读“任务”视图：会话列表、运行/更新状态、选中会话的最新消息窗口。
- 不请求应用 origin/DSH Web bundle，不创建 iframe，不持有 DSH cookie/secret；总首开字节远低于 DSH Web（目标：列表 ≤ 30 KiB，snapshot ≤ 64 KiB）。
- 在移动端可用：列表/详情为同 View 内的列表→详情导航，宽屏可并排；无 prompt 输入、无审批按钮、无附件上传。
- 布局只持久化 `renderer:"dshremote"`、稳定 source `dsh`、可选选中 `sessionId`；不存消息正文、cursor、标题、临时列表。

**非目标（C1）**

- 发送/编辑 prompt、取消会话、审批/用户问题答复、附件/图片上传下载、创建/删除/重命名会话。
- 实时事件、`session/follow` 长连接、自动轮询、long-poll、任务状态推送。
- 更早历史分页（`sessions.page`，Phase 1b，等 server live probe 后）；多 DSH 源/多账户；code-server；原生 WebView；离线缓存正文。
- 插件中心管理 UI（DSH managed plugin 仍由现有插件中心管理）。

## 2. 能力客户端

新增 `client/src/capabilities/dshremote/client.ts`，通过 `CapabilityClients.dshremote` 暴露。`dshremote.v1` 是**服务端保留 capability**，不加进 `SUPPORTED_CAPABILITIES`/`hello.capabilities`/`requiredCapabilities`（与 `webapp.v1` 相同）。

```ts
export const DSHREMOTE_CAPABILITY = 'dshremote.v1' as const

interface DshRemoteSession {
  sessionId: string
  title?: string
  updatedAt: number
  running: boolean
  blank: boolean
  agentAvailable: boolean
  formatStatus?: string
  parentSessionId?: string
  origin?: string
}

interface DshRemoteListResult {
  sessions: DshRemoteSession[]
  total: number
  offset: number
  limit: number
  hasMore: boolean
  nextOffset?: number
  generatedAtMs: number
}

type DshRemoteMessageKind = 'user' | 'context' | 'assistant' | 'tool_call' | 'tool_result'

interface DshRemoteMessage {
  kind: DshRemoteMessageKind
  seq?: number
  time?: number
  text?: string
  truncated?: boolean
  toolName?: string
  toolCalls?: string[]
  isError?: boolean
  attachments?: { images: number; files: number }
}

interface DshRemoteSnapshotResult {
  sessionId: string
  cursor: number
  hasMore: boolean
  messages: DshRemoteMessage[]
  omittedRecords?: number
  truncated?: boolean
  generatedAtMs: number
}

class DshRemoteClient {
  list(limit?: number, offset?: number): Promise<DshRemoteListResult>
  snapshot(sessionId: string, maxMessages?: number): Promise<DshRemoteSnapshotResult>
}
```

- `list(limit, offset)` → `sessions.list`；`snapshot` → `sessions.snapshot`。参数只允许数值/ID；不传任意 URL/op。
- 客户端校验：response 是对象；列表 `sessions` 数组、整数 `total/offset/limit`、布尔 `hasMore`、`generatedAtMs` 有限数字；每个 session 必填 `sessionId/title?/updatedAt/running/blank/agentAvailable` 类型正确，拒绝未知的可选字段类型；`nextOffset` 若存在为非负整数。
- snapshot：`sessionId` 匹配请求；`cursor` 非负整数、`hasMore` 布尔、`messages` 数组、`generatedAtMs` 有限；每条 message `kind` 属于白名单，`seq/time` 若存在为有限整数，`text` 字符串且服务器已截断，`toolCalls` 字符串数组，`attachments` 仅非负整数，`isError` 布尔；拒绝未知 kind/字段形态。
- 畸形响应 → 现有 `client.protocol_error`（保留现有错误映射）；服务端 `dshremote.*` 错误原样传播；401/连接错误沿用现有 client/connection 映射。
- 客户端绝不写 localStorage/IndexedDB/console/URL；不缓存 DSH cookie/secret（本来也不会收到）。不调用 `prompt/cancel/control`。
- 仅新增客户端方法；不改变 `WebappClient`。

## 3. Renderer 与布局

- 新增 Renderer id `dshremote`，Renderer capability `dshremote.v1`；布局 schema 接受 `renderer:"dshremote"` 与 `binding.capability:"dshremote.v1"`。
- **绑定**：
  ```ts
  {
    capability: 'dshremote.v1',
    instanceId: 'dsh',        // 稳定 source ID；首片只有 dsh
    target?: 'session-...',   // 可选：选中会话的稳定 sessionId；不是标题/正文/cursor
  }
  ```
  `instanceId` 是 DSH source，不是 sessionId；`target` 只允许服务端 sessionId 字符集（`[A-Za-z0-9._:-]{1,200}`）。布局不存消息、上次刷新时间、cursor、hasMore、标题、运行状态、DSH cookie、DSH URL。
- `target` 在用户选择 session 时可经 `ctx.setViewTarget?.(sessionId)` 更新（稳定性/可恢复）；如果 Shell 未提供该 hook，选择仅保存在内存，重载回到列表。首片不持久化所选 session 的正文/滚动位置。
- 视图挂载：
  1. 若 capability 存在且连接 ready，调用 `list(20, 0)`（只读）。
  2. 若 `binding.target` 非空，校验/在列表查找；找到则请求该 session 的 `snapshot`；找不到/已删除则清空选择并显示“会话不存在”提示（不传旧内容继续显示）。
  3. 无 target 时不自动任意打开会话；显示列表/详情空态，等待用户点击。
- 同一 source 的多个 View 允许（布局/标签），但 Shell 入口默认激活已有 View（§4）；不使用服务端 view/session（无 `webapp.v1` 的 open/close），不创建实例。

## 4. Shell 入口与导航

- 工具栏按钮：`button[data-action="dshremote"]`，文本“任务”；首页快捷动作：`button[data-action="empty-dshremote"]`，文本“任务”。
- 两者默认 `hidden`；仅 `connection.status === 'ready' && connection.capabilities?.includes('dshremote.v1') === true` 时显示。能力消失/连接非 ready 时隐藏；已打开的 View 保留并显示不可用/断线（§6）。
- 点击入口：若布局已有 `dshremote` View，激活其中一个；否则创建本地 View：
  ```ts
  const view = shell.createViewDefinition('dshremote', 'dsh', { title: 'DSH 任务', capability: 'dshremote.v1' })
  await shell.openCreatedView(view, { kind: 'new-tab' }, '打开任务视图失败')
  ```
  （具体 Shell API 名称按现有 `openCreatedView` 模式；不创建服务端实例，不调用 webapp open/close。）
- 与现有入口区分：
  - “应用”→ `webapp` Renderer：完整 DSH Web（可用 prompt/审批，5.4–14.4 MB）。
  - “任务”→ `dshremote` Renderer：只读轻量语义视图。
  - “插件”/“管理”：插件中心/管理页；不在任务视图内复制插件管理功能。
- 无 app chooser：首片 source 固定 `dsh`；后续多 source 才需要列表/选择。
- 任务视图内不放“发送/审批”按钮；显示只读提示；完整的写/交互操作引导到“应用→DSH”。

## 5. UI/交互（实现契约）

采用纯 DOM/textContent + 轻量 CSS，无 iframe、无 DSH JS/CSS/字体/视频。移动优先；宽屏可并排。

```text
.dshremote-root
  header.dshremote-header
    strong "DSH 任务" + read-only badge "只读"
    span.dshremote-refresh-time "上次刷新 ..."
    button[data-action="dshremote-refresh"] "刷新"
  aside.dshremote-sessions
    div.dshremote-list-state (loading/empty/error)
    button.dshremote-session[data-session-id]  (title, running badge, updatedAt, subagent hint)
  section.dshremote-detail
    button[data-action="dshremote-back"] "返回列表" (narrow)
    header: session title + status
    .dshremote-messages (message list)
    .dshremote-older-hint "还有更早记录（当前仅显示最新窗口）" when hasMore
    .dshremote-error[role=alert]
```

- **列表**：初始 `list(20,0)`；每条显示 title（空则“（无标题）”/sessionId 短 ID）、`运行中`/`空闲`、updatedAt（相对/本地时间）、`blank` 提示、`origin==="subagent"` 提示、`agentAvailable=false` 提示。按服务端排序。`hasMore` 时手机可显示“加载更多会话”按钮 `[data-action="dshremote-more-sessions"]`，点击以 `nextOffset/limit` 追加（手动；不是轮询）；首片可选，默认只显示 total/更多提示。
- **详情**：选中行 → `snapshot(sessionId,20)`；标题使用列表标题（内存，不写布局）；显示 cursor/hasMore 不直接暴露给用户（用于“还有更早”提示）；消息按服务端顺序（旧→新）渲染；自动滚到最新一条。滚动容器可滚动。
- **消息**：
  - `user`：标签“用户”；`context`：标签“上下文”；`assistant`：标签“助手”；`tool_call`：标签“工具调用”+ `toolName`；`tool_result`：标签“工具结果”+ `toolName` + 错误标记。
  - `text` 用 `textContent`（`white-space: pre-wrap`），绝不 `innerHTML`/Markdown/自动链接；`truncated` 显示“内容已截断”；`toolCalls` 只显示工具名列表；`attachments` 显示“图片 N / 文件 N”；`isError` 显示错误徽标。
  - 不显示 `seq`/cursor/原始字段；可选显示时间（仅当 `time` 为有限数字）。
- **刷新**：`[data-action="dshremote-refresh"]` 同时 `list(当前 offset? 首片重新 list(20,0))` 与当前选中的 `snapshot`；刷新期间保留旧内容并显示 loading/in-flight，不得让旧内容被误认为刷新后数据；失败显示错误并保留“上次刷新”时间。无周期定时器；无 Websocket/SSE/long-poll。
- **Reconnect**：`ctx.connection.onStatusChange` 非 ready → 显示连接覆盖层/只读内容标记为过期，停止发起新请求；ready 后**一次**重新 list，并对当前 target 做一次 snapshot（若 target 仍存在）；失败显式错误。重连刷新不是轮询。
- **能力消失/服务不可用**：入口隐藏；已打开 View 显示 `.dshremote-error`（“任务视图不可用/DSH 未就绪”），停止后续请求；不删除布局（保留稳定 renderer/binding/target），恢复后新连接/刷新可再用。
- **错误**：`dshremote.unavailable` → 不可用/重试提示；`dshremote.unsupported` → “DSH 版本/接口不兼容”；`dshremote.session_not_found` → 清空选择、回到列表并提示；`dshremote.invalid_request` / `client.protocol_error` → 可读错误（含 code，不含原始消息）；连接错误使用现有断开/重连提示。错误不显示 cookie/secret/原始 DSH 返回。
- **只读提示**：header/详情明确“只读”；不出现输入框、发送按钮、审批按钮；可提供文字提示“发送消息/审批请用 应用 → DSH”。
- 可访问性：按钮为 `button`，列表/详情 use `role=list/listitem` 或语义元素；焦点管理在详情切换/返回；loading `aria-busy`；错误 `role=alert`；不依赖颜色单独传达状态。

## 6. 错误/缓存/布局规则

- 不持久化消息正文、标题（布局）、cursor、hasMore、运行状态、generatedAt、session 列表到 localStorage/IndexedDB；仅当前 renderer 内存。
- 布局只存：`viewId`、`renderer:"dshremote"`、`binding:{capability:"dshremote.v1", instanceId:"dsh", target?:sessionId}`、tab title（固定“DSH 任务”，不写 session 标题）。
- 重新加载 PWA：布局恢复 View → 重新 list；有 target 则校验后 snapshot；无 target 只显示列表。不得从旧内存/旧布局恢复正文或旧 cursor。
- 不把 sessionId 以外的 `parentSessionId`、title 等写入布局；不把 `sessionId` 写 URL/console。
- 不改变 `webapp` Renderer/布局与现有 CSP；没有新 iframe/frame-src/worker。

## 7. Shell/能力门控与能力兼容

- `dshremote.v1` 不在 required capabilities；没有该能力时 P0/P1/当前 PWA 其余功能不变。
- 入口 gating 只看 `connection.capabilities` 的 `dshremote.v1` 与 ready；不依赖 admin/plugin center；不依赖 `webapp.v1`（但服务端通常与 DSH managed plugin 同源；若只有 webapp 无 dshremote，仍只显示“应用”）。
- 插件中心（admin+remote）继续管理 DSH managed plugin；任务视图与插件中心无 UI 耦合；插件禁用/DSH 停止时通过 capability 消失和不可用错误反馈。
- 多个 View 可共享同一 `dsh` source（只读、无服务端 view/session）；刷新各自独立；没有单活动 view 限制（不需要 webapp.v1 的 open/renew/close）。
- 无新服务端 AdminService op；不改变 welcome 其他能力；不改变 DSH Web attach/launch E2E。

## 8. 测试与验收

### 8.1 客户端单元/组件

- `DshRemoteClient`：合法 list/snapshot、排序/字段校验、未知 kind/畸形/越界拒绝、错误码传播、`maxMessages`/limits、无 token/secret。
- Renderer：初始 list（无 target 不 snapshot）；选择 session → snapshot；target 恢复/失效；刷新/重连一次请求；错误/不可用/unsupported/session_not_found；`hasMore` 提示；工具/上下文/截断/附件/错误徽标；无 prompt/审批；无自动 timers（fake timers 断言无周期请求）；unmount/清 timer/listener；token/正文不写布局/localStorage/console/DOM 属性。
- 安全：渲染文本均 textContent；构造含 HTML/脚本的 message/title 不执行；不把用户内容放入 innerHTML。
- Shell/UI：gating 仅 `dshremote.v1`；工具栏/首页入口显隐；打开已有 View/新建；不与 webapp chooser 冲突；admin/operator 均可用（capability 决定）；能力消失隐藏；旧测试 fakes 兼容。
- Layout：接受 renderer/capability/target，只保留稳定 ID；不含消息/标题/cursor。

### 8.2 浏览器/E2E（真实 DSH）

- live attach 现有 DSH（或 launch managed DSH）→ 设备“任务”入口 → 会话列表（非空，含 running 状态）→ 选中会话 → 消息窗口；验证只请求 WSS（无 DSH app origin/iframe/DSH bundle 请求）。
- 用 Playwright 记录请求：`sessions.list`/`sessions.snapshot` 在 WSS 内；首开应用 origin 请求数应为 0；list limit 20/50 结果分别目标 ≤30KiB；snapshot ≤64KiB；空闲 10s 无新 `sessions.*` 请求。
- 手动刷新只发一次 list/snapshot；无自动轮询；重连后一次刷新；错误来自 disabled DSH/unavailable 时可见。
- 桌面 DSH Web 同时打开/运行；无新 DSH 子进程/新端口；现有 14 项 E2E（DSH Web launch、managed toggle、CSP）保持通过。
- 移动视口（412×915）列表/详情/返回/滚动/触摸点击；宽屏并排；软键盘/IME 不涉及（无输入）。
- 安全：App origin 无新增 CSP；文本无 HTML 注入；日志/布局无正文/secret/cookie。

### 8.3 性能目标

| 指标 | 目标 |
|---|---:|
| 语义视图首开（list+snapshot，不含 PWA 自身） | 远小于 5.4 MB；list limit 20 实测基准 5.5 KiB，limit 50 ≤30 KiB |
| snapshot（默认 20 / 最大 50） | ≤64 KiB；单条 text ≤2000 runes |
| 空闲网络 | 无 `sessions.*`/定时器；仅平台 WS 心跳 |
| DSH 资源 | 不新建 DSH 进程；不新增 300 MB Web 进程；DSH 现有进程不变 |
| 服务端响应 | list/snapshot HTTP/WS timeout 15s；服务端原始 list ≤8 MiB 解码上限 |

不是性能基准的结论：QEMU/TCG 下 CPU 时间不代表真实 ARM；性能结论需在真实宿主机/尾网上取。

## 9. 实施顺序与风险

建议顺序：

1. server (`dshremote.Service` + webapp app observer + proxy-backed client + kernel/welcome) 和 fake 测试；`dshremote.v1` list/snapshot 可独立于 PWA 通过 Go 测试跑通。
2. client capability client + layout/renderer + Shell gating；组件测试。
3. 真实 DSH attach/launch live probe：验证 snapshot 字段/文本/工具投影和 list 字节；再 E2E。
4. Phase 1b（可选）：live 验证 `session/page` 后加“更早”；实时/事件另立设计。
5. 若 DSH 0.2.1-rc.2 的 snapshot 消息形状与 §4.2.1 假设不一致，先在本机脱敏 probe 校验，再调整 protocol/client；不把原始内容写日志。

风险：

- DSH 内部 API 不稳定；端到端字段契约需 fixtures + 版本门禁；未知字段不得透传。
- `session/list` 原始 7xx KiB；设备端裁剪依赖服务端正确解析 title projection；若 projections 缺失/变化要显式降级（无标题）而不是报“空会话”。
- 语义视图只读，用户可能误以为可发送；UI/文档必须明确“只读，发送/审批用应用→DSH”。
- 所有配对设备可读 owner DSH 会话；若权限模型收紧需重新设计 per-session/role gating。
- 不提供实时状态；running/updatedAt 可能陈旧直到刷新；不要伪装实时。
