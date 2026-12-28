# 服务端持久化与状态目录

| 项目 | 内容 |
|---|---|
| 状态 | P0 基础 + P1（2026-12-19）多工作区/state v2/迁移更新 |
| 相关文档 | [session.md](session.md)、[workspaces.md](workspaces.md)、[admin.md](admin.md)、[security/pairing.md](../security/pairing.md) |

P1 只保存少量服务端控制平面状态：默认 Session 元数据、Workspace Registry、设备记录和插件私有临时目录。**不引入数据库**：仍用 JSON 文件 + 原子替换，避免 P0/P1 增加依赖和运维复杂度。业务文件始终在工作区磁盘上，不在状态文件里。

## 状态目录

状态目录路径由部署配置决定（记为 `<stateDir>`；用户级部署可放在 `$XDG_STATE_HOME/<app>`，系统级服务可用 `/var/lib/<app>`）。要求：

- 目录归服务端运行用户所有，权限 `0700`，父目录不对其他用户可写。
- 运行目录（Unix socket 等）与状态目录可以分开（例如 `$XDG_RUNTIME_DIR/<app>`）；socket 文件权限 `0600`，只允许同一用户访问。
- 同一 `<stateDir>` 只允许一个内核实例使用；启动时获取排他锁，发现已有实例则明确报错退出（避免两个内核同时写状态文件/抢插件 socket）。
- 状态文件（`state.json`、`workspaces.json`、`devices.json`）都必须 **0600、原子写**：写临时文件（同目录、0600）、`fsync`、`rename` 覆盖，必要时 `fsync` 目录；读失败/损坏不得静默重建/覆盖。

目录布局（P1）：

```text
<stateDir>/
├─ state.json                ← 默认 Session 元数据（schemaVersion 2；内核唯一写者）
├─ workspaces.json           ← P1 Workspace Registry（schemaVersion 1；AdminService 唯一写者，见 workspaces.md）
├─ state.json.v1.bak.<UTC>   ← 仅从 P0 state v1 迁移时创建的备份（0600）
├─ devices.json              ← 已配对设备记录（deviceId/名称/公钥/role 等；见 security/pairing.md）
├─ plugins/
│  └─ <pluginId>/            ← 插件私有临时目录；启动前清空
├─ plugin-store/             ← P1f 插件管理器持久目录（不随临时数据清理）
│  ├─ catalog.json           ← schema 1；安装版本/active/previous/来源/哈希；0600 原子写
│  ├─ packages/<pluginId>/<version>/  ← manifest.json + bin/ + 可选 client/；目录 0700
│  └─ staging/               ← 下载/解压/校验临时区；启动时清理
```

- 运行目录放置每个插件的本地 RPC Unix socket（见 [plugins/rpc.md](plugins/rpc.md)）、`admin.sock` 与锁文件；运行目录不用于持久数据。配对码、挑战、访问 token 只存在内存，不落盘；`platform console` 的一次性 token/cookie 也只在进程内存（见 [admin.md](admin.md)）。
- P1 仍不保存服务端长期身份私钥；原生客户端证书固定/Keystore 属后续。

## state.json（Session，schemaVersion 2）

P1 正常内容：

```json
{
  "schemaVersion": 2,
  "session": {
    "sessionId": "s-...",
    "createdAtMs": 1766000000000,
    "schemaVersion": 2
  }
}
```

- 字段语义见 [session.md](session.md)。Session 不再含 `workspaceRoot`；工作区根/授权在 [workspaces.md](workspaces.md) 的 registry。
- 顶层与 `session.schemaVersion` 都必须是 `2` 且一致；`sessionId` 非空、`createdAtMs` 正数。未知 `schemaVersion` 拒绝加载并给出升级提示。
- 读失败/JSON 损坏/未知版本时**不要静默重建 Session**；停止启动并报告明确错误，保留现场。已有 state 时绝不触发 `SaveState` 自动覆盖。
- 写入也必须原子；服务端运行中通常只在首次创建 Session、迁移或显式运维变更时写回，不在每次请求后写状态文件。

## P0 → P1 迁移（旧 `workspaceRoot`）

P0 `state.json` schema 1 形如：

```json
{
  "schemaVersion": 1,
  "session": {
    "sessionId": "s-...",
    "workspaceRoot": "/home/user/project",
    "createdAtMs": 1766000000000
  }
}
```

**必须先取得 stateDir 锁**。迁移规则见 [workspaces.md](workspaces.md) §4；存储层的顺序与恢复规则：

1. 读取 `state.json` v1、`devices.json`、配置；校验 `workspaceRoot` 合法且目录存在；不合法/缺失时**中止迁移**，保留 v1 与旧文件，不写 registry。
2. 若 `workspaces.json` 不存在：按 [workspaces.md](workspaces.md) §4 构造 registry（必须含 `ws-legacy`，根与 state v1 匹配，保留全量 scope；可按规则加入 seeds），校验后原子写 `workspaces.json`（0600）。
3. 若写完 2 后崩溃/被杀：下次启动看到 `state.json` v1 + `workspaces.json` 存在时，不再重建/重写 registry；校验 registry 中 `ws-legacy` 与旧根一致后直接续做步骤 4；不一致则拒绝启动并保留现场。
4. 将旧 `state.json` 逐字节备份为 `state.json.v1.bak.<UTC>`（0600；重名加序号；备份失败则中止、不覆盖原 state），然后原子写 `state.json` v2（保留原 `sessionId`/`createdAtMs`，只去掉 `workspaceRoot` 并升 schemaVersion）。
5. 迁移成功后，配置中的旧 `workspaceRoot`/`[[workspaces]]` 仅作遗留种子，不再形成权威；后续变更通过本地 AdminService（见 [admin.md](admin.md)）。

