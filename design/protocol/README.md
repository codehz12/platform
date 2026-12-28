# 协议骨架（Protocol v0）

| 项目 | 内容 |
|---|---|
| 状态 | 初稿；P1（2026-12-19）补充顶层 workspaceId、工作区列表与管理保留能力 |
| 日期 | 2026-12-19 |
| 范围 | 客户端 ↔ 内核的网络协议外层：帧、信封、请求/结果、流、序号与恢复、流控、错误、版本 |
| 不在本文 | 各能力的操作、参数、事件内容与快照语义；服务端插件 Host API 的传输；配对/TLS 证书细节 |

> 前置决策见 [决策 0001](../decisions/0001-p0-baseline.md)、[决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md)。本文只定义平台能看懂的部分；终端和文件的具体 payload 由 [能力契约](../capabilities/README.md) 定义。
> 内核理解信封、路由、流、序号、确认、版本和权限；**不解析业务 payload**。

---

## 1. 分层

| 层 | 内容 | 归属 |
|---|---|---|
| 传输 | TLS 1.3 + 单条 WebSocket（WSS），所有逻辑流复用该连接 | 连接层 |
| 帧 | 4 字节头长度 + JSON 头 + 可选二进制 payload | 协议层 |
| 消息 | hello/welcome、request/result、frame、ack、ping/pong | 协议层 |
| 流 | 有序、可确认、可恢复的单向数据通道（订阅输出、上传/下载、任务进度） | 平台 + 能力 |
| 业务 | 操作名、参数、事件内容、快照含义、领域错误码 | 能力契约 + 插件 |

一条连接上只有一条 WSS，不按 View 建多条连接；View、实例和流的区分靠信封中的标识。

---

## 2. 帧格式

每条 WebSocket **二进制消息**是一个帧：

```text
+----------------+----------------------+-------------------+
| 4 字节大端 L   | L 字节 UTF-8 JSON 头 | 剩余为二进制 payload |
+----------------+----------------------+-------------------+
```

- `L` 是 JSON 头长度；头内不允许出现未转义的非 UTF-8 字节。
- payload 可以为空。控制消息和带二进制的消息共用这个格式，因此不需要 base64。
- P0 不使用 WebSocket 文本帧；若收到文本帧，按协议错误处理。
- 头的字段未知时忽略（向前兼容）；必需字段缺失或 `kind` 未知时返回协议错误并关闭连接。

### 2.1 公共信封字段

| 字段 | 类型 | 适用 | 说明 |
|---|---|---|---|
| `v` | int | 全部 | 协议版本；P0 为 `1` |
| `kind` | string | 全部 | `hello` / `welcome` / `request` / `result` / `frame` / `ack` / `ping` / `pong` |
| `sessionId` | string | welcome 之后全部 | 工作会话。P0 只有一个默认 Session |
| `requestId` | string | request / result | 客户端生成，连接内唯一；结果按它对应 |
| `capability` | string | request | 能力契约 ID，如 `pty.v1`、`fs.v1`、平台保留的 `platform.v1` 与管理保留能力 `platform.admin.v1` |
| `op` | string | request | 能力定义的操作名 |
| `instanceId` | string | request / result / frame 可选 | 能力实例；由创建操作返回 |
| `workspaceId` | string | request 可选 | P1 工作区 ID（`ws-...`）；平台级路由/授权标识，不是业务 payload；内核校验后原样转给插件。用于工作区相关请求（如 `pty.v1/create`）；新增客户端应显式携带，旧客户端兼容规则见 [workspaces.md](../server/workspaces.md) §6.2 |
| `viewId` | string | request 可选 | 客户端本地视图的标识，客户端生成；服务端只当作不透明标签 |
| `target` | string | request 可选 | 能力定义的领域对象引用（如文件路径），内核不解释 |
| `plugin` | string | request 可选 | 能力提供者。P0 由内核按 `capability` 绑定，不信任客户端填写 |
| `idempotencyKey` | string | request 可选 | 幂等键；见 §4.1 |
| `streamId` | string | frame / ack | 服务端分配的流标识 |
| `seq` | int | frame / ack | 流内序号；frame 为发送序号，ack 为累计确认序号 |
| `mode` | string | frame | `delta`（默认）/ `snapshot` / `reset` / `end` |
| `content` | string | frame / 流描述 | 能力定义的内容类型，如 `pty.output`、`fs.chunk`、`fs.event` |
| `digest` | string | frame 可选 | payload 的 SHA-256（hex）；文件块使用 |
| `params` | object | request | 操作参数，由能力定义 |
| `result` | object | result | 操作结果；可含 `streams`（见 §5）；成功但无数据时可省略，客户端按空对象处理 |
| `ok` | bool | result | 成功与否 |
| `error` | object | result / `mode: end` 的 frame | 见 §7 |
| `auth` | object | hello | 设备认证材料；格式在安全文档定义 |
| `client` / `server` | object | hello / welcome | 客户端/服务端名称与版本信息（仅诊断用） |
| `capabilities` | array | hello / welcome | 声明支持的能力契约版本，如 `["pty.v1","fs.v1"]` |
| `limits` | object | welcome | 服务端声明的协议限制：`maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`、`heartbeatTimeoutMs` |
| `role` | string | welcome 可选 | 设备角色提示（`operator` / `admin`）；仅 UI 提示，不是授权依据；每个管理请求仍查服务端设备记录（见 [admin.md](../server/admin.md)） |

