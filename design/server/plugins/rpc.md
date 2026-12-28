# 插件本地 RPC

内核与插件子进程之间通过 Unix domain socket 通信。它是**进程内边界**的本地协议：不经过网络、不暴露给客户端，但采用和客户端协议类似的帧结构，便于两端实现和调试。本文只定义传输、帧、握手与 RPC 约定；Host API 和数据语义见 [host-api.md](host-api.md) 与各能力契约，插件进程生命周期见 [README.md](README.md)。

## 传输

- 内核在服务端私有运行目录为每个插件监听一个 Unix socket；文件权限 `0600`，目录只允许服务端用户访问。
- 子进程通过启动参数/环境拿到 socket 路径，启动后主动连接；P0 一个插件只建立一条本地连接（断线视为插件不可用）。
- 内核校验 peer 凭据（同一 UID/预期子进程）；P0 不做每插件 token/权限系统。
- 传输是可靠有序的字节流；连接断开、写失败、半关闭都按插件崩溃/不健康处理（见 [README.md](README.md)）。

## 帧格式

每条本地消息是一个帧：

```text
+----------------+----------------------+-------------------+
| 4 字节大端 L   | L 字节 UTF-8 JSON 头 | 剩余为二进制 payload |
+----------------+----------------------+-------------------+
```

- 与客户端协议相同的“长度 + JSON 头 + 可选 payload”，但版本和字段独立定义；不要直接复用客户端信封字段。
- 头的上限暂定 64 KiB，payload 上限暂定 1 MiB；`host.stream.write` 的 payload 还必须不超过客户端协议声明的 `limits.maxPayload`（因为会直接成为一个客户端帧），由插件负责切块。
- 头字段未知时忽略；必需字段缺失、长度越界按本地协议错误处理，内核记录错误并按插件故障处理（关闭连接/重启）。

### 头字段

| 字段 | 适用 | 说明 |
|---|---|---|
| `v` | 全部 | 本地协议版本，P0 为 `1` |
| `kind` | 全部 | `hello` / `welcome` / `request` / `result` / `notice` |
| `id` | request / result | 本地请求 ID；请求与结果按它对应，允许并发和乱序完成 |
| `method` | request / notice | 例如 `plugin.request`、`host.stream.open` |
| `params` | request / notice | 方法参数（JSON） |
| `ok` | result | 是否成功 |
| `result` | result | 成功结果（JSON） |
| `error` | result | 失败错误对象；结构与客户端协议错误相同：`{code, message, retryable, details?}` |
| `pluginId` / `version` | hello | 插件身份与版本 |
| `capabilities` | hello | 声明提供的能力 ID 数组，如 `["pty.v1"]` |
| `limits` | welcome | 可选的本地限制（payload 上限等） |

`kind: "notice"` 是单向消息，没有 `id`/结果；只用于内核→插件的流关闭等通知。

## 握手

1. 插件连接 socket 后发送 `hello`：

```json
{"v":1,"kind":"hello","pluginId":"...","version":"...","capabilities":["pty.v1"]}
```

2. 内核校验 `pluginId`、能力与内置配置一致、本地协议版本兼容。通过则回 `welcome`（可带限制）；不通过则记录明确错误、结束连接并终止子进程，插件不进入 ready。
3. 握手完成后，插件建立本地 RPC 读循环并执行 `Init`（期间可调用 `host.*`）；`Init` 成功后必须向内核发送单向 `plugin.ready` notice。内核只有收到该 notice 后才把插件标为 healthy/可路由；`Init` 失败或超时按启动失败处理，不会把半初始化的插件暴露给请求。
4. 就绪后，双方可以同时发起 `request`。内核发起的请求 method 以 `plugin.` 开头（内核→插件）；插件发起的请求 method 以 `host.` 开头（插件→内核）。不允许插件调用未列出的 `host.*` 方法。

## 方法总览

### 内核 → 插件

| `method` | 说明 |
|---|---|
| `plugin.request` | 转发一个客户端能力请求，等待插件结果 |
| `plugin.stream.apply` | 把一条 `client->server` 流的帧交给插件应用；插件成功后内核才向客户端 ack |
| `plugin.ping` | 轻量健康检查 |
| `plugin.shutdown` | 请求插件优雅退出 |
| `plugin.stream.closed`（notice） | 通知插件某条流已被内核关闭/过期，插件应清理该流的本地状态 |

