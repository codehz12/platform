# 内核控制平面

| 项目 | 内容 |
|---|---|
| 状态 | P0 基础 + P1（2026-12-19）工作区/角色/管理能力路由更新 |
| 日期 | 2026-12-19 |
| 相关文档 | [workspaces.md](workspaces.md)、[admin.md](admin.md)、[session.md](session.md)、[streams.md](streams.md)、[plugins/rpc.md](plugins/rpc.md)、[protocol/README.md](../protocol/README.md) |

内核（Kernel/Gateway）是服务端的单一控制平面。它把客户端协议翻译成对插件的本地调用，并把流交给流管理器；**它不理解能力的 `op`、`params` 和 payload**。本文只讲控制路径；流细节见 [streams.md](streams.md)，Session 见 [session.md](session.md)，工作区见 [workspaces.md](workspaces.md)，管理面见 [admin.md](admin.md)。

## 职责清单

- 接受客户端 TLS/WSS 连接，完成协议握手（`hello`/`welcome`），把连接绑定到默认 Session；`welcome` 可带可选的设备 role 提示（仅 UI，不是授权依据）。
- 校验信封与版本；识别 `platform.v1` 平台操作、保留 capability `platform.admin.v1` 与能力请求。
- 按 `capability` 找到插件提供者，按 `instanceId`/`workspaceId` 校验会话、实例与工作区授权，转发请求并返回结果。
- 处理 `platform.v1/stream.attach`、`stream.detach`（委托流管理器）与 `platform.v1/workspaces.list`。
- 把 `platform.admin.v1` 请求交给 AdminService，并按设备 role/`[admin] remote` 做入口校验；不经过插件。
- 维护实例注册表（路由必需的元数据，含 `workspaceId`）、Workspace Registry 的运行视图和插件能力注册表。
- 维护插件进程：启动、握手、健康监测、崩溃清理与重启。
- 做 P1 权限边界：已认证连接、Session 绑定、设备 role（admin 能力）、工作区存在/enabled/插件 grant、能力存在且插件可用、实例归属；记录控制平面日志。
- 统一错误映射与并发/超时策略；不替插件重试非幂等操作。

## 连接与 Session 绑定

1. 连接层完成 TLS 与认证后，客户端发送 `hello`，内核返回 `welcome`。
2. `welcome` 绑定一个默认 Session（P1 仍只有一个），返回 `sessionId`、当前健康插件的 `capabilities` 和 `limits`。可选 `welcome.role`（`operator|admin`）仅作 UI 提示；`platform.admin.v1` 只有在设备当前为 `admin` 且 `[admin] remote=true` 时才出现在 `welcome.capabilities`。
3. 连接断开后，Session、实例和流继续存在（流保留按 [streams.md](streams.md) 的规则）；连接层重连会建立新连接并重新绑定同一 Session。
4. 同一 Session 允许多个已认证连接；内核不做“单控制端”互斥。P1 所有 `operator`/`admin` 设备可访问全部 enabled 工作区（受 scope/plugin grant 约束）；按设备的工作区 allowlist 不在 P1。设备 role 每次从服务端设备记录读取，welcome 提示不是授权依据。
5. 管理能力 `platform.admin.v1` 的远程权限/开关见 [admin.md](admin.md)；本机 admin.sock/CLI 不经此 WSS 能力。

`hello` 的具体认证材料与错误码由安全文档定义；内核只要求连接在进入请求阶段前已经通过认证。

## 请求路径