`requestId` 由客户端生成；`streamId` 由服务端生成且不可猜测。能力的结果字段放在 `result` 内，不往公共头里加业务字段。`result.streams` 是协议级结构（流描述），内核会读取它来登记/自动附着新流；其他 `result` 内容仍不解析。

---

## 3. 握手与版本协商

Client → Server：

```json
{"v":1,"kind":"hello","auth":{...},"client":{"name":"...","version":"..."},"capabilities":["pty.v1","fs.v1"]}
```

Server → Client：

```json
{"v":1,"kind":"welcome","sessionId":"s-...","role":"operator","server":{"name":"...","version":"..."},
 "capabilities":["pty.v1","fs.v1"],"limits":{"maxHeader":65536,"maxPayload":65536,"streamWindow":262144,
 "heartbeatIntervalMs":30000,"heartbeatTimeoutMs":10000}}
```

- `role` 是可选的附加字段（见 §2.1）；`platform.admin.v1` 仅在连接设备为 `admin` 且服务端 `[admin] remote=true` 时出现在 `capabilities`；旧客户端忽略未知字段/额外能力。工作区发现使用 `platform.v1/workspaces.list`（§5.4），不要求 `welcome` 内嵌工作区列表。

- `hello` 携带设备认证材料（P0 为 `auth: {deviceId, token}`）；认证细节在 [安全设计](../security/transport.md) 定义。认证失败直接关闭，不进入请求阶段。
- `welcome` 绑定这条连接的默认 Session，并声明支持的能力契约版本和限制。
- 协议版本不匹配：拒绝连接并给出明确错误，不做静默降级。
- 请求了服务端不支持的能力或契约版本：该请求返回明确的 `capability.unsupported` / `capability.version` 错误，不假装成功。
- 能力 ID 带版本（`pty.v1`）；同一主版本的兼容扩展应向后兼容。

**握手阶段失败信号**：在 `welcome` 之前没有 request/result 关联，认证、Origin、协议版本或首帧错误用 **WebSocket Close 帧**传达：`code` 为下表的受控关闭码，`reason` 为错误码字符串（如 `auth.expired`，不是本地化消息）。客户端据此区分刷新 token、停止重试与协议升级；不保证在此之前有 JSON 错误帧。

