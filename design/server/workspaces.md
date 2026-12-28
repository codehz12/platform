# Workspaces 与权限范围

| 项目 | 内容 |
|---|---|
| 状态 | P1 规范（与 [决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md) 配套） |
| 日期 | 2026-12-19 |
| 范围 | 服务端工作区 registry、scope/plugin grant、Host API、能力选路、持久化/迁移与安全边界 |
| 相关文档 | [决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md)、[admin.md](admin.md)、[session.md](session.md)、[storage.md](storage.md)、[kernel.md](kernel.md)、[host-api.md](plugins/host-api.md)、[protocol](../protocol/README.md)、[fs.v1](../capabilities/fs/README.md)、[permissions.md](../security/permissions.md) |

本文是 P1 工作区与权限语义的规范来源；管理操作和远程投影见 [admin.md](admin.md)，字段级协议/能力细节见协议与各能力文档。

## 1. 对象与归属

- **Workspace** 是服务端配置的工作根：一个宿主目录、一组允许的 scope、label 和一个稳定的 `workspaceId`。它是平台控制面对象，不是 Session、不是 View、也不是工作区快照。工作区文件仍由磁盘真实文件系统持有；平台不复制、不备份、不同步。
- **Workspace Registry** 是全局的服务端 registry（不按 Session/设备划分）；P0 的默认 Session 仍只有一个，多 Session 不在 P1。一个 Session 可以创建/使用多个已授权工作区上的实例。
- **Capability Instance**（P1 的 `fs`、`pty`）归属 Session + 工作区（`workspaceId`）+ 提供插件；`fs` 每个被授予的工作区一个实例，`pty` 的每个实例绑定创建时选择的工作区。
- 工作区根路径 `hostRoot` 仅服务端/本地管理/插件可见；客户端只能看到 `workspaceId`、`label`、`state`、`scopes`。View、布局、文件路径选择仍是客户端本地状态，不属于工作区对象。

## 2. Registry 字段与约束

`<stateDir>/workspaces.json`（0600，原子写；schema 1）：

```json
{
  "schemaVersion": 1,
  "revision": 1,
  "defaultWorkspaceId": "ws-legacy",
  "workspaces": [
    {
      "workspaceId": "ws-legacy",
      "label": "Workspace",
      "hostRoot": "<workspace>",
      "scopes": ["fs.read", "fs.write", "fs.delete", "pty.exec"],
      "enabled": true,
      "legacy": true,
      "createdAtMs": 1766000000000,
      "updatedAtMs": 1766000000000
    }
  ],
  "pluginGrants": {
    "fs": {"ws-legacy": ["fs.read", "fs.write", "fs.delete"]},
    "pty": {"ws-legacy": ["pty.exec"]}
  }
}
```

约束：

- `schemaVersion` 必须为 `1`；未知版本/损坏/无法解析时拒绝启动，保留现场，不重建/覆盖。
- `workspaceId` 不可变、全局唯一，格式 `^ws-[a-z0-9][a-z0-9-]{0,62}$`；旧工作区固定为 `ws-legacy`。不得由宿主路径推导。`label` 非空、长度受控、按文本展示；可改。
- `hostRoot` 必须是绝对路径、`filepath.Clean` 后不存在 NUL；创建/迁移时必须是存在目录且可被服务用户打开为 `os.Root`；同一 `workspaceId` 的根路径仅在本地管理面变更（见 §5）。重名/同规范化根路径拒绝。
- `scopes` 是 §3 枚举的子集；P1 新工作区未显式给出时只取 `["fs.read"]`；`ws-legacy` 迁移保留 P0 的 `["fs.read","fs.write","fs.delete","pty.exec"]`。
- `enabled=false` 的工作区不出现在客户端列表，Host API 不返回，内核拒绝相关请求。
- `legacy`、`createdAtMs`、`updatedAtMs` 是服务端/管理字段，不发给客户端。
- `revision` 是单调递增的无符号整数；每次 registry 变更（包括 label/scope/grant/enabled/default/root）成功后 +1。运行时授权每次按当前 registry 判断，不能依赖登录时缓存的旧 grant。
- `defaultWorkspaceId` 在存在至少一个 enabled 工作区时必须指向 enabled 工作区；没有 enabled 工作区时可为空。默认值只影响兼容/默认选择，不改变客户端显式选择。
- `pluginGrants`：`pluginId → workspaceId → scopes`。有效 scope 为 `workspace.scopes ∩ grant`；没有 grant 等同于空集。grant 中保留了已从 workspace 移除的 scope 时，只按交集生效；管理员可修正。P1 只为已注册的内置/启用插件写入 grant；不存在的插件/Workspace 拒绝写入。

