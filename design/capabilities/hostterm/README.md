# hostterm.v1 主机会话能力（可选，默认关闭）

| 项目 | 内容 |
|---|---|
| 状态 | P1 可选能力契约（方向已确认，2026-12-19） |
| 日期 | 2026-12-19 |
| 提供者 | 可选适配器插件（建议插件 ID `hostterm`，独立子进程；默认禁用） |
| 相关文档 | [能力通用约定](../README.md)、[pty.v1](../pty/README.md)、[决策 0004](../../decisions/0004-terminal-sessions-and-snapshots.md)、[终端 Renderer](../../client/renderers/terminal.md) |

`hostterm.v1` 让客户端发现并附着**当前 Ubuntu 用户已经打开的 tmux / GNU screen 会话**。它不创建、不停止会话，也不拥有主机会话的生命周期；关闭平台 View 只解除本平台创建的附着。**本能力不能发现或接管普通 GNOME Terminal、任意已有 bash/SSH 会话**：这些终端没有读取屏幕和接管输入的标准 API；仅 `tmux`/`screen` 中主动运行的会话可以协作式附着。

## 适用边界

- 只允许同一 UID 的用户会话，仅访问用户自己的 tmux/screen socket/会话；不得读取 root 或其他用户的会话，不接受客户端传入的 socket 路径、命令或环境变量。
- 适配器支持 tmux（优先，优先使用其结构化列表/格式查询）与 GNU screen（兼容回退，文本列表与多客户端附着）；不要求两者都安装。若没有任何可用适配器，服务端不得在 `welcome` 中宣告 `hostterm.v1`。
- 默认禁用，必须由服务端配置显式启用并按来源（tmux/screen）白名单放行。未启用时能力不宣告；已宣告但运行时适配器不可用时，操作返回 `hostterm.unavailable`。启用的具体配置键由 P1 配置/部署设计定义，不在本契约中规定。
- 不提供创建、停止、杀死主机会话的操作；`hostterm.v1` 没有 `stop`/`kill`。`detach` 只解除平台 View 的附着，tmux/screen 会话及其中的程序继续存在，由用户在主机会话中管理。
- 不提供主机屏幕快照；附着后的屏幕重绘由 tmux/screen 客户端完成。不支持 `restore` 参数，平台不改写主机会话的历史。

## 对象模型

| 对象 | 含义 | 归属 |
|---|---|---|
| 主机会话 | 用户 tmux/screen 中实际存在的 session | 用户及其 mux 进程，不由平台拥有 |
| 实例引用 | `hostterm.v1/list` 返回的不透明 `instanceId`，指向一个当前可发现的主机会话 | 本能力/插件；随会话发现与消失变化 |
| 附着 `attachment` | 一次 `attach` 在一个 View 上创建的独立 mux 客户端 PTY 及一对流 | 本插件与内核；有生命周期但无 stop/kill 语义 |
| 输出/输入流 | 该附着 PTY 的终端字节流 | 平台流管理器（序号/确认/保留） |

- `instanceId` 只在同一 Session、同一插件生命周期内稳定；插件/服务重启后客户端应重新 `list`。不要从 `instanceId` 推断 tmux/screen 名称或 PID。
- 每个 View 的 `attach` 都是独立附着，获得自己的 `attachmentId`、mux 客户端 PTY 和输入/输出流。多个 View 可以附着同一主机会话；各自关闭/断开互不影响，显示布局与尺寸由对应的 mux 客户端/会话后端决定。
- 平台不把主机会话写进 `pty.v1/list`，也不把它当作 workspace 内的实例。主机会话可在任意主机 cwd 中运行。

## 操作

能力 ID 为 `hostterm.v1`。实例相关操作的 `instanceId` 放在请求信封中；参数在 `params`，结果在 `result`。流句柄、序号/确认与流控按平台协议通用规则。

### `list`

**params**：无。

**result**

