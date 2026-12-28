# Renderer 契约

Renderer 是平台内置的共享 UI，按能力契约渲染界面并消费流。P0 只有两个内置 Renderer：终端（xterm.js）和文件。Renderer 不是插件母，也不是客户端扩展；它随客户端发布，使用 Shell 注入的接口。

## 职责边界

| Renderer 负责 | Renderer 不负责 |
|---|---|
| 渲染当前能力的 UI、处理本地输入/选择和视图状态 | 建立 WebSocket、管理认证/重连、分配 seq/确认 |
| 按能力契约发请求、打开/消费流、解释 payload（PTY 画面、文件块） | 管理标签页/分屏/焦点（属于 Shell） |
| 应用帧并决定何时认为“已应用”（影响 ack） | 所有权威业务状态；业务状态在服务端实例中 |
| 展示能力/连接错误并给用户可操作选择 | 解析其他能力的数据；绕过协议直接访问服务端 |

## 注入的上下文

Shell 为每个 View 创建 Renderer，并注入 `RendererContext`：

```text
RendererContext {
  viewId: string
  request(capability, op, { instanceId?, target?, params?, payload?, idempotencyKey? })
      -> Promise<{ result, streams }>
  host: ClientHostAPI            // 见 ../host-api.md
  connection: { status, limits, onStatusChange }  // 只读连接状态/限制/事件
  lifecycle: { onVisibilityChange?, ... }
}
```

- `request` 由连接层执行；若结果中含 `streams` 描述，连接层按描述注册流并把句柄放入 `streams`（键名由能力契约定义，如 `output`/`input`/`data`）。Renderer 不直接持有 WebSocket。
- 流句柄（概念接口）：
  - `id`、`direction`、`content`、`state`；
  - `onFrame(handler)`：对 `server->client` 流逐帧回调；handler 应用成功后返回的 Promise 完成才允许连接层 ack。`mode`、payload、`end`、错误由能力 Renderer 按契约解释；
  - `write(payload, {digest?})` / `end()`：对 `client->server` 流写帧/结束，受窗口与未确认缓冲约束（见 [../connection.md](../connection.md)）；payload 上限为 `connection.limits.maxPayload`；
  - `drain()`：等待该流出站方向所有已发送帧（含 `end`）被服务端确认，供上传提交前使用；
  - `onAck(handler)`（可选）：确认进度事件（累计已确认 `seq` 与字节数），用于传输进度显示；
  - `detach()`：卸载/取消时解除流；
  - `onEnded` / `onExpired` 事件：服务端结束/流过期通知。
- 新流由服务端在 result 中自动附着到请求连接，Renderer **不要**对新流再调用 `stream.attach`；服务端保证 result 先于该流首个 frame。流在结果中注册后、`onFrame` 设置前到达的帧由连接层有界排队，设置处理回调后按序交付；Renderer 应尽早注册处理回调，未应用的帧不会被确认。
- `request` 的失败包含服务端 `result.error` 或本地 `client.*` 错误；Renderer 需要区分网络/连接失败与能力业务错误。非幂等操作的结果未知时不要自行重试，等用户确认或按契约查询。
- `viewId` 随请求/流使用，只用于标签/归属；不向服务端要求 View 持久化。

## 生命周期与通用规则

1. **mount**：Shell 创建容器并注入上下文；Renderer 加载布局所需的默认状态并发起初始化请求。失败时进入可显示的错误状态，不静默重试。
2. **ready**：正常交互。输入只在连接 ready 时发送（或明确缓冲）；输出帧按顺序应用。
3. **unmount**：停止事件监听/输入，`detach()` 所有流，取消未完成的本地任务；**不调用任何能力停止操作**（除非用户明确要求“结束终端/取消上传”）。
4. **流过期**：服务端返回 `stream.expired` 后，Renderer 根据能力契约重建流（终端 `attach`，文件下载用 `offset`，上传用 `uploadId`），不得盲目重放未确认输入。
5. **错误**：所有失败要有可见反馈；不吞 `error.code`；不要用无限 spinner 掩盖错误。
6. **状态归属**：滚动、选择、当前目录、草稿、上传任务 UI 等只在 Renderer 内存；刷新后重新建立。

## P0 Renderer

| Renderer | 能力 | 绑定 | 文档 |
|---|---|---|---|
| 终端 | `pty.v1` | 终端 `instanceId` | [terminal.md](terminal.md) |
| 文件 | `fs.v1` | 文件 `instanceId` + 当前路径 | [files.md](files.md) |

## P0 不做

- 动态加载第三方 Renderer、WebView 承载、声明式视图、Client Extension。
- 预览/编辑器专用 Renderer；文件 Renderer 不做文件内容预览（可用能力读写接口留给后续）。
- 让 Renderer 绕过 RendererContext 直接访问网络或本地存储中的凭据。