## 3. Scope 与有效权限

| scope | 覆盖操作（P1 能力） |
|---|---|
| `fs.read` | `fs.v1` 的 `list`、`stat`、`read`、`download` |
| `fs.write` | `fs.v1` 的 `write`、`mkdir`、`rename`、`upload`、`uploadCommit`、`uploadCancel` |
| `fs.delete` | `fs.v1` 的 `remove` |
| `pty.exec` | `pty.v1` 的 `create`、`attach`、`resize`、`stop` 等终端执行/控制操作 |

- **有效 scope** = `workspace.scopes ∩ pluginGrants[pluginId][workspaceId]`。`fs` 插件只能获得 fs scope，`pty` 只能获得 `pty.exec`。工作区创建/迁移时按此规则初始化内置插件 grant（legacy 全部；新工作区默认仅 `fs.read`）；管理员可通过本地/允许的管理面缩小或恢复 grant，但不得超过 workspace scopes。
- 客户端展示的 `scopes` 是工作区上限，不是某插件的最终可用集合；实际失败以服务端/插件错误为准。普通客户端永远看不到 pluginGrants。
- **执行分工**：内核校验设备认证、`workspaceId` 存在/enabled/授权、`instanceId` 归属及实例的 `workspaceId`，并把请求转给插件；`fs`/`pty` 插件按操作检查有效 scope。内核不解析 op/params，无法替插件做逐操作 scope 判定。
- **权限变更**：scope/grant 变更在新请求上立即生效。被撤销 scope 的相关在途流/操作必须由负责插件（或内核关闭流）终止，不能持续输出/写入；P1 可保守地关闭该工作区受影响实例的流，要求客户端按能力契约恢复或重新操作。`fs` 的 grant/根集合变化可能需要重载 fs 插件（实例 ID 变化）；客户端通过稳定 `workspaceId` 重新解析。

## 4. 配置种子、持久化与迁移

### 4.1 配置种子

registry 不存在时才读取以下种子；registry 存在后它们是**只读遗留字段**，不合并、不比较、不形成第二权威（启动日志/`platform doctor` 可提示忽略）。

```toml
# 旧键；仅在无 state v1 且未配置 [[workspaces]] 时作为 ws-legacy 种子
# workspaceRoot = "<workspace>"

[[workspaces]]
workspaceId = "ws-home"
label = "Home"
root = "~"
scopes = ["fs.read", "fs.write"]
```

- `workspaceId`/`label`/`root` 必填；`scopes` 省略时 `["fs.read"]`。种子 `enabled=true`。
- 旧 `workspaceRoot` 仅在没有 state v1 且没有 `[[workspaces]]` 时生成 `ws-legacy`（全 scope，label `Workspace`，legacy=true）。已有 state v1 时旧根来自 state 的 `workspaceRoot`（必须仍存在）；config 的 `workspaceRoot` 不再参与。
- 已有 state v1 且同时给出 `[[workspaces]]`：先加入 `ws-legacy`，再按配置顺序加入 seed；任何重复 ID 或规范化根路径（与 legacy 或彼此）启动失败并给出明确字段诊断；不静默去重/覆盖。
- registry 不存在且无 state v1、无 seeds、无旧 `workspaceRoot`：创建空 registry（`workspaces=[]`、无默认）；服务可启动并由本地管理员添加工作区。无工作区时 `fs`/`pty` 能力仍可健康，但工作区相关操作返回权限/能力错误。