### 插件 → 内核（notice）

| `method` | 说明 |
|---|---|
| `plugin.ready`（notice） | 插件 `Init` 成功后的本地就绪信号；内核收到后才标记插件 healthy/可路由（P1e；旧插件不发送则超时/不健康） |

`plugin.request` 的 `params` 包含原始请求的上下文：`sessionId`、`capability`、`op`、`instanceId?`、`viewId?`、`target?`、`idempotencyKey?`、`params`；请求的二进制 payload（若有）作为帧 payload。插件的 `result` 是能力操作的结果对象；失败时返回 `ok:false` + 能力错误对象。内核负责用客户端原始 `requestId` 包装结果。

`plugin.stream.apply` 的 `params`：`{streamId, seq, mode, content?, digest?}`，payload 为帧数据；插件成功应用后返回 `{}`。内核按流顺序每次交付一个帧（见 [../streams.md](../streams.md)），插件失败则内核不会确认该帧。

`plugin.shutdown`：插件收到后应停止接受新工作、结束/关闭流、释放实例并回复 `{}` 后退出；内核等待超时后发送信号。

### 插件 → 内核（Host API）

| `method` | 说明 |
|---|---|
| `host.session.get` | 获取当前绑定的 Session 信息（P1 只含 `sessionId`；工作区经 `host.workspace.list/get`） |
| `host.workspace.list` / `host.workspace.get` | P1：列出/获取调用插件被授予的工作区（含服务端内部 `root`/`state`/`default`/effective `scopes`） |
| `host.instance.register` | 注册新实例（`capability`, `instanceId`, P1 fs/pty 必填 `workspaceId`） |
| `host.instance.unregister` | 注销实例；内核清理相关流 |
| `host.stream.open` | 创建一条流，返回服务端分配的 `streamId` |
| `host.stream.write` | 向内核提交一条 `server->client` 流的帧，返回分配的 `seq` |

方法的完整参数/结果/错误见 [host-api.md](host-api.md)。Host API 调用也使用 `request`/`result`；权限、边界和错误对象由本文的本地规则描述。

## 并发、顺序与超时

- 本地 RPC 允许**双向并发**：内核在等待 `plugin.request` 结果的同时，必须能接收并处理插件发出的 `host.*` 请求；插件在等待 Host API 结果时也必须能接收新的 `plugin.request`/`plugin.stream.apply`。任何一侧都不能因为等待对端结果而阻塞读取循环。
- 不同请求之间不保证顺序；`host.stream.write` 对同一条流必须按调用顺序生效（插件必须逐帧等待或串行化调用）。内核按接收顺序分配序号/入缓存。
- 插件对 `plugin.stream.apply` 的确认顺序由内核控制（同一流串行）；不同流可以并发。
- 控制类请求有可配置的软超时（P0 暂定 30 秒）；超时返回错误，插件仍可能继续执行。`host.stream.write` 在流缓存满时会延迟返回（背压），**不适用**短超时；流过期/关闭时应返回 `stream.closed` 等明确错误。
- `plugin.stream.apply` 失败时内核不确认该帧并关闭该方向后续交付；apply 超时按插件不健康处理（见 [../streams.md](../streams.md)）。P0 不为 client→server 流提供反向 error 帧，失败由能力后续结果/关联输出流结束体现。
- 请求超时、连接断开或帧格式错误由内核按插件故障处理；不要静默丢弃请求或吞掉错误。

## 错误对象

本地 RPC 的错误对象与客户端协议一致：`{code, message, retryable, details?}`。插件返回给客户端的能力错误（如 `pty.invalid_size`、`fs.not_found`）原样保留；Host API 调用被内核拒绝时，内核返回 `host.*` 调用方可识别的错误（如 `stream.not_found`、`stream.closed`、`stream.wrong_direction`、`instance.not_found`、`permission.denied`）。本地协议本身的问题（坏帧、未知 method）使用 `protocol.*` 前缀并在内核日志中记录。

## 版本与兼容

- 本地协议版本和插件声明一起在握手中协商；主版本不一致就禁用插件，不猜测字段。
- 新字段只能作为可选扩展加入；新方法增加不破坏旧方法。P0 只有首方插件，但仍遵守此规则，避免后续引入第三方时重写。
- 插件声明的能力版本（`pty.v1`）要与内核内置的能力契约版本一致；不符时禁用并提示，与客户端能力版本协商规则一致。
