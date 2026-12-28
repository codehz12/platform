# 客户端连接与协议层

连接层负责一条 WSS 连接上的所有协议状态：握手、请求/结果、流注册与复用、序号/确认、未确认缓冲、重连与恢复。Renderer 只通过 Shell 注入的接口使用它，不直接操作 WebSocket。

协议字段、帧格式、错误码和恢复规则以 [协议骨架](../protocol/README.md) 为准；本文只写客户端怎么实现和消费这些规则。

## 连接状态

```text
disconnected ──▶ connecting ──▶ authenticating ──▶ ready
      ▲                                               │
      │                                          连接断开
      └──────────── reconnecting ◀──────────────────┘
```

- `connecting`：建立 TLS/WSS（浏览器校验服务端证书；PWA 不能固定证书，已确认采用 Tailscale HTTPS，见 [决策 0002](../decisions/0002-pwa-tls-trust.md)）。
- `authenticating`：发送 `hello`（设备认证材料、支持的协议/能力版本），等待 `welcome`；校验协议版本、`sessionId`、能力列表与 `limits`。
- `ready`：可以发请求、附着流。
- 断线后进入 `reconnecting`，按退避重试；**不把“重新连上”当成“语义恢复完成”**。

认证失败（设备吊销、token 过期等）和协议版本不匹配不进入自动重连循环：停止重试并把明确错误交给 Shell（重新配对/升级提示）。TLS 不受信任的错误也应明确展示，不静默降级到明文。

## 握手

- `hello` 携带客户端支持的 `capabilities`、客户端版本，以及 `auth: {deviceId, token}`（token 由设备密钥挑战流程取得，见 [security/pairing.md](../security/pairing.md)）。
- `welcome` 返回 `sessionId`、服务端能力与 `limits`；连接层保存 `maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`、`heartbeatTimeoutMs`，所有发送/心跳路径都受其约束。
- `welcome` 之前的握手失败用 WebSocket Close code 表达（协议 §3：4401 auth.failed、4403 auth.revoked、4408 auth.expired、4426 protocol.version_mismatch、4429 auth.rate_limited、1008 permission.denied、4400 protocol.bad_frame；reason 为错误码）。客户端据 code 决定刷新 token 一次、退避、停止并提示或升级。
- 一条连接绑定一个 Session。如果重连后 `sessionId` 与之前不同，客户端应视为**新 Session**：旧流全部失效，通知 Shell/Renderer 不要继续使用旧绑定（P0 默认 Session 稳定；出现变化通常意味着服务端状态被重建）。
- 新连接建立后，先完成流的恢复（见下文），再按需要发新请求。握手期间客户端不发送普通请求/帧。

## 请求生命周期

1. Renderer/Shell 通过能力客户端发请求；连接层生成连接内唯一的 `requestId`，登记 pending，序列化帧（JSON 头 + 可选 payload）。
2. `result` 按 `requestId` 完成对应 promise；未知 `requestId`/重复结果按协议错误处理。
3. **连接断开时**，所有 pending 请求以本地错误 `client.connection_lost` 失败，`details.outcome = "unknown"`（服务端可能已执行、也可能没执行）。连接层**不自动重放**任何请求。
4. 非幂等操作的重试由调用方决定：先按能力契约查询结果，或让用户确认；只读/幂等操作可以显式重试。`idempotencyKey` 由调用方提供并原样传递。
5. 请求超时（P0 暂定 30 秒本地软超时）以 `client.timeout` 失败，同样不算“未执行”；非幂等操作按结果未知处理。
6. 连接未 ready 时发起的新请求立即失败（`client.not_connected`），由 UI 提示连接状态，不排队假装成功。

## 流注册与所有权

- 每条流由某个 View/Renderer 拥有（owner）；连接层维护 `streamId → {direction, owner, state, cursor, ...}` 的映射。
- 流由能力操作结果里的 `streams` 声明；连接层据此注册。**新流由服务端自动附着到发起该请求的连接**，客户端不要为它们再调用 `stream.attach`；服务端保证包含流描述的 result 先于该流的首个 frame 到达。`content`、`mode`、语义快照由能力契约和 Renderer 解释；连接层不解析 payload。
- 流结束/过期/被服务端关闭时，连接层通知 owner 并释放映射；owner 卸载时连接层调用 `stream.detach` 并丢弃本地流状态（服务端按保留策略处理，终端实例不停止）。
- 一条流同时只能属于一个 owner；不同 View 需要由能力为各自建立流。

## server→client 流