### 4.2 state 迁移

- P1 `state.json` 为 schemaVersion 2，Session 只保留 `sessionId`/`createdAtMs`/`schemaVersion`（见 [session.md](session.md)），不再存 `workspaceRoot`；`sessionId` 不变。
- 迁移前提：已取得 stateDir 锁；state v1 的 `workspaceRoot` 合法且目录存在；否则中止（保留 v1 与旧文件，不写 registry）。
- 顺序：
  1. 读取 state v1、devices、config；校验旧 workspaceRoot；
  2. 组装 registry（`ws-legacy` + 允许的 seeds），校验后原子写 `workspaces.json`（0600）；
  3. 将 `state.json` 备份为 `state.json.v1.bak.<UTC>`（0600；重名时加序号），再原子写 schemaVersion 2；
  4. 后续启动以 registry 为准。
- **崩溃幂等**：若写完 registry 后、写 state v2 前崩溃，下一次启动看到 state v1 + registry 时不再重建 registry，只重新校验并完成备份/写 state v2；若 registry 缺失而 state 已为 v2、或 registry 存在但 state 损坏/缺失（非上述续做场景），拒绝启动并保留现场。registry 已存在但 state v1 时不得重新生成 `ws-legacy`/合并 seeds。
- 迁移前备份是回滚依据；P0 程序不能读取 state v2，回滚需整体恢复旧发布集与 `state.json.v1.bak.*`（按 [storage.md](storage.md)）。

## 5. 运行时状态与变更

- **可用状态**（探测 `hostRoot`，不持久化）：`available`（存在目录且可打开为 `os.Root`）、`missing`（不存在）、`inaccessible`（非目录/权限或其它打开错误）。registry 加载、管理变更/状态读取时探测；状态为 `missing`/`inaccessible` 不导致整个服务启动失败，客户端列表显示该状态，插件跳过该工作区；具体 fs I/O 可按能力错误返回。legacy 迁移前旧根缺失则迁移失败（§4.2）。
- **新增/删除/变更工作区根**：仅本地管理面。`root` 变更/删除不删除用户文件；变更/删除前若有该工作区实例，必须无活跃实例或使用显式 `force` 停止实例并关闭流；移除后 registry 不再包含该工作区，`fs` 插件重载/重建实例，客户端重新解析。`fs` 根集合变更触发 fs 插件 reload；失败时插件状态明确为 unhealthy/unavailable，不静默沿用旧根。
- **label**：可改，不改变授权；客户端下次列表/刷新看到。
- **scope/enabled**：变更后新请求立即按新权限；`enabled=false` 等同禁止访问并在管理操作中停止/关闭该工作区的实例/流（必要时 `force`）；恢复 `enabled=true` 后不自动恢复已停止的实例（PTY 已丢失；fs 实例按当前授权重建）。
- **默认工作区**：本地管理设置/变更；禁用/删除默认工作区前必须先设置另一个 enabled 默认（或不变量允许时清除）；不得出现“enabled 工作区存在但 default 为空/禁用”的状态。
- 工作区被删除/禁用/根变更影响的实例：管理员操作结果必须给出 `stoppedInstances`/`affectedViews` 或等价诊断（至少明确成功停止/需要客户端重建），不能只改文件。

## 6. 协议、内核与 Host API

### 6.1 协议

- 请求信封新增可选顶层 `workspaceId`（`omitempty`）；用于工作区相关请求（如 `pty.create`）。内核验证并用它路由/授权；它不是业务 payload，不能在 `params` 中重复替代。
- `platform.v1/workspaces.list`（平台保留 op；不需要 `workspaceId`）：