| Close code | 含义 | 客户端处理 |
|---|---|---|
| 4400 | `protocol.bad_frame`（握手/首帧格式错误） | 停止；提示协议/客户端错误 |
| 4401 | `auth.failed`（token/设备认证无效） | 停止自动重试；重新配对/检查凭据 |
| 4403 | `auth.revoked`（设备已撤销） | 停止；提示设备已撤销 |
| 4408 | `auth.expired`（token 过期/服务端重启后未知） | 用设备密钥刷新 token 后重试一次，仍失败则停止 |
| 4426 | `protocol.version_mismatch` | 停止；提示升级客户端/服务端 |
| 4429 | `auth.rate_limited` | 退避，不立即重试 |
| 1008 | `permission.denied`（Origin/策略拒绝） | 停止；检查入口源/配置 |

正常关闭使用 1000/1001。认证 HTTP 辅助端点的错误使用 JSON 错误对象，不走本表。

---

## 4. 请求与结果

```json
{"v":1,"kind":"request","sessionId":"s-1","requestId":"r-1",
 "capability":"pty.v1","op":"create","viewId":"v-1","params":{"cwd":"~/project"}}
```

```json
{"v":1,"kind":"result","sessionId":"s-1","requestId":"r-1","ok":true,
 "result":{"instanceId":"pty-1","streams":{"output":{"streamId":"st-1","direction":"server->client","content":"pty.output","ack":"cumulative"}}}}
```

- request 可以带一个可选二进制 payload（例如小段终端输入、小文件内容），大小受 `maxPayload` 限制；超过时由能力定义为流。
- 请求可以并发、乱序完成；客户端不能假设不同请求的处理顺序。同一流内的帧严格有序。
- 长操作可直接返回结果，也可以用流报告进度；具体由能力契约定义。
- 连接断开时未返回的请求结果会丢失，客户端不得自动重放非幂等请求；见 §4.1。

### 4.1 幂等

- 有副作用的请求可带 `idempotencyKey`（客户端生成，建议 UUID），作用域为 Session 内的能力/操作。
- 幂等键的保存窗口与去重由能力实现/插件负责，平台只原样转发；能力在契约中声明哪些操作支持幂等。
- 断线重连后不要盲目重放非幂等请求；先按能力提供的查询操作确认结果，或让用户确认。丢失的请求以“结果未知”呈现，不伪装成失败。
- 只读请求（列表、查询、读取）天然幂等，可以安全重试。

---

## 5. 流（Stream）

流是**单向**、有序、可确认、可恢复的数据通道，对应根文档中的订阅/通道。流的成员如下：

- `streamId`：服务端分配的不透明标识。
- 方向：`server->client`（终端输出、文件下载、事件/进度）或 `client->server`（终端输入、文件上传）。
- 所属：Session + 能力 + 实例 + 可选的视图/目标；具体含义由创建该流的能力契约定义。
- `content`：能力定义的内容类型；payload 的编码与语义由能力解释。

一个能力操作可以在结果中用 `streams` 返回零个或多个流描述：

```json
"streams": {
  "output": {"streamId":"st-1","direction":"server->client","content":"pty.output","ack":"cumulative"},
  "input":  {"streamId":"st-2","direction":"client->server","content":"pty.input","ack":"cumulative"}
}
```

- 同一实例的多个 View 各自建立自己的流，因此各视图有独立的 `seq`、游标与缓存窗口（根文档 §5.4）。
- **新流自动附着**：能力操作结果 `result.streams` 中声明的新流，由内核在该 result 发送后自动附着到发起该请求的连接；客户端不需要再对这些新流调用 `stream.attach`。服务端必须保证包含流描述的 result 先于该流的任何 `frame` 写入发送队列；客户端收到 result 后注册流并设置处理回调。
- 流在连接断开后继续存在于服务端，直到其所属对象结束或保留期到期；客户端重连后按 §5.3 恢复。
- 新建流时，初始应该发 `reset` 还是 `snapshot` 由能力契约规定（例如终端新视图是“从现在开始”，文件监听可能需要一次快照）。

### 5.1 帧与序号

```json
{"v":1,"kind":"frame","sessionId":"s-1","streamId":"st-1","seq":42,
 "mode":"delta","content":"pty.output","digest":"..."}
```

后面跟二进制 payload（可为空）。

