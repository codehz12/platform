# 服务端流管理器

流管理器是内核的数据面，负责把能力插件产生的数据可靠地送到客户端，并把客户端数据交给插件。它对应协议 [§5](../protocol/README.md) 的流；具体内容的语义（PTY 输出、文件块、快照/重置）由能力契约定义。

**内核只保管和搬运字节，不解析 payload，不生成业务快照。** “保留期到了怎么办、快照里有什么”由能力契约决定。

## 流对象

内核为每条流保存：

| 字段 | 说明 |
|---|---|
| `streamId` | 服务端分配的不透明 ID |
| `sessionId` | 归属 Session；只有同一 Session 的连接能附着 |
| `pluginId` / `capability` / `instanceId` | 提供者和关联实例（可为空，如纯请求内的临时流） |
| `direction` | `server->client` 或 `client->server` |
| `content` | 能力定义的默认内容类型（如 `pty.output`、`fs.chunk`） |
| 状态 | `open` / `ended` / `closed`；是否仍可恢复 |
| 序号与确认 | `nextSeq`、`ackedSeq`（server→client）或 `appliedSeq`（client→server） |
| 缓存 | server→client 的未确认原始帧；client→server 的待交付/未确认输入队列 |
| 当前附着 | 当前附着的连接（同一时刻最多一个；新附着会顶掉旧连接） |

流由插件在实现能力操作时通过 Host API 创建（`host.stream.open`），内核铸造 `streamId`；插件把流描述放进操作结果 `result.streams`。内核在发送该 result 后，把其中登记的新流**自动附着**到发起请求的连接，并保证 result 先于该流的任何 `frame` 入连接写队列；客户端无需再调用 `stream.attach`。流不绑定 View；`viewId` 只是诊断标签。

## server→client 流（插件产出）

```text
插件 ──host.stream.write(payload, mode, content, error?)──▶ 流管理器
                                                          ├─ 分配 seq、写入缓存
                                                          ├─ 按未确认窗口发送给附着连接
                                                          └─ 收到 ack 后释放已确认帧
客户端 ──ack(seq)──▶ 流管理器
```

- 插件每次 `host.stream.write` 提交一个面向客户端的帧（payload ≤ `limits.maxPayload`），内核分配下一个 `seq`。插件不需要自己编号；内核也不关心 payload 含义。
- `mode` 与 `content`、`error` 原样带到客户端帧；`mode:"end"` 后流进入 `ended`，不再接受新的 `write`（`stream.closed`）。
- 内核把帧放入有界缓存后向插件确认“已接受”（不是“客户端已收到”）。缓存达到保留上限时，`host.stream.write` 会延迟返回，直到客户端 ack 释放空间；插件因此受到背压，不能无限缓冲。
- 内核按客户端未确认字节窗口发送帧；窗口用满时暂停发送，等客户端累计 `ack`。`ack` 只把 `ackedSeq` 推进到指定序号；内核释放 ≤ `ackedSeq` 的帧，并唤醒被背压的插件写入。
- **保留**：未确认帧（以及尚未被 ack 的结束帧）保留到被 ack，或超过保留字节/时间上限。默认 P0 采取每条流 1 MiB 的保留窗口（可由内核配置按流/能力限制，插件只有更小的请求权）。超出后最旧未确认帧被丢弃，流被标记为不可恢复：附着会得到 `stream.expired`。
- **重连恢复**：新连接调用 `stream.attach(streamId, cursor)` 时，内核校验游标、绑定新连接（旧连接上的该流失效）、从 `cursor+1` 起补发缓存中的帧，然后继续实时发送。若游标落在已丢弃区间或流已过期，返回 `stream.expired`。
- **结束**：`end` 帧仍可能被重放/补发；内核至少保留到它被客户端 ack 或流保留期结束。插件发送 `end` 后即可释放自己的业务资源，但流元数据与缓存仍归流管理器。

## client→server 流（插件消费）

```text
客户端 ──frame(seq, payload)──▶ 流管理器
                                 ├─ 校验 seq/流方向/未确认窗口
                                 ├─ 交给插件 plugin.stream.apply（按序）
                                 └─ 插件确认后发送 ack(seq)
```

