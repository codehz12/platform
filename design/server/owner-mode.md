# 单用户 Owner 模式（管理面简化提案）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 6 首切片已实现（2026-12-21）；managed 模式保留；owner 模式为单用户默认推荐（新 setup 配置显式写 owner）；不覆盖 [admin.md](admin.md) |
| 日期 | 2026-12-21 |
| 范围 | `[admin] mode`、owner 设备有效角色、远程权限矩阵、配置/审计/UI/迁移与测试 |
| 相关 | [admin.md](admin.md)、[webapps-plugin.md](webapps-plugin.md)、[deploy](../../docs/deploy.md)、[插件中心](../client/plugin-center.md)、[user-mode 讨论] |
| 结论 | 新增 `owner` 模式：单用户个人服务器中所有未撤销配对设备视为 owner，使用同一 WSS/TLS、无需 `admin` 角色和 `[admin] remote`；管理面的大部分操作远程可用；保留本机 console 作为 break-glass；仓库信任根和管理模式切换仍为 local-only |

## 1. 问题与判断

当前 `managed` 模式是 `operator/admin` + `[admin] remote=false` + 一组 local-only 操作。对于单用户个人服务器：

- operator 设备已经拥有同 UID 的 `pty.exec`/文件访问/shell；设备只要被控制，本来就能运行 `platform` CLI、改配置、安装程序。admin/operator 和 `[admin] remote` 并没有形成真正的 OS 级权限隔离。
- 现实结果是当前所有配对设备是 operator、`[admin] remote` 默认 false：PWA 插件中心/管理入口完全不可见；离开电脑后无法管理插件、工作区、设备撤销等。
- local-only 的仓库/工作区根/设备操作同样可在同 UID shell 中执行，因此它们主要防误操作，不是强安全边界。
- 真正的安全边界是：Tailscale 网络、设备配对/密钥/撤销、TLS/WSS 认证、仓库 Ed25519 签名与包校验、token/secret 保密、操作确认和审计。OS 沙箱仍然缺失，不能把 owner 模式当成隔离。

因此为单用户场景提供一个 **owner/trusted 模式**：降低管理摩擦，同时明确它不是多用户共享安全模型。

## 2. 配置与向后兼容

```toml
[admin]
mode = "managed"      # "managed" | "owner"; 省略 = managed（旧部署安全默认）
remote = false        # 仅 managed 有意义；owner 下忽略
```

- `[admin] mode` 省略 = **`managed`**，现有行为/所有 P1e 测试不变；不自动把现有设备或部署提升为 owner。
- `platform setup` 对新配置推荐并默认写入 `mode = "owner"`（单用户个人服务器）；对已有配置省略 mode 的，保持 managed，只有管理员显式选择/改配置才切换。
- `platform setup` 在 owner 模式下不再写/提示 `remote`（或保留原值但不生效）；`remote` 在 owner 中不控制任何能力，切换回 managed 时继续按其值生效。
- 非法 mode 校验失败、fail closed。修改 mode 需要重启 platformd；不提供远程/AdminService 切换 mode 的接口（见 §5）。
- owner 模式不新增监听器、不新增 Serve 路径、不新增远程协议连接；继续使用现有 TLS/WSS `platform.admin.v1`。

## 3. 有效角色与标识

- 存储层 `auth.Role` 仍只有 `operator|admin`；**不重写 `devices.json`**。owner 模式下所有未撤销配对设备的有效角色统一为 owner。
- owner 模式下 `welcome.capabilities` 对所有已认证、未撤销设备追加 `platform.admin.v1`；不再检查存储 admin 或 `AdminRemote`。
- 兼容优先的标识：
  - `welcome.role` 继续发送 `"operator" | "admin"`；owner 模式所有设备发送兼容值 **`"admin"`**，旧客户端不会因未知 enum 隐藏管理 UI。
  - 新增可选字段 `welcome.accessMode = "managed" | "owner"`（protocol Header 增加 omitempty 字段；旧客户端忽略未知字段）。新客户端用 `accessMode` 显示“Owner”，不把 `welcome` 当授权依据，服务端每次请求检查。
  - `devices.list` 保留 `role`（存储值），新增 `effectiveRole`（managed 时等于 role；owner 时为 `"owner"`）和 `accessMode`。旧客户端仍显示存储 role，新客户端显示 effectiveRole/accessMode。
  - 内部审计 Actor 增加可选 `AccessMode`、`EffectiveRole`（`adminrpc.Actor` 仅内部结构，非 wire 必需）；owner 远程请求记录 `accessMode=owner`、`effectiveRole=owner`、`role=<stored>`、source/deviceId。日志不记录配对码、token、仓库密钥。