- `seq` 在每个流内从 1 开始，每帧加 1；`ack` 不占序号。
- 正常连接中接收方按 `seq` 严格递增应用帧；WSS 保证顺序。重连恢复后以 `stream.attach` 返回的 `fromSeq` 为准，低于期望序号的重复帧可忽略或拒绝，但不得重复应用。
- `mode`：
  - `delta`：增量，接收方在既有状态上应用。
  - `snapshot`：完整状态快照，接收方替换该流的既有状态。
  - `reset`：丢弃此前的状态；本帧及之后构成新的内容（本帧 payload 可以为空）。
  - `end`：流的最后一帧；之后不再有帧。可以携带最终结果或 `error`。
- 流的语义快照到底包含什么、增量如何合并，由能力契约定义；协议只负责标记和顺序。

### 5.2 确认与流控

- 接收方发送累计确认：

```json
{"v":1,"kind":"ack","sessionId":"s-1","streamId":"st-1","seq":42}
```

- `seq` 表示“已接收到并应用到的最后一帧”，接收方不得确认尚未应用的内容。
- 发送方对每个流维持一个未确认字节窗口（`limits.streamWindow`，暂定 256 KiB）。窗口用满时暂停该流的数据源；能力插件通过 Host API 感知背压，不能无限缓存。
- `ack` 本身不确认，也不占序号；WebSocket 本身可靠有序，不需要逐帧重传。若长时间窗口无法推进，按连接异常处理并走重连。
- 终端输入、文件接口同样有 `ack` 语义，避免丢字节或重复写入；具体流控参数由能力契约给出。

### 5.3 重连恢复

1. 连接层自动重连，重新握手、认证。
2. 客户端对每个仍然持有的流调用 `platform.v1/stream.attach`，携带 `streamId` 和 `cursor`（客户端视角最后已应用/最后已知被确认的序号）。
3. 服务端若仍保留该流且状态有效：
   - `server->client` 流：若客户端游标在缓存窗口内，服务端返回 `fromSeq = cursor + 1` 并补发 `seq >= fromSeq` 的帧（遵守 §5.1 的 `mode`），然后继续实时发送。
   - `client->server` 流：服务端是接收方，返回 `fromSeq = 服务端期望的下一个序号`（通常为已应用序号 + 1）；客户端从 `fromSeq` 开始重发尚未确认的帧，继续使用原序号。该流本身不向客户端补发数据帧。
4. 若流不存在、已过期或游标超出窗口：返回 `stream.expired`。客户端不得假设能重放或补发，应通过原能力操作重新建立流（能力契约定义此时是 `reset` 还是 `snapshot`）；不得把旧的未确认非幂等数据盲目重发到新流。
5. 客户端可以调用 `platform.v1/stream.detach` 主动退订；退订不等于停止实例。

服务端重启后流状态丢失，所有旧 `streamId` 失效；Session 元数据仍在，客户端需要重新建立流。服务端保留的流缓存是有界的原始帧/数据，不是业务快照。

### 5.4 平台保留操作（`platform.v1`）

| `op` | `params` | 结果 |
|---|---|---|
| `stream.attach` | `{ "streamId": "...", "cursor": 42 }` | `{ "attached": true, "fromSeq": 43 }`；失败返回 `stream.expired` / `stream.not_found` |
| `stream.detach` | `{ "streamId": "..." }` | `{}` |
| `workspaces.list` | `{}` | `{"workspaces":[{"workspaceId":"ws-...","label":"...","state":"available","scopes":["fs.read","pty.exec"]}]}`；见下文 |

