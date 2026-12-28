# pty.v1 操作

所有操作都使用协议请求信封：`capability: "pty.v1"`，`op` 为下表名称，参数在 `params`，结果在 `result`。实例相关操作的 `instanceId` 放在请求信封的 `instanceId` 字段（不是 `params`），与协议的通用信封保持一致；只有创建操作在结果中返回新的 `instanceId`。

生命周期与状态规则见 [lifecycle.md](lifecycle.md)，流语义见 [streams.md](streams.md)。

## `create`

创建一个终端实例。不返回流；客户端随后调用 `attach` 挂载 View。P1 起请求信封顶层带 `workspaceId` 选择工作区（省略时仅按默认工作区兼容）；`cwd` 相对所选工作区解析。

**信封**：可选顶层 `workspaceId`（P1 客户端应显式携带；旧客户端省略时由服务端选默认工作区并校验插件 grant/scope）。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `cwd` | string | 否 | 初始工作目录，所选工作区的相对路径；默认 `""`（工作区根）。必须存在且是目录 |
| `cols` | int | 否 | 初始列数，默认 80，范围 1–1000 |
| `rows` | int | 否 | 初始行数，默认 24，范围 1–1000 |

**result**

```json
{"instanceId":"pty-...","workspaceId":"ws-legacy","state":"running","cwd":"","cols":80,"rows":24,"createdAtMs":1766000000000}
```

**错误**：`pty.invalid_size`、`pty.invalid_cwd`、`pty.spawn_failed`、`pty.limit_exceeded`、`permission.denied`（未知/禁用/未授权工作区或缺少 `pty.exec` 有效 scope）。

**说明**

- shell 由服务端配置决定，`TERM=xterm-256color`，不接收 argv/env；创建时使用服务端用户身份。`pty.exec` 只决定能否在该工作区启动终端，不限制 shell 后续离开目录。
- 创建实例与创建 View/流分开；`create` 不携带也不创建流。
- `create` 在 P0 不声明幂等支持：连接丢失导致结果未知时，客户端不自动重试，应通过 `pty.list` 对账（发现已创建的实例可 attach，或确认后重新 create）；后续若插件实现 `idempotencyKey` 去重再放宽。

## `list`

返回当前 Session 中仍处于 `running` 的终端实例（仅包含调用插件被授予/可见的工作区实例；具体 scope 过滤由插件执行）。

**params**：无。

**result**

```json
{"instances":[
  {"instanceId":"pty-...","workspaceId":"ws-legacy","state":"running","cwd":"","cols":80,"rows":24,"createdAtMs":1766000000000}
]}
```

按 `createdAtMs` 升序排列（相同时间按 `instanceId` 排序，保证稳定）。`exited`/`stopped` 实例不返回。

**错误**：无明显能力级错误；平台级错误按协议返回。

## `attach`

为某个 View 建立一对输出/输入流。每次调用产生**新**的一对 `streamId`；不会复用旧的流。

信封：`instanceId` 必填。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `cols` | int | 否 | 若提供，同时更新 PTY 列数（1–1000） |
| `rows` | int | 否 | 若提供，同时更新 PTY 行数（1–1000） |
| `restore` | string | 否 | `"live"`（默认）保持 P0 行为；`"snapshot"` 请求当前可见屏幕+光标快照。未知值按 `"live"` 处理 |

信封中的 `viewId` 可携带，服务端把它当作不透明标签（日志/诊断用）；不要求存在，也不影响权限或流的创建。

**result**

```json
{
  "cols": 80,
  "rows": 24,
  "streams": {
    "output": {"streamId":"st-out...","direction":"server->client","content":"pty.output","ack":"cumulative"},
    "input":  {"streamId":"st-in...","direction":"client->server","content":"pty.input","ack":"cumulative"}
  }
}
```