- 客户端按 `seq` 顺序发送帧；内核只把未确认帧交给对应插件。**一条流在任意时刻只向插件交付一个未确认帧**（简化顺序与错误处理），插件返回成功后再确认并继续交付下一帧。
- 内核不替插件确认：插件必须真正“应用”后才通过 `plugin.stream.apply` 的结果表示成功（例如写入 PTY 主端、写入上传临时文件）。成功之后内核向客户端发送累计 `ack`。
- 内核跟踪 `appliedSeq`；重复或低于期望的帧被忽略或拒绝，不重复交给插件。`stream.attach` 对这个方向的 `fromSeq` 返回 `appliedSeq + 1`，客户端据此重发未确认帧。
- 该方向不需要重放缓存：重发由客户端负责；内核只保留有界的待交付队列（受未确认窗口限制，暂定 256 KiB）和 `appliedSeq`。
- 客户端发送 `mode:"end"` 后，内核把它作为最后一帧交给插件；插件确认后内核向客户端确认结束，流进入 `ended`。之后的帧被拒绝。
- 能力契约可以说明扩展语义（如文件上传在 `end` 之后还要 `uploadCommit`；终端输入流没有显式 `end`，实例结束由输出流 `end` 和实例注销驱动）。
- **应用失败/超时**：`plugin.stream.apply` 返回错误时，内核不发送该帧的 ack，停止该方向后续交付并把该流标记为失败/关闭（不再可用）；插件应按能力契约结束相关输出流或注销实例。若 apply 在配置的超时内不返回，内核按插件不健康处理（清理其流/实例并按插件宿主规则重启）；P0 不为 client→server 流引入反向 error 帧，客户端通过后续能力结果（如 `uploadCommit`）或相关输出流结束/`stream.attach` 返回 `stream.expired` 观察到失败。

## 平台操作

- `stream.attach`：把流附着到当前连接；同一流同时只允许一个连接，新附着会让旧连接失去该流。服务器必须保证旧连接之后收到的该流 ack 不会干扰新连接。
- `stream.detach`：解除当前连接对流的使用；流仍按保留规则存在，直到实例注销或因无连接超过保留期。文件下载等能力可以在此后暂停生产；终端实例不受影响。
- 两个操作都由内核处理，不发给插件；结果和错误码见协议 §5.4。

## 生命周期与清理

| 事件 | 处理 |
|---|---|
| 插件发送 `end`（server→client）或客户端发送 `end`（client→server） | 流进入 `ended`；不再接受新帧；已缓存/已确认状态按保留期处理 |
| 客户端 `stream.detach` 或连接断开 | 解除附着，计时保留；期间可重新 attach；不停止实例 |
| 无附着连接超过保留时间（P0 暂定 5 分钟） | 流过期并清理；下次 attach 返回 `stream.not_found` 或 `stream.expired`，需由能力重建流 |
| 能力实例注销（`host.instance.unregister`） | 关闭该实例仍未结束的流：server→client 尽量补发带 `error` 的 `end`（实例已停止），client→server 停止接收；已经正常 `end` 且仍被保留的流继续供游标恢复，直到 ack 或过期 |
| 插件崩溃/断开 | 对所有流执行上面类似清理：server→client 未结束的流补发带 `error`（`capability.unavailable`）的 `end`；client→server 流关闭；实例注销；之后插件可重启（见 plugins/README.md） |
| 客户端 ack 了结束帧 | 流可以立即回收（服务端/客户端都不再需要它） |
| Session 结束或服务端关闭 | 清空所有流缓存和元数据 |
| 流保留期/时间到期 | 丢弃缓存、通知插件（`plugin.stream.closed`）、从注册表删除 |

## 资源限制与可观测性

- 单帧 payload ≤ `limits.maxPayload`（64 KiB）；单流未确认窗口暂定 256 KiB；单流保留字节暂定 1 MiB（server→client）。
- 单流内存 = 未确认缓存（受保留上限约束）+ client→server 待交付队列（受未确认窗口约束）。内核需要有总流数/总缓存上限，防止异常插件耗尽内存；P0 单用户下可用保守的固定上限，并在日志中记录超限。
- 流过期、窗口长期不推进、插件写入被背压的时长、结束帧丢失等事件写入控制平面日志（不记录 payload 内容）。
- 由于 WSS 本身有序可靠，流内正常传输不需要逐帧重传；重传只发生在重连后的 `stream.attach` 补发/重发路径。

## P0 明确不做

- 不替能力生成快照或增量语义；不解析最终终端画面；不合并/去重业务事件。
- 不做跨连接的流广播（同一流只服务一个当前连接；多 View 需要各自的能力流，由插件扇出）。
- 不做跨服务端重启的流持久化；重启后所有流失效。
- 不做独立于内核的流代理进程/持久队列；P0 的内存缓存就是全部保留。
