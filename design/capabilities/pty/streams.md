# 终端流与恢复

本文只讲 `pty.v1` 的两条流、恢复与尺寸；实例生命周期见 [lifecycle.md](lifecycle.md)，操作字段见 [operations.md](operations.md)。

## 输出流

`attach` 返回的 `output` 流：

| 项 | 值 |
|---|---|
| 方向 | `server->client` |
| 内容类型 | `pty.output` |
| 确认 | 累计 `ack` |
| 顺序 | 严格有序；服务端按平台分配的 `seq` 发送 |

- payload 是 PTY 的**原始字节**，不做 UTF-8/行处理；一个多字节字符可能跨帧，Renderer 必须按字节流消费。
- **默认（`restore` 缺省或 `"live"`）**：`attach` 之后输出流的第一帧是 `mode:"reset"`、空 payload；之后是 `mode:"delta"` 的数据帧。客户端收到 `reset` 后清空该终端画面，再追加后续数据。旧客户端始终走这条路径。
- **可选快照（P1，`restore:"snapshot"`）**：服务端有可用快照时，第一帧是 `mode:"snapshot"`、`content:"pty.output"`，payload 是当前**可见屏幕+光标**的 xterm 兼容重绘（不是 PTY 历史字节，不含滚动历史）；客户端必须先重置本地终端状态再应用，之后才是 `mode:"delta"`。快照不可用、序列化失败或超过 `limits.maxPayload` 时首帧回退为 `reset`（见 [operations.md](operations.md#attach)）。只有客户端显式请求时才发送 `snapshot`。
- 快照是 attach 点的状态：服务端必须串行化 VT 状态更新、快照捕获和输出流登记，保证快照与后续 `delta` 无重叠、无缺口；快照 payload 有界且单帧不超过协议限制。
- 实例结束时，输出流最后一帧是 `mode:"end"`，`content:"pty.exit"`，payload 为 JSON 退出信息（见下文）；如果 PTY 本身读写出错，则结束帧带 `error`（如 `pty.io`），不保证带退出信息。
- P0 默认服务端不发送屏幕快照；P1 可选快照仅用于 `attach` 首帧，是当前可见屏幕的近似重绘。终端画面的权威副本仍在客户端 Renderer；快照不持久化，插件/内核重启即丢失。

### 输出流的恢复

1. 客户端在本地为每个输出流保存 `streamId` 和已应用的 `cursor`（最后一条 `ack` 的 `seq`）。
2. 连接断开后，实例和输出流在服务端继续存在；输出进入平台为该流维护的有界缓存（P0 暂定 1 MiB/流）。连接层重连后，客户端调用：

```json
{"v":1,"kind":"request","sessionId":"s-1","requestId":"r-9",
 "capability":"platform.v1","op":"stream.attach","params":{"streamId":"st-1","cursor":42}}
```

3. 如果服务端仍保留该流且 `cursor` 在缓存窗口内，返回 `{attached:true,"fromSeq":43}`，并补发 `seq >= 43` 的帧；客户端继续应用并确认。
4. 如果流已过期、被回收或游标超出窗口，返回 `stream.expired`。客户端不得假设能补齐；应丢弃旧流，调用 `pty.attach` 建立新的一对输出/输入流。新客户端可带 `restore:"snapshot"`：有快照时首帧恢复可见屏幕，否则回退 `reset`，旧画面/滚动历史不保证。**PTY 进程本身继续运行**。
5. 如果客户端重建了 View（例如页面刷新或丢了本地状态），同样走 `pty.attach`（新客户端可请求快照），得到 `snapshot` 或回退 `reset` 开头的新输出流；不保证看到 attach 之前的画面或滚动历史。

窗口溢出、长时间断线或服务端重启都会导致 `stream.expired`。`reset`/快照之后，实现可以向 PTY 发一次 SIGWINCH（或在 attach 时重设相同尺寸）尝试让前台程序重绘，但这是 best-effort，不是恢复保证；快照也不跨插件/内核重启。

## 输入流

`attach` 返回的 `input` 流：

| 项 | 值 |
|---|---|
| 方向 | `client->server` |
| 内容类型 | `pty.input` |
| 确认 | 累计 `ack`：服务端成功写入 PTY 后确认 |
| 顺序 | 严格有序；按 `seq` 依次写入 |

- payload 是终端输入字节：普通字符、控制字符（如 Ctrl-C = `0x03`）、粘贴文本、由客户端终端模拟器生成的转义序列。服务端不做键盘映射、不做输入法组合，也不解释 `mode`。
- 客户端按帧发送，单帧不超过 `limits.maxPayload`；大段粘贴拆成多帧，并遵守未确认窗口。
- 服务端不把输入回显到输出流；回显是 shell/程序行为，通过输出流返回。客户端本地是否做预测回显属于 Renderer 策略（P0 默认不做）。
- 重复/乱序的输入帧不应产生重复写入：`seq` 必须严格递增；接收方按协议拒绝乱序/重复。

### 输入流的重连

- 输入流同样在服务端保留；重连时客户端用 `platform.v1/stream.attach` 附着，`cursor` 取自己最后已知被确认的 `seq`。对 `client->server` 流，`stream.attach` 返回的 `fromSeq` 表示**服务端期望的下一个输入序号**；客户端从 `fromSeq` 开始重发尚未确认的帧，并继续使用原序号。
- 如果 `stream.expired`，客户端不得把旧的未确认输入盲目重发到新流；应调用 `pty.attach` 建立新流（新客户端可请求 `restore:"snapshot"`；输出首帧为快照或回退 `reset`），由用户重新输入。
- 输入/输出是同一个 `attach` 建立的一对流；P0 没有只重建单方向的接口。**任一方向过期**时，客户端应 detach 另一条并重新 `pty.attach`，整对从 `snapshot` 或 `reset` 开始（不能只重连输入而保留输出）。
- 实例结束（shell 退出或被 `stop`）时，服务端不再接受输入；输入流不发送 `pty.exit`，客户端以输出流的结束帧为准，并主动 detach 输入流。实例结束后继续发送的输入帧会被拒绝或丢弃，不保证逐帧回报。

## 流控

- 每条流有独立的未确认窗口，P0 暂定 `limits.streamWindow = 256 KiB`。
- 输出流：客户端未确认的数据达到窗口后，平台暂停从插件拉取/读取 PTY；终端进程可能因 PTY 缓冲满而阻塞，这是自然的背压。只要连接正常，平台不在流内静默丢帧。
- 输入流：客户端不得发送超过窗口的未确认数据；超限属于协议/流控错误，客户端应等待 `ack` 后再发。
- `ack` 只表示接收方已应用到的最后一个帧序号；客户端确认前不得把对应输出当作已处理，服务端确认前不得把对应输入当作已写入。

## 终端尺寸

- 尺寸由 `create`、`attach`（可选）和 `resize` 设置，`cols`/`rows` 为整数，P0 范围 `1..1000`，默认 `80x24`；非法值返回 `pty.invalid_size`。
- 尺寸变化通过 PTY 的窗口大小机制通知前台进程（SIGWINCH 等）。
- 同一实例多 View 附着时，尺寸按**最后一次** `attach`/`resize` 生效；服务端不按 View 分开保存尺寸，也不保证多视图各自比例正确。

## 退出信息

实例结束（自行退出或 `stop`）时，输出流的结束帧：

```json
{"v":1,"kind":"frame","sessionId":"s-1","streamId":"st-1","seq":99,
 "mode":"end","content":"pty.exit"}
```

payload 为 UTF-8 JSON：

```json
{"reason":"exited","exitCode":0,"signal":null}
```

| 字段 | 类型 | 含义 |
|---|---|---|
| `reason` | string | `exited`（进程自行结束）或 `stopped`（经 `stop` 终止） |
| `exitCode` | int / null | 正常退出时的退出码；被信号终止时为 null |
| `signal` | string / null | 导致终止的信号名（如 `SIGTERM`）；正常退出时为 null |

实现应尽量填至少一个非空退出信息；无法取得时可两者都为 null，但 `reason` 必须有。输出流结束即表示实例不再运行；`pty.list` 不再返回它。

## 失败情况小结

| 情况 | 客户端看到 | 处理 |
|---|---|---|
| 连接短暂断开，窗口内重连 | `stream.attach` 成功，补发缺失帧 | 继续使用原终端画面 |
| 断线超过窗口，或流被回收 | `stream.expired` | 重新 `pty.attach`（新客户端可请求快照）；接受 `snapshot` 或回退 `reset`，滚动历史不保证 |
| 新 View/重建 View 接入现有实例 | 新输出流首帧为 `snapshot`（请求且可用）或 `reset` | 有快照时显示可见屏幕；否则清屏后只显示之后的输出 |
| `restore:"snapshot"` 不可用/超限 | 首帧回退为 `reset`，无请求错误 | 按 `reset` 流程继续；UI 不声称恢复了滚动历史 |
| shell 自行退出 | 输出流 `end` + `pty.exit` | 标记终端已退出；输入流 detach |
| 用户明确 `stop` | 输出流 `end` + `pty.exit`（reason `stopped`） | 同上 |
| 插件/内核/服务端重启 | `stream.expired` 或 `instance.not_found`，没有 `pty.exit` 保证 | 清理旧 View，重新创建终端 |
| PTY 读写出错 | 输出流 `end` + `error`（如 `pty.io`） | 标记终端出错，结束实例 |
