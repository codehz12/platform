# 0005 · 多工作区、权限 scope 与 P1 管理平面

| 项目 | 内容 |
|---|---|
| 状态 | **已确认（2026-12-19，用户确认 P1 方向）** |
| 日期 | 2026-12-19 |
| 范围 | P1：多工作区注册表、工作区 scope 与插件 grant、管理控制面（本地/回环/可选远程）以及相关协议/客户端/安全边界 |
| 相关文档 | [workspaces.md](../server/workspaces.md)、[admin.md](../server/admin.md)、[session.md](../server/session.md)、[storage.md](../server/storage.md)、[protocol/README.md](../protocol/README.md)、[permissions.md](../security/permissions.md)、[pairing.md](../security/pairing.md)、[network.md](../security/network.md)、[fs.v1](../capabilities/fs/README.md) |

> 本决策记录 P1 已确认的选择。字段级规范以 [server/workspaces.md](../server/workspaces.md) 与 [server/admin.md](../server/admin.md) 为准；P0 的单 Session、能力实例/客户端视图分离、本地 admin.sock 根管理面等基础原则继续有效。`pty.v1` 的 P1 工作区字段以本决策/workspaces.md 为准，`design/capabilities/pty/*` 随后单独对齐。

## 背景

P0 是单用户、单 Session、单 `workspaceRoot`：文件插件只开一个根，终端只在该根下选初始 `cwd`；配对设备同权，管理只经本机 CLI/admin.sock，插件是首方可信代码且没有沙箱。

P1 需要：

- 服务端配置多个工作区，并为每个工作区定义服务端权限范围（scope）；旧工作区保留为其中一个“高级/继续工作”选项，不默认把 `/` 暴露给客户端。
- 客户端按工作区选择创建终端/文件视图；文件插件按工作区提供多个文件实例，客户端用稳定工作区 ID 绑定文件视图。
- 插件只能访问被授予的工作区/scope；管理员可在服务端可视化配置工作区/插件权限并查看状态。
- Android 需要一键安装/更新插件；本机仍保留最终管理入口。
- 原生 Android 客户端后续可复用同一认证与管理通道，不另立服务端管理协议。

## 已确认决定

### 1. Workspace Registry 是运行时权威

- 新增服务端持久对象 **Workspace Registry**，保存在 `<stateDir>/workspaces.json`（schemaVersion 1，原子写，0600）；记录工作区 ID、label、宿主根路径、scope、enabled、legacy、时间戳、`revision`、默认工作区以及 `pluginGrants`。
- **旧 `state.json` v1 的 `workspaceRoot` 与 config 的 `workspaceRoot`/`[[workspaces]]` 只作首次迁移/种子**。持锁迁移时把旧根迁移为 `ws-legacy`（保留 P0 全量 scope），`sessionId` 不变；`state.json` 升 schemaVersion 2 且不再存 `workspaceRoot`；迁移前备份旧 state，写 registry 与写 state 之间崩溃可在下次启动幂等续完。
- registry 已是运行时权威后，配置中的 legacy/seed 不再合并、不形成第二权威；后续修改经本地 admin API/CLI（及本机 console）。`workspaceRoot` 不作为 P1 后的运行配置。
- `hostRoot` 只在服务端、插件 Host API 和本地完整管理投影可见；**客户端只收到 `workspaceId`、`label`、`state`、`scopes`；不收到宿主路径、pluginGrants、legacy 标记**。远程管理投影同样不返回 `hostRoot`。
- 工作区根路径只能在本地管理面变更；根路径变更/移除需要处理相关实例，文件不删除。`ws-legacy` 保留 P0 全部 `fs.read`/`fs.write`/`fs.delete`/`pty.exec`；新工作区默认保守（未显式给出 scopes 时仅 `fs.read`）。

### 2. 工作区 scope 与 plugin grant

- P1 固定 scope：`fs.read`、`fs.write`、`fs.delete`、`pty.exec`。操作映射见 [workspaces.md](../server/workspaces.md)。
- 工作区 `scopes` 是权限上限；`pluginGrants` 给插件授权（每个插件 × 工作区 × scope 子集）；**有效权限 = 工作区 scopes ∩ 插件 grant**。内置 `fs` 只得到 fs scope、`pty` 只得到 `pty.exec`；管理员可缩小 grant，任何 grant 不得超出工作区上限。
- 客户端展示 scopes 只用于 UI；所有权限在服务端/可信插件执行。内核校验工作区存在/禁用/插件 grant/实例工作区归属；fs/pty 插件按操作检查有效 scope。内核不解析 op，不能替代插件做 `fs.read`/`fs.write`/`fs.delete`/`pty.exec` 的逐操作判断。
- **不是 OS/文件系统沙箱**：插件与 `platformd` 同 UID；外部/恶意插件可绕过 Host API 直接读宿主文件、状态/配置、`admin.sock`，`pty.exec` 是完整用户 shell 可离开工作区目录。pluginGrants/workspace scopes 在 P1 只约束远程客户端与可信插件；第三方/市场插件必须先有独立沙箱（现有 [sandbox.md](../security/sandbox.md) 方向）才能被当作安全边界。

