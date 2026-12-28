# 服务端 Host API

| 项目 | 内容 |
|---|---|
| 状态 | P0 基础 + P1（2026-12-19）workspace/session 变更 |
| 日期 | 2026-12-19 |
| 相关文档 | [rpc.md](rpc.md)、[workspaces.md](../workspaces.md)、[kernel.md](../kernel.md)、[fs.v1](../../capabilities/fs/README.md)、[决策 0005](../../decisions/0005-workspaces-scopes-and-admin-plane.md) |

Host API 是内核提供给服务端插件的受控服务。P1 的最小集合：**流、实例注册、Session 信息、工作区信息**。插件不直接接触客户端连接、不直接写协议帧、不跨插件访问数据。

调用方式见 [rpc.md](rpc.md)：插件通过本地 RPC 发 `request`，方法名以 `host.` 开头；参数/结果/错误使用该文档的帧与错误格式。P1 的 Host API 是**不兼容变更**：`host.session.get` 不再返回 `workspaceRoot`，插件改用工作区方法；内置 `pty`/`fs` 插件版本升至 `1.1.0`，P1 内核只接受配套版本（见 §版本）。

## 方法

> 状态说明（2026-12-28）：本文覆盖 P1 核心方法；`host.webapp.register` / `host.webapp.unregister` 由 Wave 3/5 增加，文档见 [../webapps-plugin.md](../webapps-plugin.md) §3.2，公共汇总见 [docs/host-api.md](../../../docs/host-api.md)。


### `host.session.get`

获取当前插件所服务 Session 的身份信息。

- **params**：无。
- **result**：`{"sessionId":"..."}`
- P1 结果**不再包含 `workspaceRoot` 或工作区宿主路径**；插件必须通过 `host.workspace.list/get` 获取被授权工作区。Session 的边界见 [../session.md](../session.md)。
- 插件只服务默认 Session；以后支持多 Session 时，此方法需要明确作用域，不默认“取任意 Session”。

### `host.workspace.list`

获取**调用插件被授予**且 enabled 的工作区及其有效 scope；供插件初始化/重载建立实例和校验权限。

- **params**：无。
- **result**：

```json
{"workspaces":[
  {"workspaceId":"ws-legacy","label":"Workspace",
   "root":"<workspace>","state":"available",
   "scopes":["fs.read","fs.write","fs.delete"],"default":true}
]}
```

- `scopes` 是**该插件在当前工作区的有效 scope**（`workspace.scopes ∩ pluginGrants[pluginId][workspaceId]`），不是全局上限；未授权或交集为空的工作区不返回。
- `root`/`default` 仅供插件内部使用；插件不得把 `root` 放入客户端结果、payload、日志或错误消息；客户端路径/结果必须相对工作区。
- `state` 为 `available|missing|inaccessible`（探测规则见 [../workspaces.md](../workspaces.md) §5）；插件可跳过不可用根并在后续按当前授权/状态恢复。
- `default:true` 标识服务端默认工作区（兼容旧客户端省略 `workspaceId` 的请求）；P1 最多一个默认工作区。

### `host.workspace.get`

获取单个工作区的有效授权/根信息。

- **params**：`{"workspaceId":"ws-legacy"}`
- **result**：同 `host.workspace.list` 的单个对象。
- **错误**：未知、disabled、未授权或插件 grant 为空 → `permission.denied`（不区分、不泄露存在性）；畸形参数 → `protocol.bad_frame`。插件应在创建实例/执行操作前使用当前授权，不能缓存越过 registry revision 的权限结论（见 §权限）。

### `host.instance.register`

把一个能力实例登记到内核的路由/清理注册表。插件应在实例创建成功、返回创建结果**之前**调用；创建失败不需要注册。

- **params**：`{"capability":"pty.v1","instanceId":"...","workspaceId":"ws-legacy"}`
- **result**：`{}`
- `workspaceId` 对 P1 的 `pty.v1`/`fs.v1` **必填**；内核校验工作区存在、enabled、本插件有 grant/有效 scope，并记录 `workspaceId` 与 `registeredAtMs`。未来非工作区能力可省略；未知/未授权工作区返回 `permission.denied`，参数/缺少必填返回 `protocol.bad_frame`。
- 内核知道调用方插件、绑定 Session；会校验该 `capability` 确实由本插件提供。ID 在同一插件内必须唯一；重复注册返回 `instance.exists`。
- 注册表只保存身份/归属/工作区/注册时间等路由元数据，不保存终端尺寸、进程号、文件路径等业务状态。

### `host.instance.unregister`

实例不再存在时注销。应在实例结束/停止的清理路径中调用；插件崩溃时由内核代为注销全部实例。

- **params**：`{"instanceId":"..."}`
- **result**：`{}`
- **错误**：`instance.not_found`（未知或不属于本插件）；`permission.denied`（越权）。
- 注销会使该实例从内核路由表移除，并关闭/结束该实例上尚未结束的流（细节见 [../streams.md](../streams.md)）。已经正常 `end` 的流仍可在保留期内按游标恢复，但不能再为这个实例创建新流或接受新请求。

### `host.stream.open`

创建一条流，返回服务端分配的 `streamId`。插件随后把流描述放进能力操作的结果（`result.streams`），客户端才会得到它。