- `fromSeq` 的含义取决于流方向：对 `server->client` 流，它是服务端接下来要发送的帧序号；对 `client->server` 流，它是服务端期望客户端接下来发送的帧序号。客户端不得假设它总是 `cursor + 1`。
- `cursor` 是客户端最后已应用/已知被确认的 `seq`；`0` 表示客户端尚未有进度。对 `server->client` 流，服务端校验游标是否在保留窗口内：高于已发送最大序号，或早于保留窗口最早可恢复帧的边界，返回 `stream.expired`。对 `client->server` 流，`fromSeq` 完全由服务端的 `appliedSeq` 决定（通常 `+1`），客户端游标不用于回退。
- 同一个流的新 `stream.attach` 会替换旧附着；旧连接此后的 ack 被忽略。客户端重连后对活跃流逐个 attach；同一流不要同时由两个连接消费。
- `stream.attach` 只恢复已有流，不创建新流；新流由能力操作创建，并在 result 中自动附着。
- `stream.detach` 只是退订，不停止实例；再次附着可以继续使用同一个流（在保留期内）。

- `workspaces.list` 只返回 `enabled` 工作区的客户端可见字段（`workspaceId`、`label`、`state`、`scopes`）；`state` 为 `available|missing|inaccessible`；默认工作区排最前，不返回 `hostRoot`、`pluginGrants`、`legacy` 或默认标志；scope 是工作区配置上限，执行仍以插件有效授权为准。详细字段/排序见 [workspaces.md](../server/workspaces.md) §6.1。
- P1 的顶层 `workspaceId` 与 `workspaces.list` 为向后兼容的增量字段/操作；P0 客户端不调用该 op，旧 `pty.v1/create` 可省略 `workspaceId`（默认工作区回退规则见 [workspaces.md](../server/workspaces.md) §6.2）。P1 客户端不兼容 P0 服务端。

> P0 的终端恢复策略（有界原始输出 + 越界重置）见决策 [0001](../decisions/0001-p0-baseline.md) §6；具体窗口与重置行为写进 `pty.v1` 契约。

### 5.5 管理保留能力（`platform.admin.v1`）

- `platform.admin.v1` 是 P1 保留 capability，由内核交给 AdminService，不经过插件；完整操作、字段、远程投影、role/开关限制和错误码见 [server/admin.md](../server/admin.md)。
- 默认 `[admin] remote = false`；只有 `admin` 角色且远程管理开启时在 `welcome.capabilities` 中列出并接受请求。非 admin 返回 `permission.denied`；admin 但远程关闭返回 `admin.remote_disabled`；远程调用本地专属 op/字段返回 `admin.local_only`。普通 Renderer/客户端不能把该能力当作插件扩展使用。
- 管理请求仍使用本协议信封；`sessionId` 必须为当前绑定 Session；不得携带二进制 payload；不新增独立管理 HTTP 路由/端口。

---

## 6. 数据包与文件块

- 文件内容、终端输出等大数据走流的 payload，不走 JSON 字段、不做 base64。
- 单个 payload 不超过 `limits.maxPayload`（暂定 64 KiB）。需要更大块时由能力切分。
- 文件块可在帧头带 `digest`（payload 的 SHA-256）供接收方校验；整文件的大小、路径、偏移与冲突策略在 `fs.v1` 中定义。
- 上传/下载的进度、取消、续传通过能力操作与流状态表达；P0 不另立 Job 消息类型。
- 小数据（小于内联阈值的读写结果、终端输入）可以走 request/result 的 payload；阈值暂定 64 KiB，与 `maxPayload` 一致。

协议的“数据包/分块/确认/保留”是通用能力；能力只需给出 `content` 类型和语义。平台负责校验、缓存、背压、确认和保留窗口；**不解释 payload**。

---

## 7. 错误模型

```json
{"v":1,"kind":"result","sessionId":"s-1","requestId":"r-1","ok":false,
 "error":{"code":"fs.not_found","message":"...","retryable":false,"details":{}}}
```

| 字段 | 说明 |
|---|---|
| `code` | 命名空间化的错误码，如 `protocol.version_mismatch`、`capability.unsupported`、`stream.expired`、`fs.permission_denied` |
| `message` | 面向人的说明；不保证稳定，不用于程序判断 |
| `retryable` | 同一请求稍后可能成功则为 true；但非幂等请求仍不得自动重放 |
| `details` | 可选结构化补充，由能力定义 |

平台级错误码至少包括：