```text
收到 request
 ├─ 校验帧/信封/协议版本/sessionId
 ├─ capability == "platform.v1" ？──▶ 内核平台操作
 │     ├─ stream.attach / stream.detach
 │     └─ workspaces.list（客户端工作区发现，无 hostRoot）
 ├─ capability == "platform.admin.v1" ？──▶ AdminService
 │     ├─ 重新确认设备仍存在/未撤销/role==admin
 │     ├─ remote 关闭 → admin.remote_disabled；operator → permission.denied
 │     ├─ remote 调本地专属 op/字段 → admin.local_only
 │     └─ 允许的 op 按 admin.md 执行
 └─ 否
     ├─ 查能力提供者：无 → capability.not_found
     ├─ 插件不健康 → capability.unavailable
     ├─ 有 workspaceId 或 instanceId：
     │    ├─ 校验工作区存在/enabled/插件 grant；实例属于本 Session/插件且 workspaceId 一致
     │    ├─ 未知/禁用/未授权/不匹配 → permission.denied
     │    └─ instance 不存在/不属于 → instance.not_found
     ├─ 通过本地 RPC 调 plugin.request（带 sessionId、workspaceId、viewId/target 等原始字段）
     └─ 收到结果 → 回传 result；本地 RPC 失败 → 映射为能力不可用/内部错误
```

- 内核只校验它理解的字段：帧格式、`v`、`kind`、`sessionId`、`capability`、`op` 是否存在、`workspaceId`、`instanceId` 归属、`requestId` 等；`params` 与 payload 原样转发。内核不解析 op/params，不判定 `fs.read`/`fs.write`/`fs.delete`/`pty.exec` 等操作级 scope。
- **工作区校验**：请求带顶层 `workspaceId` 时校验已知、enabled、插件有该工作区 grant；带 `instanceId` 时查实例元数据并用其 `workspaceId` 做同样校验；两者都给时必须指向同一工作区，否则 `permission.denied`。实例不存在/不属于 Session/插件仍为 `instance.not_found`。旧 P0 客户端省略 `pty.create` 的 `workspaceId` 时，由 pty 插件按默认工作区（须在其 grant 内）兼容解析；新客户端应显式传。
- **插件授权**：找 capability 插件后，按其 `pluginId` 与工作区校验 `pluginGrants`；P1 只允许可信内置插件。请求没有 `workspaceId` 且没有 `instanceId`（例如 `fs.instances`、`pty.list`）由插件按授权过滤返回。
- **操作级 scope** 由插件执行：`fs` 插件检查实例工作区的有效 `fs.*` scope，`pty` 插件检查 `pty.exec`；错误码按能力契约（fs 为 `fs.permission_denied`）。内核无法也不应该解析业务参数替代。
- `result.streams` 是协议级字段：内核读取其中的新流描述并把它们自动附着到发起请求的连接（见 [streams.md](streams.md)），不读取/解析其他 `result` 业务字段。
- `op` 是否是合法操作、参数是否合法、错误码如何定义，全部由插件/能力契约负责；未知 `op` 由插件返回能力错误（内核不猜测）。
- `viewId` 与 `target` 对内核是不透明标签，只随请求转发（以及用于日志/诊断），不持久化。
- 请求之间不保证执行顺序；同一流内帧的顺序由流管理器保证。插件可自行序列化领域操作。

### 并发与超时

- 一条连接上的多个请求可以并发在途；本地 RPC 按 `requestId` 关联结果。
- 一个 `plugin.request` 在插件处理期间可能反过来发起 Host API 调用（如 `host.stream.open`）；内核必须能同时处理双向请求，不能阻塞在等待插件结果上。这一点在 [plugins/rpc.md](plugins/rpc.md) 中也有约定。
- 控制请求有可配置的软超时（暂定 30 秒）；超时返回 `unavailable`，`details.reason = "timeout"`。超时**不代表插件没执行**，客户端不得自动重放非幂等请求；插件仍可完成并在之后通过流/查询体现结果。
- 连接断开不会自动取消已转发的插件请求；结果收不到时客户端按“结果未知”处理。
- 管理操作/权限变更的并发与 job 规则见 [admin.md](admin.md)；管理请求不自动重放非幂等操作。

### 幂等

- `idempotencyKey` 原样转发给插件；去重窗口和结果缓存由插件/能力实现负责（协议 [§4.1](../protocol/README.md)）。
- 内核不按 `idempotencyKey` 缓存结果，也不自动重发请求；插件崩溃重启后其去重窗口丢失，客户端应按能力契约先查询再决定是否重试。

