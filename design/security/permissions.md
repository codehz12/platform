# 权限模型

| 项目 | 内容 |
|---|---|
| 状态 | P0 基础 + P1（2026-12-19）工作区 scope、plugin grant、设备 role 与管理面边界 |
| 日期 | 2026-12-19 |
| 相关文档 | [pairing.md](pairing.md)、[transport.md](transport.md)、[admin.md](../server/admin.md)、[workspaces.md](../server/workspaces.md)、[sandbox.md](sandbox.md)、[决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md) |

本文定义 P1 的身份、设备、工作区权限与未来多用户/审批边界；配对/token 细节见 [pairing.md](pairing.md)、传输见 [transport.md](transport.md)，管理操作见 [server/admin.md](../server/admin.md)。

## P1 模型

P1 仍为**单用户、单 Session** 部署；权限边界是应用层授权，不是多租户/OS 沙箱：

| 主体/动作 | 权限 |
|---|---|
| 主机管理员（本机服务用户） | 最终信任根：经本机 `admin.sock`/CLI 或 `platform console`（经 admin.sock）管理配对、设备角色/撤销、工作区根/增删/默认、插件仓库/插件管理；可访问全部本机状态/工作区 |
| 已配对设备（`operator`，默认） | 已认证 WSS 后使用 Session 能力；可发现/使用 enabled 工作区，受该工作区 scope 与插件有效 grant 约束；无管理面权限 |
| 已配对设备（`admin`，仅本机显式授予） | 在 operator 基础上；仅当 `[admin] remote=true` 时可经 `platform.admin.v1` 执行远程允许的管理操作（状态/监控、工作区 label/scope/enabled、plugin grants、插件管理器操作/任务进度）；不能配对/改角色/撤销/改根路径/设默认/管理仓库信任根 |
| 未配对/已撤销设备 | 不能通过 WSS 认证；不能申请 token 或访问能力/管理面 |
| 服务端插件 | 内置首方可信，按能力实现操作；Host API 只返回被授予工作区/有效 scope；插件负责逐操作 scope 检查；同 UID 插件可绕过 Host API（见下） |
| 本机其他同 UID 进程（含未来第三方插件） | 当前不是隔离边界：可读状态/配置、调用 0600 admin.sock、直接访问用户文件；不得把 P1 当作对它们的沙箱 |
| 浏览器/客户端 | 只持有设备密钥/token（见 [pwa.md](../client/pwa.md)）；客户端 UI/缓存不是权限依据；Renderer 不获得凭据 |

### 工作区 scope 与 plugin grant

- 工作区定义 `workspaceId`、label、根（仅服务端/本地管理可见）和 scope 上限：`fs.read`、`fs.write`、`fs.delete`、`pty.exec`。P1 配对设备不按设备再分工作区；所有 operator/admin 设备可见全部 enabled 工作区（受 scope 限制）；按设备 allowlist 留给后续。
- 插件另有 `pluginGrants[pluginId][workspaceId]`；**有效权限 = 工作区 scopes ∩ 插件 grant**。内置 `fs` 只得到 fs scope、`pty` 只得到 `pty.exec`；管理员可在本地/允许的管理面缩小 grant，但不得超过工作区上限。新增工作区默认保守（未显式配置时仅 `fs.read`）；`ws-legacy` 迁移保留 P0 全量 scope。
- 客户端通过 `platform.v1/workspaces.list` 只得到 `workspaceId/label/state/scopes`；scope 是显示/提示用上限，实际授权由内核+可信插件判定。未知/禁用/未授权工作区或 `workspaceId` 与实例不匹配统一 `permission.denied`（不泄露存在性）；能力级 scope 不足由插件返回其错误（fs 为 `fs.permission_denied`）。内核不解析 op/params，不能替代插件做逐操作 scope 判断。
- **无 OS/FS 沙箱**：`pty.exec` 启动的是服务用户 shell，可 `cd /`、读取 `~/.ssh`、运行任意命令，不受工作区目录限制；`fs` 的 `os.Root` 仅保护文件 API 路径。插件与 `platformd` 同 UID（无独立 UID/容器/seccomp/挂载限制）时，plugin grants/workspace scopes 对恶意/被攻陷插件无效；它可直接读宿主文件/状态/配置与 `admin.sock`。第三方/市场插件上线前必须按 [sandbox.md](sandbox.md) 实现隔离并强制权限；P1 不得宣称 plugin grants 能阻止恶意插件。

### 设备 role 与管理面

- `devices.json` 记录 `role`：`operator`（默认）或 `admin`；P0 已配对设备迁移为 `operator`；`admin` 仅本机显式授予（`platform pair --admin` 或 `platform devices role <deviceId> admin|operator`）。角色变更/撤销仅本机；P1 远程 admin 不能改角色、配对、撤销设备、改工作区根/默认/增删、管理仓库信任根。
- token 不带 role/权限位；每个管理请求从服务端设备记录读取当前 role，角色降级/撤销立即影响后续请求；撤销沿用 4403 关闭连接。`welcome.role` 只是可选 UI 提示，不是授权依据。
- 本机 `admin.sock`（0600、同 UID）与 `platform console` 是根管理面；回环 console 由本地命令启动，临时回环端口 + 一次性 token/cookie + `Host`/`Origin`/CSRF 校验，不持久监听、不挂载在 PWA/静态路径、不通过 Tailscale Serve 暴露。它拥有本机管理员能力（经 admin.sock），其 token 只防远程/CSRF，不防同 UID 本机进程/插件。
- 远程管理仅经同一认证 WSS 的保留 capability `platform.admin.v1`，默认 `[admin] remote=false`；只有 admin 角色且显式开启才可使用 [admin.md](../server/admin.md) 允许的远程操作；非 admin `permission.denied`、admin 但关闭 `admin.remote_disabled`、远程调本地专属 `admin.local_only`。无独立远程管理 HTTP 端口/路由。
- 远程 admin 可在服务用户权限下安装/更新插件；这是显式高风险授权，默认关闭、仅信任设备授予 admin、设备丢失时本机撤销；完整风险与审计见 [admin.md](../server/admin.md)。

### 管理边界与非目标

- 管理员操作/工作区根路径/默认/设备控制留本机（CLI、admin.sock、local console）；远程 admin 仅管理已有工作区的权限/插件与监控。无公网管理入口，无额外管理监听；所有管理能力仍需 Tailscale HTTPS/WSS 入口（见 [network.md](network.md)）。
- P0 的“已配对设备同权”在能力/工作区层保持；P1 新增的 role 只区分管理面（operator/admin），不是完整 RBAC；**多用户、按设备工作区 allowlist、操作级审批、Agent 作为 Actor/Tool Bridge、跨设备控制权**仍属后续。
- 工作区 scope 变更/禁用/删除的运行时实例/流清理、权限检查与错误码见 [workspaces.md](../server/workspaces.md) 与 [admin.md](../server/admin.md)；日志/审计不得包含 token、配对码、私钥、`hostRoot`、文件内容/路径、终端输入输出或 payload。

## 与资源限制的区别

流窗口/保留上限、请求超时、插件资源限制、请求速率限制属于资源/稳定性控制，不替代授权；但它们必须存在，避免已授权设备/异常插件耗尽服务端资源（见 [server/streams.md](../server/streams.md) 与 [audit.md](audit.md)）。P1 的 workspace scope/plugin grant、设备 role、remote admin 开关是授权控制；没有 OS 隔离前，不要把它们误当作对同 UID 插件/本机进程的安全边界。