```json
{"sessions":[
  {
    "instanceId":"ht-...",
    "source":"tmux",
    "name":"work",
    "cwd":"~/project",
    "cols":120,
    "rows":36,
    "createdAtMs":1766000000000,
    "attachedClients":1
  }
]}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `instanceId` | string | 是 | 不透明实例引用 |
| `source` | string | 是 | `"tmux"` 或 `"screen"` |
| `name` | string | 是 | 会话显示名，来自 mux；是不可信文本，客户端按文本显示 |
| `cwd` | string | 否 | 会话当前/初始路径，若后端可取得；是主机路径元数据，不得当作 workspace 相对路径 |
| `cols` / `rows` | int | 是 | 当前/最近尺寸，范围同终端行列限制（1–1000）；无法取得时由适配器返回有效保守值 |
| `createdAtMs` | int | 否 | mux 报告的创建时间（Unix ms） |
| `attachedClients` | int | 否 | mux 报告的当前客户端数；不保证包含本平台即将 attach 的客户端 |

- 按 `source`、`createdAtMs`（缺失排后）、`instanceId` 稳定排序返回；不返回无权限或非同一 UID 的会话。
- 多次 `list` 可能反映即时变化：会话可能在列出后消失、被重命名或改变 cwd/尺寸；附着时以 `hostterm.session_not_found` 为最终判断。
- 只做发现，不改变宿主会话（不得为 list 而 attach 或发送输入）。
- **错误**：`hostterm.unavailable`（无可用适配器/工具、用户 socket 不可访问或无法完成枚举；可重试），以及平台通用错误。

### `attach`

**信封**：`instanceId` 必填；`viewId` 可选（不透明标签）。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `cols` | int | 否 | 客户端终端初始列数，1–1000；默认取会话当前尺寸或适配器默认值 |
| `rows` | int | 否 | 客户端终端初始行数，1–1000 |

**result**

```json
{
  "cols":120,
  "rows":36,
  "attachmentId":"ha-...",
  "streams":{
    "output":{"streamId":"st-out...","direction":"server->client","content":"hostterm.output","ack":"cumulative"},
    "input":{"streamId":"st-in...","direction":"client->server","content":"hostterm.input","ack":"cumulative"}
  }
}
```

- 服务端为本次附着创建**新的** mux 客户端 PTY（或等价的独立 PTY 适配层），并绑定一对新流；`attachmentId` 是不透明的附着句柄，用于 `resize`/`detach`，只在本次附着生命周期有效。
- 输出流首帧固定是 `mode:"reset"`（空 payload），随后是 mux 客户端重绘/实时输出（`delta`）。重绘内容属于主机会话当前状态，但不承诺可检测或恢复平台附着之前的完整滚动历史。
- 客户端负责保存 `attachmentId`、两个 `streamId`；视图卸载时先尽力调用 `detach`，再退订流。
- 多 View 附着同一会话时每个 View 独立调用；后端是 tmux/screen 的多客户端附着，尺寸以各自 mux 客户端及后端规则为准。
- **错误**：`hostterm.session_not_found`（未知/已不存在）、`hostterm.invalid_size`、`hostterm.attach_failed`（PTY 或 mux 客户端启动失败，可重试）、`hostterm.unavailable`、`permission.denied`、平台级错误。附着失败不得留下半创建的 mux 客户端或流。

### `resize`

**信封**：`instanceId` 必填。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `attachmentId` | string | 是 | `attach` 返回的本次附着句柄 |
| `cols` | int | 是 | 1–1000 |
| `rows` | int | 是 | 1–1000 |

**result**：`{"cols":120,"rows":36}`

- 只改变指定附着的 mux 客户端 PTY 尺寸；不直接终止/重启会话。幂等；对不存在或已释放的附着返回 `hostterm.attachment_not_found`。
- **错误**：`hostterm.invalid_size`、`hostterm.attachment_not_found`、`hostterm.session_not_found`、`hostterm.unavailable`、`permission.denied`。

### `detach`

**信封**：`instanceId` 必填。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `attachmentId` | string | 是 | 要释放的附着句柄 |

**result**：`{"detached":true}`

- 释放该附着的 mux 客户端 PTY，结束/失效对应的输入输出流；**不得**向主机 mux 发送 kill/quit，也不得结束主机会话。重复调用或附着已经由流关闭/租约释放时仍返回 `{"detached":true}`（幂等）。
- 客户端关闭 View/页面卸载时 SHOULD 调用；连接丢失等情况下，服务端仍须通过流关闭/过期与租约回收 mux 客户端，避免残留 attached client。
- **错误**：`hostterm.unavailable`（释放本地资源通常不应因适配器短暂不可用而失败，实现应尽量清理）、`permission.denied`、协议参数错误。

## 流

| `content` | 方向 | 第一帧/结束 | 语义 |
|---|---|---|---|
| `hostterm.output` | `server->client` | 首帧 `reset`；结束帧 `mode:"end"`、`content:"hostterm.exit"` | mux 客户端 PTY 的原始输出字节（重绘 + 之后输出），Renderer 按终端字节消费 |
| `hostterm.input` | `client->server` | 无首帧输出 | 客户端终端输入字节，原样写入该附着的 mux 客户端 PTY |

- 确认/顺序/未确认窗口/流控按协议通用规则；`ack` 均为累计确认。单帧 payload 不超过 `limits.maxPayload`；输入大段粘贴由客户端拆帧。
- 输出流结束帧 `hostterm.exit` 的 payload 为 UTF-8 JSON：

```json
{"reason":"session_ended"}
```

`reason` 为 `detached`（平台释放附着）、`session_ended`（主机 mux 会话结束/不可达）或 `client_exited`（mux 客户端进程意外退出）。客户端收到 `mode:"end"` 后应停止输入、释放 `attachmentId` 并显示会话已结束/已断开；不得自动重新 attach 或伪造旧屏幕。
- 输入流在附着结束/会话消失后停止接受输入；客户端应主动 detach。流语义不保证输入重放。
- 本能力不使用 `snapshot`；首帧始终为 `reset`，之后依赖 mux 客户端重绘。若重绘失败/会话消失，通过结束帧或错误体现。

## 附着生命周期与回收

```text
list 发现主机会话
   └─ attach → attachment active（独立 mux client PTY + 流对）
        ├─ detach / View 关闭 → 释放 client（host session 继续）
        ├─ 客户端断线且流过期/租约到期 → 释放 client（host session 继续）
        ├─ 主机会话结束 → 输出 mode:end / hostterm.exit；attachment 释放
        └─ 插件/内核重启 → 所有 attachment 丢失、流过期；主机会话仍在，可重新 list