- 迁移是一次的、向前不兼容的格式变更：P0 程序不能读取 state v2；回滚需整体回退发布集并按备份恢复 `state.json`（及处理 `workspaces.json`）。升级/回滚文档由部署文档同步。
- 若 `workspaces.json` 损坏/未知 schema，或 `state.json` 已为 v2 而 `workspaces.json` 缺失，拒绝启动并保留现场；不自动重建/覆盖。
- 首次 P1 启动（无 state、无 devices、无 registry）时可按 [workspaces.md](workspaces.md) 从配置 seeds 建 registry（无 seed 则为空 registry）并创建 schema v2 默认 Session（无 `workspaceRoot`）；写文件顺序为 registry → devices（空数组）→ state，任一中断后只按可证明一致的组合续做，其他不一致组合拒绝启动。

## workspaces.json（Workspace Registry）

- 结构、字段、scope/pluginGrants、校验、revision、默认工作区与运行时变更规则全部见 [workspaces.md](workspaces.md) §2–§5；状态文件层只要求：schemaVersion 1、0600、原子写、损坏/未知版本拒绝启动。
- 仅 AdminService/WorkspaceRegistry 写；内核/插件只读快照。每次成功变更 revision+1；写失败不得返回成功，不得只改内存或部分文件。
- registry 不保存业务文件/工作区文件内容；`hostRoot` 是宿主路径，仅在服务端/插件/本地完整管理投影可见，不发送给客户端或远程管理投影。
- registry 损坏、未知 schema、重复 ID/根、缺少 default 不变量（有 enabled 工作区时）等启动拒绝并保留现场；不从旧 `workspaceRoot` 静默重建已有 registry。

## devices.json

- 记录 `deviceId`、名称、公钥 JWK、创建时间、可选 `lastSeenMs`、`revokedAtMs`；P1 新增可选 `role`（`operator` 默认/`admin`）。旧 P0 记录缺失 `role` 视为 `operator`；未知 role 值拒绝加载（不猜测/不自动提升）。
- 同样原子写、0600；损坏、无法解析，或 `state.json` 存在却丢失设备文件导致不一致时，不得静默清空/重建；停止启动并报告明确错误，由管理员从备份恢复或显式恢复；P0/P1 都不自动重置设备。
- 角色变更仅本地管理面（见 [admin.md](admin.md)）；保存 role 时保持 0600/原子性；token/挑战仍在内存。
- `state.json` 与 `devices.json` 的存在性配对规则保持：首次启动（两者均无）才创建默认 Session 与空设备文件；只有其中一个存在则拒绝启动。

## 插件私有目录

- 每个插件获得 `<stateDir>/plugins/<pluginId>/`，权限 `0700`，由内核创建并在插件启动前清空/准备。
- 插件数据目录是**临时工作区**，插件不得依赖其内容跨插件/服务端重启保留；文件插件的上传临时状态按 `fs.v1` 规则在同一文件系统上布置，超出目录范围的文件由文件插件自行清理（例如目标目录中的隐藏临时条目，绝不通过文件 API 暴露）。
- 需要持久数据的插件（未来的编辑器、Agent、插件自定义状态）应通过后续明确的存储 Host API 与备份规则接入，不在 P1 用临时目录假装持久化。

## 工作区与持久数据的边界

- 工作区磁盘上的文件是用户的持久数据；服务端不复制、不自动备份、不做跨设备同步。工作区根删除/变更只改 registry/运行时，不删除用户文件。
- 终端 PTY、进程、流缓存、上传进行中的临时状态不是持久数据；重启/崩溃后丢失，客户端按能力契约重建（重新创建终端、重新上传、重新下载）。
- 后续若增加备份/恢复、迁移、加密存储等，作为独立运维文档设计；不要把备份逻辑塞进状态文件读写。

## 权限与清理

- 状态目录、插件目录、socket、迁移备份仅服务运行用户可访问；P1 不做多用户隔离，但不要放宽为全局可读。备份含设备公钥/工作区路径等元数据，按用户数据保护。
- 内核启动时清理不属于当前插件的陈旧 socket/临时文件；插件退出后由宿主回收子进程和 socket。
- 内核日志走标准错误/系统日志（journald 等），不写 payload、文件内容、终端输入、hostRoot；迁移/损坏诊断只报告字段/文件类别与错误码，不回显完整敏感路径。
- 服务端崩溃后重启：Session 元数据、Workspace Registry 与设备记录保留；插件目录被清空，运行中实例/流按启动流程重建或失效。