```json
{"workspaces":[
  {"workspaceId":"ws-legacy","label":"Workspace","state":"available",
   "scopes":["fs.read","fs.write","fs.delete","pty.exec"]}
]}
```
- 仅返回 `enabled` 工作区；默认工作区排最前，其余按 `createdAtMs`、`workspaceId` 稳定排序；没有 `hostRoot`、`pluginGrants`、legacy 标记或默认标志。`state` 为 `available|missing|inaccessible`。
- `welcome` 可增加可选 `role`（`operator|admin`，仅 UI 提示，非授权依据）；`platform.admin.v1` 仅在 §7 条件满足时出现在 welcome。旧客户端忽略新增字段/能力。
- 错误：未知/禁用/未授权的工作区或显式 `workspaceId` 与实例不匹配，内核返回 `permission.denied`（不泄露存在性）；实例未知/不属于当前 Session/插件仍为 `instance.not_found`；能力级 scope 拒绝由插件返回对应能力错误（fs 为 `fs.permission_denied`；pty 以 pty 契约为准）。

### 6.2 内核与实例元数据

- 内核实例注册元数据：`instanceId`、`sessionId`、`capability`、`pluginId`、`workspaceId`、`registeredAtMs`。P1 `fs.v1`/`pty.v1` 注册必须携带 workspaceId；缺失/未知/未授予分别返回 `protocol.bad_frame`/`permission.denied`。未来非工作区能力可省略。
- 带 `workspaceId` 的请求：校验存在、enabled、capability 的插件对该工作区有 grant；带 `instanceId` 的请求：查实例并校验其工作区/插件归属；带两者时必须匹配。缺失 `workspaceId` 的旧 `pty.create` 由 pty 插件解析默认工作区（仅在其 grant 内），兼容 P0 客户端；新客户端应显式发送。
- 内核不解析 op/params，不检查具体 scope；可信插件执行逐操作 scope。内核不提供客户端实例枚举；`fs.instances`/`pty.list` 由插件按授权过滤。
- P1 所有 operator 设备可访问全部 enabled 工作区（受 workspace scopes 与插件 grant 约束）；按设备的 workspace allowlist 不在 P1。

### 6.3 Host API

P1 Host API 方法（详见 [host-api.md](plugins/host-api.md)）：

```jsonc
// 仅返回调用插件被授予（effective scopes 非空）且 enabled 的工作区
host.workspace.list {} →
{"workspaces":[{"workspaceId":"ws-legacy","label":"Workspace",
  "root":"<workspace>","state":"available",
  "scopes":["fs.read","fs.write","fs.delete"],"default":true}]}

host.workspace.get {"workspaceId":"ws-legacy"} → 同上单个工作区
// 不存在/禁用/未授权 → permission.denied；root 仅插件内部使用
```

- `host.session.get` 的 P1 result 只含 `sessionId`（不再返回 `workspaceRoot`）；`host.instance.register` 增加必填 `workspaceId`（对 fs/pty）。
- `root` 是给插件调用的宿主路径，插件不得把它放入结果、payload、日志或错误消息发送给客户端；所有客户端路径必须相对根。
- P1 内置插件版本/握手期望升级为 `1.1.0`；P0（1.0.0）插件与 P1 Host API 不兼容，必须随发布集一起替换，不能混用。

### 6.4 能力与客户端

- **fs.v1**：每个被授予且有效 fs scope 非空的工作区一个 `fs-...` 实例；`fs.instances` 返回 `{instanceId,workspaceId,label,scopes}`（`scopes` 为该实例有效 fs scope；默认工作区实例排最前）。实例 ID 是运行时随机值，不作为客户端持久绑定键；客户端文件 View 持久 `workspaceId` + 相对 path，重连/插件重载时按 `fs.instances` 解析新 instanceId。根操作全部相对该实例根；跨根复制/移动不支持。无授权工作区时插件可健康运行并返回空实例列表。
- **pty.v1**：`create` 选 `workspaceId`（顶层）；cwd 相对该工作区；`list`/结果带 `workspaceId`。其他操作按 instanceId + 实例工作区校验；实例所属工作区被禁用/移除时停止并清流。旧客户端省略 `workspaceId` 的 fallback 见 §6.2。pty 子文档的字段对齐另行完成，本规范为准。
- **客户端布局**：旧布局中的文件 View 迁移为 `workspaceId=ws-legacy`、保留路径/标题；新文件 View 先选工作区再解析 fs 实例；新终端 View 选工作区并带 `workspaceId`。`platform.v1/workspaces.list` 失败/为空时 UI 显示无可用工作区，不伪装已打开；不把 hostRoot 放入本地持久化（本来也拿不到）。
- **P0 兼容**：`fs.instances` 中默认（legacy）实例排最前且旧字段保留，使仍只取首实例的 P0 客户端在默认工作区有 fs 授权时继续工作；`pty.create` 省略 `workspaceId` 时回退默认工作区；但多工作区/新权限/新客户端功能要求 P1 客户端，P1 客户端不兼容 P0 服务端。