- `protocol.bad_frame`、`protocol.unsupported`、`protocol.version_mismatch`
- `auth.failed`、`auth.expired`、`auth.revoked`、`auth.rate_limited`、`auth.invalid_request`
- `permission.denied`
- `capability.not_found`、`capability.unsupported`、`capability.version`、`capability.unavailable`
- `instance.not_found`、`instance.stopped`
- `stream.not_found`、`stream.expired`
- `admin.remote_disabled`、`admin.local_only`、`admin.invalid_request`、`admin.not_found`、`admin.conflict`（见 [admin.md](../server/admin.md)）
- `busy`、`conflict`、`quota.exceeded`、`unavailable`、`internal`

能力可以定义自己的前缀（如 `pty.*`、`fs.*`）。插件/能力缺失或版本不兼容必须返回明确错误，不得伪装成普通网络错误。

---

## 8. 心跳、重连与限制

- `ping` / `pong`：任一方可发，带 `requestId` 用于配对；心跳间隔/超时由 `welcome.limits` 的 `heartbeatIntervalMs` / `heartbeatTimeoutMs` 声明，暂定空闲 30 秒、发出 ping 后 10 秒未收到 pong 视为超时。
- 连接层自动重连；应用层只负责在重连后重新握手、附着流、处理 `reset/stream.expired`。重连不等于语义恢复。
- 连接断开时所有流对这条连接不可见，但服务端对象、实例、任务继续存在。
- 握手和认证超时后关闭；超过 `maxHeader`/`maxPayload` 的帧直接拒绝；单连接/单 Session 的并发流数有上限（具体数值在 server/config 文档定）。
- 资源限制是防护，不是业务配额；业务配额由能力契约与部署策略给出。

---

## 9. P0 暂定数值

| 项 | 暂定值 | 说明 |
|---|---|---|
| 协议版本 | 1 | 主版本不兼容即拒绝 |
| `maxHeader` | 64 KiB | 防止头部过大 |
| `maxPayload` | 64 KiB | 大对象切块发送 |
| 内联阈值 | 64 KiB | 超过走流 |
| `streamWindow` | 256 KiB 未确认字节/流 | 背压阈值 |
| 终端输出保留窗口 | 1 MiB/流（P0 默认每实例一个视图） | 决策 0001 §6 的澄清；细节在 pty/服务端流契约 |
| 空闲心跳 / pong 超时 | 30 秒 / 10 秒 | `welcome.limits.heartbeatIntervalMs` / `heartbeatTimeoutMs`，可配置 |

这些数值是 P0 起点，实测后调整，不影响信封结构。

---

## 10. 明确不在本文

- `pty.v1`、`fs.v1` 的实例、操作、参数、事件内容、错误码、配额、快照/恢复语义；
- 服务端内核与插件公之间的 Host API 传输格式（另见 server/、plugins/ 文档）；
- 配对、设备密钥、TLS 证书固定、token 生命周期的细节（见 security/、client/ 文档）；
- Extension 模式、WebView、声明式视图、effects；
- 压缩（压缩只作为带内容描述的可选扩展，后端协议不变）；
- 多 Session 调度与多客户端控制权；
- P1 管理操作细节（见 [server/admin.md](../server/admin.md)）、工作区字段与权限执行（见 [server/workspaces.md](../server/workspaces.md)）。

---

## 11. 下一步

能力契约已按本文写成：[pty.v1](../capabilities/pty/README.md)、[fs.v1](../capabilities/fs/README.md)；服务端与客户端初稿见 [server/README.md](../server/README.md)、[client/README.md](../client/README.md)。

后续：

1. 设计层的插件与安全初稿已见 [plugins/README.md](../plugins/README.md)、[security/README.md](../security/README.md)；PWA TLS 信任已确认采用 Tailscale HTTPS（[决策 0002](../decisions/0002-pwa-tls-trust.md)）。
2. 下一步评审设计并制定 P0 实现计划；随着实现反馈，回改本文件、能力契约与服务端/客户端设计；破坏性修改才升协议主版本。