### 3. 协议、Host API 与客户端变更

- 请求信封新增可选顶层 `workspaceId`（`omitempty`）；它是平台级路由/授权标识，不是业务 payload。内核校验后原样转给插件；实例相关请求若带 `workspaceId` 必须与实例登记的工作区一致。P0 客户端省略时的兼容规则见下。
- 实例注册元数据增加 `workspaceId`：P1 的 `fs.v1`/`pty.v1` 实例必须携带；内核校验并供 admin 状态/监控聚合。admin 实例元数据只含 ID/capability/pluginId/workspaceId/注册时间等通用字段，不含 cwd、路径、终端内容或 payload。
- 新增平台保留操作 `platform.v1/workspaces.list`：向客户端返回 enabled 工作区的 `{workspaceId,label,state,scopes}`（state 为 `available|missing|inaccessible`；默认工作区排最前）；无 `hostRoot`。
- 新增保留 capability `platform.admin.v1`：仅 admin 设备、仅在 `admin.remote=true` 时出现在 welcome；由内核/AdminService 处理，不经过插件；操作细节见 [admin.md](../server/admin.md)。
- `fs.v1`：每个被授予且有效 fs scope 非空的工作区一个 `fs-...` 实例；`instances` 返回 `{instanceId,workspaceId,label,scopes}`；实例 ID 仍是运行时随机 ID，客户端文件 View 持久绑定 **`workspaceId` + 相对路径**，重连/插件重载时通过 `fs.instances` 重新解析 `instanceId`。不得向客户端返回根路径/宿主路径。
- `pty.v1`：`create` 通过顶层 `workspaceId` 选择工作区；初始 `cwd` 仍相对所属工作区；`list`/创建结果带 `workspaceId`；实例操作由内核按实例工作区校验，插件检查有效 `pty.exec`。P0 客户端省略 `workspaceId` 时插件可解析默认工作区（仅当授权允许），作为兼容路径。
- Host API 新增 `host.workspace.list` / `host.workspace.get`（仅返回调用插件被授予的工作区、有效 scopes 及插件内部所需的宿主根路径）；`host.session.get` 的 P1 结果只返回 `sessionId`（移除 `workspaceRoot`）；`host.instance.register` 增加 `workspaceId`。
- **插件版本影响**：Host API 的上述改动不保留 P0 双栈；P1 内置 `pty`/`fs` 插件版本从 `1.0.0` 升为 `1.1.0`，内核内置默认配置与握手期望同步；混用 P0 插件二进制会被握手校验禁用并报明确版本错误。回滚需整体回退发布集并按 [storage.md](../server/storage.md) 恢复 state 备份。
- 客户端持久布局 schema 升级：旧文件 View 迁移到 `ws-legacy`；新建终端/文件 View 选择工作区并绑定 `workspaceId`；与工作区无关的本地 UI 状态不变。
- **P0 兼容边界**：P1 服务端尽量让旧 P0 客户端继续使用默认工作区（`fs.instances` 默认工作区实例排最前、`pty.create` 省略 `workspaceId` 回退默认工作区），但这只在默认/legacy 工作区仍存在且被授权时成立；多工作区/scope 能力必须使用 P1 客户端。P1 客户端不兼容 P0 服务端。所有新增字段/op 为向后兼容的可选扩展。

### 4. 管理控制面与设备角色

- 抽出与传输无关的 **AdminService**（新 `internal/adminapi` 或等价 control 包）；本机 `admin.sock`（0600、同 UID、`platform` CLI）是始终存在的根管理面，覆盖配对、设备角色/撤销、工作区根/增删、插件安装/更新等全部本机管理操作。
- 新增可选 **loopback Web console**：由本机命令 `platform console` 在**临时回环端口**提供（不新增持久管理监听，不把 console 挂在 PWA/静态路径下，绝不通过 Tailscale Serve 暴露）；console 进程经 `admin.sock` 调用 AdminService；启动时生成一次性 token（放 URL fragment，不写日志），浏览器换取 `HttpOnly`/`SameSite=Strict` 会话 cookie，并校验 `Host`/`Origin`/CSRF。它属于本机管理员界面，可执行本机管理操作。
- 可选 **remote admin WSS**：复用现有认证 WSS 与 TLS，新增保留 capability **`platform.admin.v1`**；由配置 `[admin] remote = false` 默认关闭，只有设备角色 `admin` 才能调用。不新增独立管理端口/HTTP 路由。
- 设备角色：P0 已配对设备迁移为 `operator`（默认）；`admin` 必须由本机显式授予：`platform pair --admin`（本地生成带 admin 角色的配对码）和/或 `platform devices role <deviceId> operator|admin`（仅本地）。token 不携带角色 claim；每个 admin 请求从服务端设备记录读取当前角色，角色变更/撤销即时影响新请求。`welcome.role` 可作可选 UI 提示，不是授权依据。
- **仅本地允许**：生成配对码、添加/删除/改变工作区根路径、设置默认工作区、设备角色变更、设备撤销、插件仓库签名/信任根管理；远程 `platform.admin.v1` 调用这些操作返回 `admin.local_only`。远程允许：状态/监控读取、工作区读取、工作区 label/scope/enabled 更新（不含 root/default/增删）、plugin grants 读取/设置、插件列表/安装/更新/移除（委托插件管理器接口，包校验/信任策略属插件市场设计）、任务进度查询、实例元数据读取、设备/插件只读列表。远程未启用返回 `admin.remote_disabled`；非 admin 返回 `permission.denied`；未知 op 返回 `protocol.unsupported`。
- `admin.status`/监控不返回终端输入输出、文件内容、路径/cwd（本地完整投影仅工作区可含 `hostRoot`；远程投影不含）、token、配对码、密钥或包体；审计记录操作者/传输、方法、目标 ID 与结果，不记录上述秘密/内容。