## 7. 管理面边界（摘要）

完整规则见 [admin.md](admin.md)。与工作区直接相关的限制：

- 工作区根新增/删除/改变、默认工作区、设备角色/撤销、配对码、仓库信任根仅本地管理面（admin.sock/CLI 与 `platform console`）；remote `platform.admin.v1` 返回 `admin.local_only`。
- 远程管理允许读取状态/实例元数据、读取/更新工作区 label/scopes/enabled（不含 root/default/增删）、读取/设置 plugin grants、插件列表/安装/更新/移除（委托插件管理器）及任务进度；需 `admin` 角色且 `[admin] remote = true`。远程状态不返回 `hostRoot`。
- 所有 admin 结果/状态不含终端内容、文件内容、cwd、payload、token/配对码/密钥；只有本地完整投影的工作区条目可含 `hostRoot`。

## 8. 安全边界（不可省略）

- 本规范的工作区 scope/plugin grant 是**服务端应用层授权**，不是 OS 沙箱：插件进程与服务用户同 UID，可绕过 Host API 直接读/写 `hostRoot` 以外的宿主文件、状态/配置与 `admin.sock`；`pty.exec` 启动的 shell 可 `cd /`、读 `~/.ssh`、执行任意用户命令。不能在 UI/文档中把 `pty.exec` 或工作区列表描述为隔离。
- `fs` 的 `os.Root` 路径/符号链接防护只在可信 fs 插件按 scope 执行时有效；内核不解析 fs 操作，无法替代插件执行 `fs.read/write/delete` 判定。
- 客户端 `scopes`/列表仅展示和提示；所有授权在服务端/插件。`workspaceId` 不可作为权限凭据（由认证设备/Session + registry 授权检查）。
- loopback console 的本地 token 与 admin.sock 0600 只防远程/跨 UID；同 UID 的本机插件/进程仍可访问。第三方插件上线前必须先实现 [sandbox.md](../security/sandbox.md) 方向的隔离，否则不能声称 pluginGrant 是安全边界。
- 日志/审计/错误不得包含 `hostRoot`、文件内容/文件名、终端输入输出、payload、token、配对码；管理操作按 [admin.md](admin.md) 记录目标 ID 与结果，不记录路径/内容。

## 9. 错误与迁移拒绝

| 情况 | 结果 |
|---|---|
| registry/state 损坏、未知 schema、重复 ID/根、旧根缺失导致无法迁移 | 启动失败并保留现场；输出可读诊断，不覆盖/不自动重置 |
| 客户端/插件访问未知、disabled、未授权工作区 | `permission.denied`（不泄露存在性；管理面用 `admin.not_found`） |
| fs 实例操作超出该工作区有效 scope | `fs.permission_denied`（能力级；路径越界仍为 `fs.outside_root`） |
| 显式 `workspaceId` 与实例不匹配 | `permission.denied` |
| 实例未知/不属于 Session/插件 | `instance.not_found` |
| `host.workspace.get` 未知/未授权 | `permission.denied` |
| 旧 P0 插件与 P1 内核握手 | 版本不符，插件被禁用并明确报错；不静默降级 |