- 若某个设备被撤销，owner 模式仍按现有 auth.revoked 拒绝；撤销后不能使用任何管理能力。
- 一个设备在 owner 模式下删除所有 admin/operator 角色区分；切换回 managed 后恢复 `devices.json` 中存储角色。

### 3.1 实现接触点（建议）

- `internal/config`：`Config.AdminMode string`（`"managed"|"owner"`，默认 `"managed"`）；`fileConfig.Admin.Mode *string`；校验/load/applyFile；`AdminRemote` 保留；`cmd/platform/setup.go` 编码/保留 mode（owner 下不写 remote 或保留旧值但运行期忽略）。
- `internal/kernel`：从 `device.Role` + `cfg.AdminMode` 计算 `effectiveRole/accessMode`；`welcome.capabilities`/`welcome.role`/`welcome.accessMode`；远程 `AdminCall` actor 带 `AccessMode/EffectiveRole`；owner 模式能力/策略分支。
- `internal/kernel/admin.go`：owner 远程策略（不再要求 admin/remote）；owner 的 local-only 集合仅 `devices.role`（以及不存在 AdminService op 的配置项）；owner 返回 hostRoot；审计字段扩展。`managed` 分支逐行保持现状。
- `internal/adminrpc`：`Actor` 增加内部审计字段；`DeviceInfo` 增加 `EffectiveRole`/`AccessMode`（可选、旧 JSON 客户端忽略）；`internal/auth` 的 `Role` 枚举/设备持久化不改。
- `pkg/protocol`：`Header.AccessMode` 可选 `managed|owner`；只在 welcome 使用，旧客户端忽略未知字段。
- `client`：根据 `welcome.accessMode`/设备 effectiveRole 显示 Owner；插件中心/管理门控已依赖 `platform.admin.v1`，owner 下自然出现；管理页支持 workspace root/create/remove/default、pair/revoke，owner 下隐藏 role 切换；确认/错误映射；不改变 token/布局存储。
- `cmd/platform/doctor`：报告 access mode 与 owner 风险；`deploy`/`setup` 文档同步。

## 4. Owner 模式 AdminService 权限矩阵

`AdminCall` 是唯一策略点。owner 模式远程判定：`actor.Remote && ownerMode` 即允许，不再要求 admin 角色/remote=true。

| op | managed 本地 | managed 远程 | owner 远程 | 说明 |
|---|---:|---:|---:|---|
| `status.get` | 是 | admin+remote | 是 | owner 可含 hostRoot（与本地一致） |
| `instances.list` | 是 | admin+remote | 是 | 不返回 cwd/终端内容 |
| `workspaces.list` | 是 | admin+remote（隐藏 hostRoot） | 是 | owner 返回 hostRoot，否则无法管理根路径 |
| `workspaces.update`（label/scopes/enabled） | 是 | admin+remote | 是 | 剩余约束不变 |
| `workspaces.update`（root） | 是 | 否（local_only） | **是** | owner 显式确认、force 语义保留 |
| `workspaces.create` | 是 | 否 | **是** | 需要 root 参数校验 |
| `workspaces.remove` | 是 | 否 | **是** | 默认不删文件；force/活跃实例语义保留 |
| `workspaces.setDefault` | 是 | 否 | **是** | |
| `pluginGrants.list` / `pluginGrants.set` | 是 | admin+remote | 是 | scope 交集校验保留 |
| `plugins.list/available/install/update/remove/enable/disable/rollback/operation` | 是 | admin+remote | 是 | 仓库/签名/任务语义不变；owner 使用已配置仓库 |
| `jobs.list` / `jobs.get` | 是 | admin+remote | 是 | |
| `devices.list` | 是 | admin+remote | 是 | 包含 effectiveRole/accessMode/online |
| `pair`（生成配对码） | 是 | 否 | **是** | 新设备立即 effective owner；配对码仅在结果中返回，不写日志；UI 需确认 |
| `devices.role` | 是 | 否 | **否（local-only）** | 有效角色已是 owner；仅修改存储 role 供切回 managed，远程 UI 隐藏/禁用 |
| `devices.rename` | 是 | admin+remote | **是** | 只改显示名（空串清除）；不改变 role/token/lastSeen/revoked；已撤销设备也允许；审计记录操作者与目标 deviceId |
| `devices.revoke` | 是 | 否 | **是** | 撤销后立即关闭活跃连接；owner 可在外面撤销丢失设备 |
| 仓库 URL/公钥配置 | 是 | 否（无 AdminService op） | **否（首切片 local-only）** | 现有实现无动态仓库 API；保持本地配置/重启；见 §6 |
| 管理 mode / 监听 / TLS / PWA origin / 服务生命周期 | 本地配置/CLI | 否 | **否** | 访问模式本身是 bootstrap 信任策略，必须本机修改+重启 |
| `platform console` / admin.sock | 本地 | — | — | 始终保留为 break-glass；不经 Tailscale 暴露 |