- **params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `capability` | string | 是 | 流所属能力（必须是本插件提供的能力） |
| `instanceId` | string | 否 | 关联实例；提供时必须已注册且属于本插件 |
| `direction` | string | 是 | `server->client` 或 `client->server` |
| `content` | string | 是 | 默认内容类型，如 `pty.output`、`fs.chunk` |
| `retentionBytes` | int | 否 | 期望的保留字节上限；内核按策略截断，P0/P1 默认上限 1 MiB |

- **result**：`{"streamId":"st-..."}`
- **错误**：`capability.not_found`、`instance.not_found`、`permission.denied`、`internal`。
- 实例的 `workspaceId` 由注册表关联；流继承该关联。插件不能为无权限工作区的实例开流。
- 流不绑定 View；同一条流同一时刻只服务一个客户端连接（`stream.attach` 会替换旧附着）。
- 预览/内容快照/业务语义全部由能力契约定义，Host API 只创建空流。

### `host.stream.write`

向一条 `server->client` 流提交一个客户端可见的帧。内核分配 `seq`、写入缓存并（在窗口允许时）发给客户端；返回表示**内核已接受该帧**，不是客户端已确认。

- **params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `streamId` | string | 是 | 打开的 `server->client` 流 |
| `mode` | string | 是 | `delta` / `snapshot` / `reset` / `end` |
| `content` | string | 否 | 覆盖该帧的内容类型；省略用流默认 content |
| `digest` | string | 否 | payload 的 SHA-256（hex）；文件块等使用 |
| `error` | object | 否 | 仅允许和 `mode:"end"` 一起使用；结束帧携带错误 |

- **payload**：帧数据，可为空；长度不得超过客户端协议 `limits.maxPayload`（64 KiB）。插件负责切块；内核不再拆分。
- **result**：`{"seq":42}`（内核分配的序号）。
- **错误**：`stream.not_found`、`stream.closed`（已结束/已过期）、`stream.wrong_direction`（对 `client->server` 流写入）、`permission.denied`、`internal`。
- **背压**：当该流的保留缓存已满时，调用会等待（由内核挂起请求，直到客户端 ack 释放空间、流过期或关闭）；这是正常的流控，不是错误。插件不能假设它立即返回，也不能无界并发堆积写请求。
- **结束**：`mode:"end"` 成功后该流不再接受 `write`；插件可以释放自己的流状态。结束帧的内核缓存仍按保留策略保存，客户端重连后可补发直到 ack 或过期。

## 版本与兼容

- **P1 内置插件版本/握手期望：`1.1.0`**（P0 为 `1.0.0`）。`host.session.get` 的返回变化与 `host.instance.register` 的必填 `workspaceId` 属破坏性 Host API 变更；P1 内核不提供 P0 双栈。混用 P0 插件二进制时握手版本不符 → 插件被禁用并记录明确错误（相关能力 `capability.version`/不可用），不静默降级。
- P1 的 `pty.v1`/`fs.v1` 能力 ID不变；其 P1 工作区字段/scope 语义以 [决策 0005](../../decisions/0005-workspaces-scopes-and-admin-plane.md) 与 [../workspaces.md](../workspaces.md) 为准（pty 子文档随后对齐）。
- 回滚必须整体恢复旧发布集与 state 备份；不要让旧插件连接 P1 内核。

## 明确不在 P1 Host API

- 通用 KV/文件存储 API、包/分块持久化、检查点/快照存储（P1 由插件数据目录 + 临时状态解决）。
- 事件总线、定时器、审计上报、权限申请/运行时审批。
- 设备/串口授权、网络访问控制、剪贴板/通知等（终端/文件 P1 不需要这些服务端宿主能力）。
- 插件之间的直接调用。
- 客户端连接管理、直接写客户端协议帧。
- 管理面/AdminService 方法（管理不通过插件 Host API）。

这些能力在后续引入第三方插件、Agent Tool Bridge、串口等时，再按最小权限原则扩展 Host API；插件沙箱/独立 UID/挂载授权是第三方插件按 workspace 权限隔离的前提。

## 权限与错误约定

- 内核按调用连接/插件身份校验能力、实例归属、工作区存在/enabled/插件 grant；插件只能拿到被授予工作区的有效 scope/根，不能拿到其他工作区（更不发送给客户端）。
- **Host API 不执行操作级 scope 判定**：`fs`/`pty` 插件按当前有效 scope 检查每个操作（scope 变更可能在插件运行中发生，不能依赖启动时缓存）。内核无法解析 op/params，不能替代插件。
- 插件返回的错误对象与客户端协议同构：`{code, message, retryable, details?}`；消息不含主机绝对路径、内部堆栈或 payload；所有公开路径均相对工作区。
- `host.stream.write` 被背压延迟属于正常流控；若流被 `stream.detach` 长期无连接、被内核过期或被实例注销，内核应以 `stream.closed` 结束挂起的写入，插件清理本地状态。
- 插件收到内核的 `plugin.stream.closed` notice 后必须停止对该流的使用；后续 `host.stream.write` 返回 `stream.closed`。
- 插件不能通过 Host API 拿到其他 Session/其他插件的数据；P1 只有一个 Session，但接口按 Session 作用域设计。
- P1 插件是首方可信代码；Host API 的 workspace 授权不是对同 UID 恶意插件的安全边界（见 [workspaces.md](../workspaces.md) §8、[sandbox.md](../../security/sandbox.md)）。