## 能力注册与插件

- 插件在内核启动时由插件宿主拉起；握手时声明 `pluginId`、版本、支持的能力 ID。
- 内核有一份内置的“能力 → 首方插件”配置；握手声明与配置不一致、缺少能力、版本不符时，**禁用该插件并给出明确错误**，不做自动降级。P1 内置 `pty`/`fs` 插件版本/握手期望为 `1.1.0`；P0（1.0.0）插件二进制不兼容 P1 Host API，必须随发布集替换。
- 只有健康且握手成功的插件出现在 `welcome.capabilities` 中；健康插件后续崩溃时，在重启恢复前请求返回 `capability.unavailable`。已配置但因握手/版本不符被禁用的能力在请求时返回 `capability.version`（从未配置的能力才是 `capability.not_found`）；两种错误都必须明确，不伪装成网络错误。
- 同一能力 P1 仍只允许一个提供者；冲突时禁用后启动的插件并记录错误。
- 插件生命周期、重启与能力不可用处理见 [plugins/README.md](plugins/README.md)。

## 实例注册表

内核保存的实例元数据仅限于路由和清理所需：

| 字段 | 说明 |
|---|---|
| `instanceId` | 插件生成的不透明 ID；在插件内唯一 |
| `sessionId` | 归属 Session |
| `capability` | 实例所属能力（如 `pty.v1`、`fs.v1`） |
| `pluginId` | 提供者插件 |
| `workspaceId` | 实例所属工作区；P1 `fs.v1`/`pty.v1` 必填，未来非工作区能力可省略 |
| `registeredAtMs` | 内核在注册时记录，供 admin 监控；不含业务数据 |

- 插件创建实例后、返回创建结果前调用 `host.instance.register`（P1 带 `workspaceId`）；内核校验工作区存在/enabled/插件 grant，并记录实例。不再存在时调用 `host.instance.unregister`。
- 注册表不保存实例的领域状态（进程号、路径、尺寸、退出码等由插件持有）；不提供包含 cwd/路径的客户端枚举。`fs.instances`/`pty.list` 由插件按授权过滤；admin 的 `instances.list` 仅返回上表通用元数据（见 [admin.md](admin.md)）。
- 带 `instanceId` 的请求先查注册表；如果请求没有 `instanceId`（如 `create`、`list`、`instances`），内核不强制。缺少 `workspaceId` 的 `pty.create` 的 P0 兼容由 pty 插件处理（见 [workspaces.md](workspaces.md) §6.2）。
- 插件崩溃或退出时，内核注销它的全部实例，并按 [streams.md](streams.md) 清理相关流。
- `host.instance.unregister` 不阻止已正常 `end` 的流在保留期内继续被游标恢复；它只禁止新请求/新流并关闭仍未结束的流，详见 [streams.md](streams.md)。

## 权限边界（P1）

P1 的权限边界是应用层授权，不是 OS 沙箱：

- 连接必须先认证，且只能操作自己绑定的 Session。
- 请求的能力必须存在且插件健康；带 `instanceId` 的请求必须在注册表中且属于该 Session/该插件；工作区必须存在、enabled、在插件 grant 内；安装的 scope 还必须由可信插件按操作检查。
- 设备 role 只决定管理面能力（`platform.admin.v1`）与 UI 提示；P1 不按设备限制工作区访问（所有已配对 operator/admin 设备可见全部 enabled 工作区，受 scope 约束）。配对码/设备角色/撤销等管理只在本机见 [admin.md](admin.md)。
- **无插件沙箱**：插件与 platformd 同 UID，可绕过 Host API 直接读宿主文件/状态/配置/admin.sock；`pty.exec` 启动的 shell 可离开工作区。`workspaceId`、plugin grant、workspace scope 不能阻止恶意/被攻陷插件；外部/第三方插件上线前须按 [sandbox.md](../security/sandbox.md) 做隔离。内核/内置插件只在可信前提下执行检查。
- 内核记录结构化控制平面日志（连接/握手结果、插件启停、实例注册/注销、工作区授权拒绝、admin 操作摘要、流过期/清理）；不记录 payload、文件内容、终端输入、hostRoot、token/配对码。审计字段扩展见安全文档与 [admin.md](admin.md)。
- 多 Session、操作级审批、Agent Tool Bridge、细粒度多用户权限属后续项；不要在 P1 假装已有。