- `devices.role` 在 owner 远程返回 `admin.local_only`；本地 CLI 仍可改存储角色（对当前 owner 无效果，供将来切回 managed）。
- `devices.rename` 在 owner 远程允许，只修改设备显示名；存储 role、token、LastSeenMs 与撤销字段不变，已撤销设备也可改名。
- `pair` 在 owner 远程允许，但参数 `role` 只作为将来 managed 的存储值（缺省 operator），不改变当前有效 owner；新 UI 在 owner 模式不询问角色。
- owner 模式下 `workspaces.list`/`status.get` 允许返回 `hostRoot`（与本地一致）以支持 root 管理；这是 owner 对服务器路径的可见性扩大，文档需明示。
- 具体错误码：保留 `permission.denied`/`admin.local_only`/`admin.invalid_request`；owner 不再返回 `admin.remote_disabled`（remote 被忽略）。模式切换后既有连接按重启后的 welcome 重新握手。
- 模式切换是本地配置+重启；不提供 admin op，防止远程自改授权模式/意外锁死（不是防同 UID shell 的安全边界）。
- `managed` 模式的全部既有策略和测试保持原样；owner 只在显式 mode=owner 时接管。

## 5. 本机/远程与 HCI

- **本机**：`platform console`/CLI/admin.sock 永远保留；owner 模式下仍作为 break-glass、仓库配置、mode 切换、服务诊断入口。
- **PWA owner 设备**：`platform.admin.v1` 自动出现在 welcome；工具栏/首页“插件/管理”对 owner 可见；插件中心安装/更新/启停/回滚/移除；管理页新增/删除/默认工作区、改 root、设备撤销、生成配对码。UI 显示 “Owner” 徽标（来自 `welcome.accessMode`/`devices.list.effectiveRole`），不再显示 admin/operator 角色切换。
- 破坏性操作统一要求二次确认：删除工作区、改 root、撤销设备、生成配对码、回滚/移除插件；确认文案说明影响（launch DSH 停止子进程、attach 不停止等仍由插件中心显示）。
- `platform setup` 新建配置推荐 owner 并写明；`platform doctor` 显示 access mode；如果 managed 且无 admin 设备/remote 关闭，给出“单用户可考虑 mode=owner”的提示（不自动改）。
- 旧客户端只认识 `welcome.role` 时仍看到 `admin` 与 capability（兼容）；新客户端通过 `accessMode` 正确标注 Owner。旧客户端可能不显示新增 owner 操作（create/remove 等），但 backend 允许；升级 PWA 后完整。
- 不新增管理监听/Serve；不把 console 暴露到 tailnet；owner 设备仍必须通过设备认证/TLS。

## 6. 仓库与必须保留本地的事项

**首切片保留 local-only**：

1. `[admin] mode` 及访问策略本身（bootstrap 信任；改它等于改变所有设备权限）；
2. 监听地址/TLS/PWA origin/服务生命周期；
3. `[[pluginRepos]]` URL/公钥（仓库信任根）。当前 `pluginmgr` 的 Repos 在启动时固定，且无 AdminService 仓库配置 API；新增动态仓库配置需要单独的持久化/验签/热更新设计，不在本切片扩大范围。owner 可以从已配置仓库安装/更新插件；**离开电脑无法临时新增仓库**是明确已知缺口，后续 Phase 2 可设计 owner-only `pluginRepos.list/set/remove`（新增持久配置权威、确认/审计、managed 下 local-only），本切片不引入。
4. `devices.role` 的存储角色（只影响未来 managed）；
5. `platform console`/admin.sock 作为本地 break-glass。