### 5. 权限与安全后果（必须保留）

- 本机 admin.sock/CLI 与 `platform console` 是主机管理员信任根；同 UID 插件在无沙箱时也可访问它们。loopback console 的 token/cookie 只防远程/CSRF，不防同 UID 本机恶意进程。
- 远程 admin 设备可安装/更新插件（在服务用户下执行代码）；默认关闭，显式开启且需 admin 角色。设备被盗时按设备撤销处理（本机）。原生 Android 客户端未来复用同一 WSS/`platform.admin.v1` 与角色模型，可用 Android Keystore/证书固定，不改变服务端权限。
- 无插件沙箱前，不得将第三方/不可信插件纳入权限声明为“按工作区受限”的承诺；第三方插件上线/插件市场必须先落沙箱/独立 UID/挂载授权等边界。

## 实施阶段与测试要求（P1）

### 阶段 1：registry + 迁移 + 选路

- 新增 workspace registry 包/持久化、config `[[workspaces]]` 种子、state v2 迁移（备份、幂等、旧根校验）；Host API workspace.list/get、session.get 调整、instance.register workspaceId；`fs` 多实例、`pty` 工作区选择；`platform.v1/workspaces.list`；客户端工作区选择与按 `workspaceId` 持久绑定；内置插件版本/握手期望升至 1.1.0。
- 测试：registry 字段/唯一性/路径校验；P0→P1 迁移（包含写完 registry 后、写 state 前崩溃的幂等续做；备份 0600；缺根/损坏拒绝）；legacy 全 scope；多工作区 `fs.instances`/list/read；pty 在两个工作区创建且 cwd 相对；省略 `workspaceId` 回退默认；Host API unauthorized/unknown workspace；旧 P0 客户端默认工作区兼容；所有客户端结果/错误不含 hostRoot；客户端文件 View 经 workspaceId 在 fs 重载后重绑；布局迁移 `ws-legacy`。

### 阶段 2：scope + plugin grants + 本地管理读取/CLI

- scope 词汇、工作区 scopes、pluginGrants、有效 scope 计算与 persisting；kernel/插件执行点；本地 admin API/CLI 的工作区 CRUD、scopes/grants、status、instances.list；scope-aware 客户端 UI；scope/禁用/根变更的实例/流处理与 fs 插件重载规则。
- 测试：fs read-only 拒绝 write/delete、pty 无 exec 拒绝；grant 越界/缩小/插件子集；未知/越权 workspace 与跨 workspace 实例拒绝；禁止/移除后新请求、流关闭；workspace 根缺失状态；`os.Root` 路径/符号链接越界回归；错误/日志/审计/客户端响应脱敏；root/label/scopes 更新后的 revision 与权限生效。

### 阶段 3：AdminService + 角色 + console + remote WSS

- AdminService 抽取与本地 adminrpc adapter；设备 role 迁移/管理；`platform console` 临时回环 console 与一次性 token/session；`platform.admin.v1` 配置开关、admin 角色校验、远程投影与 local-only 方法拒绝；`welcome.role`/capability 列表；审计。
- 测试：旧设备 operator；operator/admin 权限；角色变更/撤销即时；remote disabled；`admin.local_only`/`admin.remote_disabled`/`permission.denied`；remote 无 hostRoot；console 仅 127.0.0.1 临时端口、一次性 token、cookie/Origin/CSRF、无持久监听、无 Serve 暴露；日志/审计无 token/路径/内容；同 UID 插件限制作为已记录边界。

### 阶段 4：插件管理 job 接口与 Android 管理端

- AdminService 暴露插件管理器接口的 list/install/update/remove + job 进度（插件包签名、权限审批、仓库信任由插件市场设计，不在本决策范围）；远程 admin 可调用；原生 Android/PWA 管理视图复用 `platform.admin.v1`。
- 测试：一键安装/更新 job（成功/失败/幂等/进度/单飞）；仅 admin 且 remote 开启；取消/超时语义由插件管理器定义；无隐藏本地方法可被远程调用；工作区/插件 grant 变更后的二次授权；远程管理 E2E（operator 不可见且服务端拒绝）。

> 其他跨文档：`design/capabilities/pty/*`、`design/plugins/*`、`design/client/*`、`design/decisions/README.md`、`design/plan/*` 的 P1 对齐由对应责任方后续完成；本轮只落上述决策与规范文档。