## 平台操作与保留能力

内核直接处理 `capability: "platform.v1"` 的保留操作，不经过插件：

- `stream.attach`：按协议 [§5.3/§5.4](../protocol/README.md) 恢复已有流；返回 `fromSeq` 或 `stream.expired`。
- `stream.detach`：退订/解除当前连接对流的消费；不停止实例（文件下载等能力可在契约中定义为暂停/丢弃其流状态）。
- `workspaces.list`：返回 `enabled` 工作区的 `{workspaceId,label,state,scopes}`（默认工作区排最前）；无 `hostRoot`/插件 grant/legacy/默认标志；见 [workspaces.md](workspaces.md) §6.1。
- 其它未定义的 `platform.v1` 操作返回 `capability.unsupported`。

保留 capability `platform.admin.v1` 由内核交给 AdminService（不是插件能力）；远程开关、role 校验、本地专属操作拒绝、远程投影和审计见 [admin.md](admin.md)。

## 错误映射

| 情况 | 返回给客户端 |
|---|---|
| 信封/协议格式错误 | `protocol.bad_frame` / `protocol.unsupported` |
| 协议版本不匹配 | `protocol.version_mismatch`（握手阶段关闭） |
| 能力没有提供者 | `capability.not_found` |
| 插件未运行/崩溃/重启中/请求超时 | `capability.unavailable` |
| 能力版本不支持（插件声明不匹配） | `capability.version`（启动时禁用插件并记录） |
| 工作区未知/禁用/插件未授权/`workspaceId` 与实例不匹配 | `permission.denied`（不泄露存在性） |
| 实例未注册/已注销/插件已重建/不属于该 Session | `instance.not_found` |
| 操作 scope 不足（插件判定） | 插件能力错误（fs 为 `fs.permission_denied`） |
| admin 能力未开启/本地专属/role 不足 | `admin.remote_disabled` / `admin.local_only` / `permission.denied`（见 [admin.md](admin.md)） |
| 插件返回的能力错误 | 原样保留（如 `pty.invalid_size`、`fs.not_found`） |
| 本地 RPC 协议错误、内部异常 | `internal`（`message` 可读，细节写日志） |

`capability.unavailable` 表示“能力提供者暂时不可用”；插件重启后能力恢复，但旧实例不会恢复。客户端应让相关视图进入错误/待重建状态，而不是把它当作普通网络抖动。

## 启动与关闭

**启动顺序**：加载配置与状态/设备记录 → 校验/迁移 state v1 与 `workspaces.json` 并加载 Workspace Registry（缺失根只标状态，registry 损坏/不一致拒绝）→ 若默认 Session 不存在则创建 → 启动插件宿主与首方插件（Host API 注入 WorkspaceRegistry）→ 等待握手/能力注册 → 打开客户端监听并接受连接。任一必需插件握手失败时，服务端仍可启动，但该能力不可用并在状态/日志中明确报告；无授权工作区时插件仍应可健康启动，只是无实例/工作区操作被拒。

**关闭顺序**：停止接受新连接 → 通知客户端或直接关闭连接 → 停止插件宿主（先请求优雅关闭，超时后终止）→ 清理流、释放实例、写回 Session 元数据（如变更）→ 释放锁。服务端重启后 Session ID、Workspace Registry 与设备记录保留；PTY、文件实例（逻辑）和所有流状态丢失，客户端需要重新建立（文件 View 按稳定 `workspaceId` 重新解析 instanceId；终端按备份 instanceId 重 attach 或新建）。