owner 模式不是“所有服务器配置 remotable”；它是“个人服务器管理面默认可从已配对设备操作，bootstrap 信任配置仍本机”。

## 7. 安全边界与风险

- owner 模式是**单用户受信任部署**模式，不适用于共享/多用户/不可信设备；所有已配对设备等同于 owner。任何 owner 设备被攻陷即可安装插件、改工作区根、撤销其他设备、生成新配对码；必须依赖 Tailscale、设备密钥、撤销和操作审计控制。
- 设备撤销在 owner 远程可用，但若唯一 owner 设备丢失且无其他设备/主机，仍只能本机或 Tailscale 侧切断；配对码是新信任入口，需一次性/过期/不日志，并建议 UI 明确确认。
- 没有 OS/UID 沙箱、插件与 platformd 同 UID；owner 模式不降低插件本身风险。仓库签名/包校验/审计/确认仍必须保留。
- 仓库配置/模式切换 local-only 在拥有同 UID shell 的设备上并非不可绕过（可改配置重启）；它是产品和操作边界，不宣称 OS 安全隔离。
- 暴露 `hostRoot` 与 root 变更给所有 owner 设备；与 operator 的现有 shell 能力一致，但对合法 owner 的可见性扩大，需文档提示。
- 旧客户端看到 `role=admin` 可能显示“管理员”而非 Owner；新客户端用 accessMode 修正。回退到 managed 模式时依赖 `devices.json` 原存储 role，当前全 operator 部署将无 admin（需本地改 role/remote 配置），设计上不自动提权。
- `pair` 远程允许后配对码通过 WSS 结果返回；必须确保不写日志、不写指标、不被中间层缓存；TLS/Tailscale 与 owner 设备认证是其保护。

## 8. 测试与验收

1. 配置：`mode` 缺省=managed；`mode=owner` 与 `remote` 兼容/忽略；非法 mode；`platform setup` 新建默认 owner、已有配置保持/保留；doctor 状态；重启后生效。
2. managed 回归：现有 `admin_remote_test.go`/admin/E2E 全部通过；无 admin/remote 时行为不变；`admin.local_only` 矩阵不变。
3. owner 角色/协议：现有 operator 设备在 owner 下 welcome 有 `platform.admin.v1`、`role=admin`、`accessMode=owner`；不重写 devices.json；设备列表 effectiveRole=owner；撤销设备失效；新配对设备立即 owner。
4. owner 远程矩阵：status/instances/workspaces list/update(root)/create/remove/setDefault/pluginGrants/plugins/jobs/devices.list/pair/revoke 成功；devices.role 返回 local-only；repo/mode 无远程 op；owner 不返回 admin.remote_disabled。
5. 审计：owner 操作记录 accessMode/effectiveRole/stored role/deviceId/source，不记录配对码/token/密钥；旧客户端 welcome 兼容。
6. HCI：owner 徽标、插件中心/管理入口对 operator 存储角色可见、workspace root/create/remove/default 操作、撤销/配对确认、local console 仍可用；managed 下入口隐藏/本地操作保留。
7. 模式切换：本地配置 owner→managed 后角色恢复存储值、remote 重新生效；不自动迁移；不破坏认证/设备密钥。
8. 首次切片不含 repo 动态配置；测试确认无 `pluginRepos` AdminService op 且文档说明 local-only。

## 9. 推荐第一切片与默认

**默认**：`mode` 省略 = `managed`（升级安全）；`platform setup` 新建单用户配置推荐并显式写 `mode="owner"`；文档/doctor 提示单用户使用 owner。**不自动切换现有部署**。

**第一切片**：

- 加 `[admin] mode` 配置/校验/setup/doctor；
- owner 模式所有有效配对设备获得 `platform.admin.v1`、兼容 `role=admin` + `accessMode=owner`；
- 实现 §4 矩阵中的现有 AdminService ops（含 pair/revoke/workspace root/create/remove/setDefault；`devices.role` 保持 local-only）；
- 审计 owner 标识、PWA Owner 标注与 owner 管理 UI；local console 保持 break-glass；
- 仓库配置与 mode 切换本地化，不新增 remote 仓库 API。

**后续 Phase 2（本次不冻结实现）**：owner-only 远程仓库配置 `pluginRepos.list/set/remove`（新增持久配置权威、运行时更新/重启策略、managed 下 local-only）、托管 DSH/code-server 的本地配置远程化、进一步的多用户/独立 UID 沙箱。Owner 模式永远不替代 OS 隔离。
