# Session 与工作区

| 项目 | 内容 |
|---|---|
| 状态 | P0 基础 + P1（2026-12-19）多工作区迁移；本文只讲 Session 对象、默认 Session 与持久化边界 |
| 日期 | 2026-12-19 |
| 相关文档 | [workspaces.md](workspaces.md)、[storage.md](storage.md)、[kernel.md](kernel.md)、[决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md)、[admin.md](admin.md) |

连接与认证细节在安全文档，实例生命周期在能力契约和 [kernel.md](kernel.md)。

## Session 是什么

Session 是一个平台级工作会话，聚合能力实例和权限范围。它**不是**登录会话，也不是聊天对话（`Conversation` 是未来 chat 能力的领域对象）。

P1 的 Session 模型：

| 字段 | 说明 |
|---|---|
| `sessionId` | 服务端生成的稳定 ID；客户端信封用它寻址 |
| `createdAtMs` | 创建时间 |
| `schemaVersion` | 持久化格式版本；P1 为 `2`，用于迁移/拒绝加载 |

- Session **不持有 `workspaceRoot`**，也不持有宿主路径。工作区是独立的服务端对象/registry（见 [workspaces.md](workspaces.md)），由管理员配置、全服务共享；一个 Session 可以在多个已授权工作区上创建实例/视图。
- P0 只有一个默认 Session。服务端首次启动时创建它，之后稳定复用同一个 `sessionId`；客户端不能创建/删除 Session；`welcome` 直接返回默认 Session 的 ID。
- 数据模型用 `sessionId` 标识归属；P1 仍不暴露多 Session 的创建、切换、删除操作。Session 不再保存工作区 ID/路径。
- `viewId`、当前目录/滚动/布局等 View 状态不属于 Session，也不持久化在服务端；服务端只在连接的流状态里临时使用这些标签。

### 从 P0 迁移

- P0 的 `state.json` schema 1 中 Session 的 `workspaceRoot` 是唯一工作区来源；P1 迁移时把它转为 Workspace Registry 的 `ws-legacy`（保留 P0 全量 scopes），`sessionId` 不变，然后把 `state.json` 原子写为 schema 2（只含 `sessionId`/`createdAtMs`/`schemaVersion`）。迁移前备份旧 `state.json`；迁移顺序、备份和崩溃幂等见 [storage.md](storage.md) 与 [workspaces.md](workspaces.md)。
- P1 不兼容 P0 的 `state.json` 写回路径；回滚 P0 必须整体回退发布集并恢复旧 state 备份。

## 工作区

- 工作区是 Ubuntu 上真实的目录与工具链环境；P1 可有多个，由服务端 Workspace Registry 配置。`fs.v1` 每个被授权工作区提供一个文件实例；`pty.v1` 创建时选择工作区，初始 `cwd` 相对该工作区。
- 工作区不是容器、不是镜像、不是每会话复制的一份快照，平台不创建工作区副本、不自动备份。根路径 `hostRoot` 只在服务端/插件（以及本地完整管理投影）可见，**客户端只看到 `workspaceId`、`label`、`state`、`scopes`**。
- 旧工作区成为 `ws-legacy` 工作区（legacy 标记仅服务端/管理可见），默认保留 P0 的 `fs.read/fs.write/fs.delete/pty.exec`；新增工作区按管理配置保守授权，不会自动暴露 `/`。
- 工作区根缺失/不可访问不导致 Session 或服务启动失败：registry 状态标为 `missing`/`inaccessible`，相关能力操作拒绝/报错；客户端列表显示状态（见 [workspaces.md](workspaces.md)）。
- 工作区根/默认/启用的管理只走本机管理面；详见 [workspaces.md](workspaces.md) 与 [admin.md](admin.md)。

## 生命周期

```text
服务端启动
  ├─ 读取配置、获取 stateDir 锁
  ├─ 读取 state.json / devices.json；校验一致性与 schema
  ├─ 若需 P1 迁移：由 state v1 旧 workspaceRoot 生成 registry 的 ws-legacy，
  │   写 workspaces.json（若需要）→ 备份并写 state.json v2
  ├─ 加载 Workspace Registry（缺失根只标状态；registry/state 损坏拒绝启动）
  └─ 启动插件；插件按授权工作区创建自己的实例（fs 每授权根一个；pty 不预创建）
客户端连接 ──▶ hello/welcome，绑定默认 Session；可查 platform.v1/workspaces.list
连接断开/重连 ──▶ Session、实例与工作区继续存在；流按保留策略处理
服务端关闭 ──▶ 停止插件、清理实例/流；Session、registry 与设备记录保留
服务端重启 ──▶ sessionId/registry 保留；终端实例丢失，文件实例按当前授权/根重建
```

- Session 的创建/加载是服务端启动步骤，不由客户端连接触发；重启后客户端仍通过同一个 `sessionId` 连接。
- P1 没有 Session 归档、删除、导出；多 Session 调度留到后续。
- Session 没有“登录超时”或“空闲销毁”：只要服务端在运行，默认 Session 就存在。实例的空闲/保留策略由能力/配置决定。

## 与连接、View、实例的关系

- **连接**：一条认证后的 WSS 连接绑定到一个 Session；同一 Session 可以有多个连接。连接断开不等于 Session 结束，也不停止实例。
- **实例**：实例属于 Session，并（P1 的 fs/pty）绑定一个 `workspaceId`；内核实例注册表按 Session 隔离并校验工作区/插件授权。客户端通过能力操作管理实例（终端创建/停止；文件实例的生命周期跟随授权工作区/插件）。
- **View**：客户端本地对象，不属于 Session；服务端不为 View 持久化布局或屏幕状态。文件 View 持久绑定 `workspaceId` + 相对路径（运行时再用 `fs.instances` 解析 `instanceId`），终端 View 持久绑定实例 ID（P0 终端实例本来不跨重启）。
- **流**：流管理器按 Session 隔离流并负责保留/清理；流终止不代表 Session 或实例结束。

## 持久化边界

- **持久**：`state.json`（默认 Session：`sessionId`、`createdAtMs`、`schemaVersion`）；`workspaces.json`（工作区与 plugin grants，见 [workspaces.md](workspaces.md)）；`devices.json`（设备记录与 role，见 [pairing.md](../security/pairing.md)）；工作区磁盘上的用户文件。
- **内存/临时**：终端实例与 PTY、文件操作的进行中状态、流缓存与游标、上传临时文件、实例注册表、连接绑定。
- **不持久**：View、标签页/分屏布局、滚动/光标/输入草稿、客户端的流游标；工作区路径/状态不放在 Session。

格式、路径、原子写、备份与恢复策略见 [storage.md](storage.md)。

## P1 未决/留后

- 多 Session、每用户 Session、Session 删除/归档、工作区模板与跨主机迁移。
- 工作区根访问的 OS/容器级隔离（P1 只有应用层 scope/plugin grant；见 [workspaces.md](workspaces.md) §8 与 [sandbox.md](../security/sandbox.md)）。
- 未来若需要备份/加密/配额/自动清理，独立运维设计；P1 不因 registry 改写引入自动备份工作区文件。