- **默认（`restore` 缺省或 `"live"`）**：输出流第一帧是 `mode:"reset"`、空 payload，之后才是 `delta` 输出数据（P0 行为不变）。
- **请求 `"snapshot"`**：服务端有可用快照时，输出流第一帧是 `mode:"snapshot"`、`content:"pty.output"`，payload 是当前可见屏幕与光标的重绘（xterm 兼容 ANSI/能力定义序列；不是 PTY 原始历史）。之后才是 `delta`。没有快照、序列化失败或 payload 超过 `limits.maxPayload` 时，**回退为 `reset` 首帧**，不是请求失败；客户端必须同时接受 `snapshot` 与 `reset`。快照不包含滚动历史，也不跨插件/内核重启。
- 只有请求 `"snapshot"` 时才允许发送 `snapshot`；服务端不得向未请求的旧客户端发送。客户端收到 `snapshot` 时应先重置本地终端状态再应用，不得当普通 `delta` 追加。
- 快照与 attach 之后的 `delta` 必须无重叠、无缺口：服务端按实例串行化“VT 状态更新、快照捕获、登记输出流”，新流先写快照首帧再接收后续 `delta`。
- 客户端负责保存两个 `streamId`；View 卸载时用 `platform.v1/stream.detach` 退订。退订/断开不停止实例。
- 如果流因窗口溢出或服务端重启失效，客户端用 `attach` 重新建立流：新客户端可带 `restore:"snapshot"`，旧服务端/快照不可用时仍接受 `reset`；重连时优先尝试 `stream.attach` 续接已有流。

**错误**：`instance.not_found`、`instance.stopped`、`pty.invalid_size`。快照不可用/超限不是错误；不新增 `restore` 专属错误码。

**兼容性**：

| 客户端 / 服务端 | 行为 |
|---|---|
| 旧客户端 / 新服务端 | 不发送 `restore`，始终收到 `reset` 首帧（P0 行为） |
| 新客户端 / 新服务端 | 新客户端可请求 `snapshot`；收到 `snapshot` 或 `reset` 回退 |
| 新客户端 / 旧服务端 | 旧服务端忽略可选参数时按 `reset`；若因未知参数返回明确协议错误，客户端去掉 `restore` 重试一次 |

## `resize`

改变 PTY 的行列数，并向前台进程发送窗口变化通知。

信封：`instanceId` 必填。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `cols` | int | 是 | 1–1000 |
| `rows` | int | 是 | 1–1000 |

**result**

```json
{"cols":120,"rows":36}
```

**错误**：`instance.not_found`、`instance.stopped`、`pty.invalid_size`。

**说明**：操作幂等；多 View 场景下最后一次 `resize`/`attach` 的尺寸生效。

## `stop`

结束终端实例，释放 PTY 和 shell 进程组。

信封：`instanceId` 必填。

**params**：无。

**result**

```json
{"stopped":true}
```

**错误**：`instance.not_found`（未知或宽限期已过）。实例已退出/已停止但在宽限期内时仍返回成功；`stop` 不要求有 View 附着。

**说明**：停止后输出流以 `mode:"end"`、`content:"pty.exit"`、`reason:"stopped"` 结束；客户端应同时停止/退订输入流。客户端关闭 View 不应隐式调用本操作，除非 UI 明确选择“结束终端”。

## 错误码

| 错误码 | 触发条件 | `retryable` |
|---|---|---|
| `pty.invalid_size` | `cols`/`rows` 非整数、越界或为 0 | false |
| `pty.invalid_cwd` | `cwd` 格式非法、不存在、不是目录、越出工作区根 | false |
| `pty.spawn_failed` | 打开 PTY 或启动 shell 失败 | true（资源/环境问题解除后） |
| `pty.limit_exceeded` | 当前 Session 运行中终端实例数达到上限 | true（关闭/停止其他实例后） |
| `pty.io` | PTY 读写出错（通常出现在流结束帧） | false |
| `instance.not_found` | 实例不存在、已被回收或服务端重启后丢失 | false |
| `instance.stopped` | 实例存在但已退出/已停止 | false |
| `permission.denied` | 调用方无权访问/操作该实例 | false |

`pty.io` 作为流结束帧的 `error.code` 出现；其余错误作为 `result.error` 返回。未知错误码按 `internal` 类处理并向用户显示 `message`。