```

- 平台不持有一个长期主机会话“实例”作为所有权对象；`instanceId` 是发现时的引用。主机会话可以比平台进程、插件运行更久。
- **回收要求**：每个附着必须有明确清理路径。优先在 `detach` 或流关闭/过期时立即终止 mux 客户端 PTY；连接异常/未收到 detach 时，用无附着租约/超时回收。不得让 mux 客户端无限期残留成额外 attached client。
- P1c 已为插件 SDK 增加可选 `NoticeHandler`（`pkg/pluginkit`）；hostterm 插件接收 `plugin.stream.closed`，按流 id 释放对应附着并结束输出流。未实现该接口的旧插件仍保持“通知不支持”的行为。
- 客户端重连后应重新 `list`；失去的 attachment 不自动重建，由用户显式选择附着。

## 安全与隐私

- 默认关闭是强制要求；启用后也只暴露当前运行用户自己的、用户主动放进 tmux/screen 的会话。不得自动附着所有会话，不得读取/修改其他用户的 mux socket。
- 会话名、cwd、窗口内容可能包含敏感信息：仅在已认证/已配对连接的响应中返回；不得写入日志、审计正文或遥测；UI 使用不可信文本渲染（不得 `innerHTML`）。
- 所有 mux 命令由适配器用固定可执行文件路径和参数数组执行，禁止 `sh -c`、字符串拼接和客户端可控环境；会话引用在 attach 前必须与刚枚举的结果匹配，不能把客户端输入直接当命令行参数。
- 清理/解析时清除继承的 `TMUX`/`STY`（避免嵌套/错误路由），由插件显式设置 `TERM=xterm-256color`；只使用用户默认 socket/目录或由服务端配置的固定路径。
- 不提供 kill/quit 主机会话的能力；`detach` 只关平台侧 client。未来若需要终止主机会话，必须是单独的高风险操作/配置，并另行评审，不能复用 `pty.v1/stop`。
- 不依赖 root、特权 helper、userns 或容器；适配器以平台用户身份运行。外部命令故障要转为明确的 `hostterm.*` 错误，不静默伪装空列表。

## 错误码

| 错误码 | 触发条件 | `retryable` |
|---|---|---|
| `hostterm.unavailable` | 无可用 tmux/screen 适配器、工具/用户 socket 不可访问或运行时枚举失败 | true |
| `hostterm.invalid_size` | `cols`/`rows` 非整数、越界或为 0 | false |
| `hostterm.session_not_found` | 实例引用不存在、主机会话消失或不在当前允许来源内 | false（重新 list） |
| `hostterm.attachment_not_found` | `resize` 使用的附着句柄不存在/已释放 | false |
| `hostterm.attach_failed` | 创建 PTY 或启动/附着 mux 客户端失败 | true |

`permission.denied`、协议/平台级错误沿用平台定义。除流结束帧 `hostterm.exit` 外，错误在 `result.error` 返回；`message` 不包含主机绝对路径、命令细节或终端内容。
