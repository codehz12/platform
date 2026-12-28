# pty.v1 终端能力

| 项目 | 内容 |
|---|---|
| 状态 | P0 契约 + P1 可选快照扩展（已确认） |
| 日期 | 2026-12-19 |
| 提供者 | 终端插件（首方内置，独立子进程；P1 版本随 Host API 变更升级） |
| 相关文档 | [能力通用约定](../README.md)、[协议骨架](../../protocol/README.md)、[决策 0001 §1/§6](../../decisions/0001-p0-baseline.md)、[决策 0004](../../decisions/0004-terminal-sessions-and-snapshots.md)、[决策 0005](../../decisions/0005-workspaces-scopes-and-admin-plane.md)、[workspaces.md](../../server/workspaces.md) |

终端能力把一个 **PTY 上的交互式 shell** 暴露给客户端：创建实例、附着输入/输出流、改变尺寸、停止实例。客户端用本地终端 Renderer 渲染字节流；P0 默认服务端不解析终端状态，P1 可选地维护有界的 VT 屏幕模型用于附着时的屏幕快照（见下）。

## 对象模型

| 对象 | 含义 | 归属 |
|---|---|---|
| 终端实例 | 一个 PTY + 一个交互式 shell 进程组，归属一个工作区；领域状态所有者 | 终端插件 |
| 输出流 `pty.output` | 服务端 → 客户端的 PTY 输出字节 | 每个 View 每次 attach 一条 |
| 输入流 `pty.input` | 客户端 → 服务端的输入字节 | 每个 View 每次 attach 一条 |
| 终端 View | 客户端本地终端界面（屏幕、滚动、光标、输入法、布局） | 客户端 Renderer |
| VT 屏幕模型（P1 可选） | 由 PTY 输出维护的有界可见屏幕/光标等状态，仅用于 `attach` 快照 | 终端插件 |

- P0 默认**不维护屏幕快照、不解析 VT 转义、不内建 tmux/screen**。终端画面状态在客户端；服务端只保留有界的原始输出窗口用于流恢复。P1 增加可选、每实例有界的 VT 屏幕模型，仅用于 `attach` 的可选快照恢复；不改变默认 `live` 行为。
- P1 起每个终端实例绑定一个服务端工作区（`workspaceId`）；`create` 通过信封顶层 `workspaceId` 选择，`cwd` 始终相对该工作区；客户端只见相对 cwd 和 `workspaceId`，不见 `hostRoot`。省略 `workspaceId` 仅作旧客户端默认工作区兼容。
- 每个 View 的 attach 会创建自己的一对输入/输出流，因此各 View 有独立的 `seq`、游标和缓存窗口。
- P1 起 `attach` 可选带 `restore: "snapshot"`（默认 `"live"`）：成功时首帧为可见屏幕+光标快照，否则回退 P0 的 `reset`；旧客户端不传该参数，始终走 `reset`。快照不承诺滚动历史，插件重启后不恢复。
- 多个 View 可以附着同一实例（协议支持）；P0 UI 不暴露镜像入口，**P1 客户端实例面板允许对已有实例“打开视图/再开视图”**（包括已有一个 View 的实例）。多个 View 的尺寸冲突按“最后一次 resize/attach 生效”处理；新 View 是否看到历史画面由 `restore` 决定（可选快照只恢复当前可见屏，不承诺滚动历史）。
- 关闭 View / 断开流**不是**停止实例；停止实例必须显式调用 `stop`。
- 实例状态在插件内存中；插件或内核重启后实例消失，客户端重新创建。Session 元数据保留不包括 PTY 进程。

## 文档索引

- [lifecycle.md](lifecycle.md)：实例状态、创建、退出、停止、列表、插件重启。
- [streams.md](streams.md)：输出/输入流、恢复窗口、重置、流控、尺寸、退出信息。
- [operations.md](operations.md)：操作参数/结果/错误码的字段级定义。

## 操作地图

| `op` | 作用 | 关键点 |
|---|---|---|
| `create` | 创建终端实例 | 选择 `workspaceId`；创建实例与创建 View 分开；不自动返回流 |
| `list` | 列出当前 Session 的运行中实例 | 用于重新发现“关闭 View 后仍在跑”的终端；含 `workspaceId` 与相对 `cwd` |
| `attach` | 为一个 View 建立输出/输入流 | 每次调用产生一对新流；默认输出以 `reset` 开头，`restore:"snapshot"` 可请求快照 |
| `resize` | 设置 PTY 行列数 | 最后一次写入生效，触发 SIGWINCH |
| `stop` | 结束终端实例 | 明确、幂等的终止操作；与卸载 View 无关 |

## 流内容类型与窗口

| `content` | 方向 | 含义 |
|---|---|---|
| `pty.output` | `server->client` | PTY 原始输出字节 |
| `pty.input` | `client->server` | 终端输入字节（含控制字符/转义序列） |
| `pty.exit` | `server->client`（`mode:end` 的帧） | 退出信息，payload 为 JSON，见 [streams.md](streams.md#退出信息) |

P0 暂定：每输出流保留 1 MiB 原始帧；单流未确认窗口 256 KiB；单帧 payload 不超过协议 `limits.maxPayload`（64 KiB）。

## P0 简化与边界

- shell 由服务端配置决定（通常是用户登录 shell）；P0 不支持客户端指定 argv/env/shell；`TERM=xterm-256color`，继承服务端用户的其余环境。
- 初始工作目录只能在所选工作区内（用工作区相对路径表示），默认是所选工作区根；进入 shell 后用户可自行 `cd` 到别处。`pty.exec` 是用户 shell 权限，不是文件系统沙箱。
- 创建终端 Tab 的常见路径是 `create` + `attach` 两个请求；两者分别对应“实例创建”和“View 挂载”。P0 不把两者合并，避免把视图生命周期混进实例生命周期。
- 终端标题（OSC 0/2 等）属于输出字节，由客户端 Renderer 自行解析，不提供独立 API。
- 不做服务端回滚/重放整个会话、不保证服务端重启后终端存活；P1 可选快照只恢复当前可见屏幕+光标，不恢复滚动历史，序列化失败/超限时回退 `reset`。

> P1 工作区选择/权限以 [决策 0005](../../decisions/0005-workspaces-scopes-and-admin-plane.md) 与 [workspaces.md](../../server/workspaces.md) 为准；本文只描述 pty 契约。