- **应用与确认**：帧按 `seq` 顺序交给 owner 的 `apply(frame)`；owner 应用完（例如终端写入屏幕、文件块写入本地缓存）并返回成功后，连接层才发送 `ack(seq)` 并把 `cursor` 推进到该序号。未应用的帧绝不确认。
- 可以批量确认（累计到某个已应用序号），但不能把未处理帧算进去；窗口和上限以 `welcome.limits` 为准。
- 收到 `end` 帧时先按协议应用（含 payload/`error`），再确认 end，并通知 owner 流结束。`reset`/`snapshot` 由 Renderer 按能力契约处理（例如终端清屏）。
- 重连恢复：对活跃的服务端流调用 `platform.v1/stream.attach {streamId, cursor}`；返回成功时从服务端返回的 `fromSeq` 开始接收补发帧（客户端不按自己的游标猜测）；若 `stream.expired`/`stream.not_found`，标记流失效并通知 owner。
- 连接层向 owner 暴露已确认进度事件（`onAck(ackedSeq, confirmedBytes)` 或等价），供文件下载/上传显示“已确认”进度；对 server→client 流，确认发生在 owner apply 成功之后。
- 连接层负责去重/序号检查：低于期望序号的重复帧忽略（不得重复应用）；乱序或超出预期按协议错误处理并触发连接重建。

## client→server 流

- owner 通过连接层写帧：提供 payload 和可选的 `digest`；连接层分配 `seq`、发送，并将该帧保留在**未确认缓冲**中，直到收到服务端 `ack(seq)`。
- 未确认缓冲按流计，字节数不得超过 `limits.streamWindow`（P0 256 KiB）；超出窗口时 `write` 等待 credit，不要自己丢弃未确认帧。
- 收到 ack 时释放 ≤ `seq` 的缓冲并唤醒等待者，并向 owner/Renderer 发出 ack 进度事件；`write` 的完成只表示帧已被发送/进入缓冲，不表示服务端已应用；需要确认时由调用方等待 ack（`drain`）或上层能力流程（如文件上传后的 `uploadCommit`）。
- `end` 帧同样保留到被 ack；发送 `end` 后不再向该流写数据。连接层向 Renderer 暴露“等待该流出站方向全部已确认”（`drain`）的能力，供上传在 `uploadCommit` 前使用。
- 重连恢复：调用 `stream.attach` 后，服务端返回它期望的下一个 `fromSeq`；客户端从自己的未确认缓冲中重发 `seq ≥ fromSeq` 的帧（继续使用原序号），然后继续正常写。若 `stream.expired`，丢弃缓冲并通知 owner：**不得把旧未确认数据盲目重发到新流**（终端输入会由用户重输；上传按能力契约用 `uploadId` 恢复）。
- 服务端暂停确认/背压时，客户端只等待，不无限堆积；内存上限 = 每流窗口 + 有界队列。

## 心跳与重连

- `ping`/`pong`：按 `welcome.limits` 的空闲心跳（暂定 30 秒）；超时未收到 pong 视为连接失效。
- 重连退避：初始约 0.5 秒，每次翻倍，上限 30 秒，带随机抖动；网络 `online` 或页面重新可见时立即尝试一次，不等退避。
- 重连成功后的顺序：
  1. 完成 `hello/welcome`；如 `sessionId` 变化或 capabilities/limits 改变，按握手结果更新并通知 Shell。
  2. 对每个仍 active 的流按方向调用 `stream.attach` 并处理 `fromSeq`/`stream.expired`。
  3. 恢复完成后再发送新的请求；等待窗口/未确认缓冲根据恢复结果重建。
- 页面进入后台/锁屏时浏览器可能冻结定时器或断连：恢复可见时检查状态，必要时主动重建连接；服务端流保留按协议，过期则按 owner 的能力流程重建。
- 连接层把自己维护的流状态保持在内存；页面刷新/重启后不恢复流游标。Shell 负责重建 View 并让 Renderer 重新建立流（见 [shell.md](shell.md)）。

## 本地错误

服务端错误对象原样传给调用方；连接层自己产生的错误使用 `client.` 前缀并带可判断的 `code`：

| 错误码 | 含义 |
|---|---|
| `client.not_connected` | 连接未就绪，请求未发出 |
| `client.connection_lost` | 连接断开时请求结果未知（`details.outcome = "unknown"`） |
| `client.timeout` | 本地等待超时；服务端可能仍在执行 |
| `client.protocol_error` | 收到无法解析/违反协议的帧（通常关闭连接后重连） |
| `client.tls` | TLS/证书不受信任，无法建立安全连接 |

这些错误不作为协议 `result.error` 发给服务端；UI 应能区分“连接/本地失败”和“能力返回的业务错误”。

## P0 不做

- 不做多连接复用/多路 TCP 池；一条 WSS 足够。
- 不做请求自动重放、离线请求队列、跨页面共享连接。
- 不做本地权威业务缓存；断线时 UI 显示连接状态，服务端继续运行。
- 不做证书固定（PWA）；原生壳以后再做。
