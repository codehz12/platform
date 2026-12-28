# P1 设计骨架：数据流与接口对齐

| 项目 | 内容 |
|---|---|
| 状态 | P1 设计骨架（2026-12-19；P1a–P1h 已实现/收口；外部实机验证待环境） |
| 日期 | 2026-12-19 |
| 范围 | 把已确认的 P1 新增能力落到同一条数据流：多工作区/权限、管理控制面、终端发现与恢复、插件管理与 Extension、原生 Android 规划 |
| 权威契约 | [决策 0004](../decisions/0004-terminal-sessions-and-snapshots.md)、[0005](../decisions/0005-workspaces-scopes-and-admin-plane.md)、[0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)；[workspaces.md](../server/workspaces.md)、[admin.md](../server/admin.md)、[hostterm](../capabilities/hostterm/README.md)、[plugin manager](../plugins/manager.md)、[client extensions](../client/extensions.md) |

本页只做**跨文档的骨架对齐**：组件边界、数据流、阶段顺序和实现前必须核对的接口。字段级 schema 以各权威文档为准，不在这里另造一套。

## 1. 骨架总图

```text
                         Ubuntu host
┌──────────────────────────────────────────────────────────────────────┐
│ platformd                                                           │
│  ├─ AdmService / AdminService  ── workspace registry                │
│  │    ├─ local admin.sock (0600) / platform CLI / platform console  │
│  │    └─ platform.admin.v1 (WSS, admin role, remote=false default)  │
│  ├─ PluginManager (core) ── signed repo / plugin-store / catalog    │
│  │    └─ pluginhost Reconcile ── dynamic plugin/provider catalog    │
│  ├─ Kernel ── Session / instance registry / streams / routing       │
│  │    ├─ pty.v1 plugin (headless PTY + VT snapshot)                 │
│  │    ├─ fs.v1 plugin (one fs instance per granted workspace)       │
│  │    └─ hostterm.v1 optional plugin (tmux/screen sessions)         │
│  └─ Host API: workspace/session/instance/stream policy              │
└───────────────────────────────┬──────────────────────────────────────┘
                                │ single WSS + TLS (Tailscale)
┌───────────────────────────────▼──────────────────────────────────────┐
│ PWA/TWA (now)                         Android native shell (P2 plan) │
│  ├─ Shell / view host / workspace picker / terminal instance panel   │
│  ├─ Renderers: terminal, files                                        │
│  ├─ Admin UI (status/plugins/workspaces) via platform.admin.v1       │
│  └─ Extension host (P1 declarative/web; P2 webview/native)            │
└──────────────────────────────────────────────────────────────────────┘
```

不变量（保持 P0 并贯穿 P1）：

- 实例/领域状态在服务端；View/布局/本地输入草稿在客户端；关闭 View 不等于停止实例。
- 内核只理解信封、路由、Session/实例/工作区归属和平台保留操作；业务 payload 不进入内核。
- 客户端只拿展示字段（workspace label/ID/scopes、相对路径等）；宿主绝对路径 `hostRoot` 只在服务端和本地管理投影。
- 无插件沙箱前，workspace scopes/plugin grants 只约束远程客户端与可信插件；`pty.exec` 是完整用户 shell，不是工作区沙箱。
- 插件管理、配对码、设备角色、仓库信任根和工作区根路径必须保留本地管理兜底；远程管理默认关闭。

## 2. 数据流一：工作区 → 能力实例 → 客户端 View

```text
startup:
  session state v1 + legacy workspaceRoot/config seed
    → ensure workspaces.json (default ws-legacy etc; backup state)
    → WorkspaceRegistry → Host API policy
    → built-in fs/pty init via host.workspace.list
client ready:
  platform.v1/workspaces.list → {workspaceId,label,state,scopes}
  fs.v1/instances → [{instanceId,workspaceId,label,scopes}]
  新建终端: choose workspaceId → pty.v1/create (envelope workspaceId) → instance (workspaceId, relative cwd)
  新建/恢复文件 View: bind workspaceId+path → resolve current fs instance → mount Renderer
```

- `fs` 每个授权工作区一个随机 `fs-...` 实例；客户端文件 View 持久绑定 `workspaceId + 相对 path`，重连/插件重启后通过 `fs.instances` 重解析 `instanceId`。
- `pty.v1/create` 用信封顶层 `workspaceId` 选根；`pty.list` 返回 `workspaceId` 和相对 `cwd`；省略 `workspaceId` 仅作旧客户端默认工作区兼容。
- Host API 新增 `host.workspace.list/get`；`host.session.get` 不再下发单 `workspaceRoot`；`host.instance.register` 带 `workspaceId`。内置 `pty`/`fs` 插件版本随 P1 同步（实现时按握手校验升级）。
- 权限检查：内核检查 workspace 存在/启用/实例归属/插件 grant；可信插件按有效 `scope = workspace.scopes ∩ pluginGrants[plugin][workspace]` 检查操作（fs.read/write/delete、pty.exec）。禁止把 scopes 当作 OS 隔离。

## 3. 数据流二：终端发现、重新附着与屏幕恢复

```text
托管实例面板:
  panel open/reconnect → pty.v1/list → Shell maps {cwd,cols,rows,createdAtMs} + local openViews
  click "打开视图"/"再开视图" → local View(binding capability+instanceId) → TerminalRenderer → pty.v1/attach
  explicit "结束终端" → confirm → pty.v1/stop → mark matching local Views ended
  create new → pty.v1/create → new View → attach

屏幕恢复（P1b）:
  pty.v1/attach {restore:"snapshot"|"live"}
    live/default → first output frame reset (P0 compatible)
    snapshot → first frame snapshot (visible screen+cursor ANSI redraw) if bounded VT available
               else fallback reset; subsequent delta starts after snapshot
  pump: PTY read → instance VT update (serialized with attach snapshot/registration) → output deltas

主机终端（P1c, optional, default off）:
  hostterm.v1/list → same-UID tmux/screen sessions
  attach → local View + View-scoped mux client PTY → reset-redrawn host session
  close View/stream → detach/destroy client; never kill host session; no pty.v1/stop
```

- `hostterm.v1` 是独立可选 capability/plugin，不混入 `pty.v1` 实例表；客户端实例面板按来源分组，合并显示；主机会话不提供 kill。
- 只有 tmux/screen 会话能被发现；普通 GNOME Terminal/任意 bash 没有可靠外部 API。UI 必须写清边界。
- P1a（客户端实例面板、重新附着、再开视图）、P1b（服务端 VT 可见屏快照 + `restore:"snapshot"` + 客户端 snapshot 处理/回退）、P1c（hostterm.v1 可选插件、tmux/screen 适配器、流关闭通知回收、面板合并）与 P1d（Workspace Registry/state v2 迁移/fs 多实例/pty 工作区选择/客户端选择与布局迁移）已实现；真实主机 tmux/screen 手动测试待实机；P1e 管理面（AdminService/角色/本地 CLI+console/远程 admin）已实现；P1f 插件管理器核心、签名仓库/包存储、动态 pluginhost 与 CLI 已实现；P1g 远程/PWA 管理页与客户端 Extension（declarative/web）已实现；P1h 最终收口已完成。
- 快照只保证可见屏幕+光标；滚动历史/长期回放/跨服务重启不承诺；超 `maxPayload` 或序列化失败回退 reset。

## 4. 数据流三：AdminService → PluginManager → 动态插件

```text
本地 CLI/admin.sock / platform console     远程 Android admin 设备 (admin role, remote=true)
                  \                         /
                   ▼                       ▼
                AdminService（仅角色/本地-远程方法策略/投影/审计）
                   ├─ workspaces / grants / instances / devices / status
                   └─ pluginmgr → signed repo fetch → verify index/Ed25519
                                  → HTTPS download → size/SHA-256 → safe extract
                                  → manifest/version/capability conflict check
                                  → plugin-store + catalog atomic commit
                                  → pluginhost.Reconcile → provider directory → kernel/hostapi
                                  → jobs.get progress; audit
```

- 内置 `pty`/`fs` 只读 catalog；外部插件放 `<stateDir>/plugin-store/`（与会被清空的临时插件数据目录分离）。manifest v1 支持多 capability、包内相对命令、显式 Host API 允许列表。
- 本地根管理入口始终存在：配对、角色授予、工作区根路径、仓库信任根只在本地；远程 admin 可改已有工作区的 label/scope/enabled、plugin grants、插件安装/更新/启停/回滚/移除和状态查询。
- 远端不能传任意 URL/公钥；只能选本地已固定的仓库/插件/版本。插件安装/更新/禁用导致受影响实例/流以 `capability.unavailable`/`stream.expired` 明确失效；不做静默迁移、不自动重试非幂等操作。
- P1 仅 trusted curated 签名插件，同 UID、无 OS 沙箱；manifest `filesystem/devices/network` 只是声明，Host API policy 只强制平台调用边界。第三方/市场要等沙箱。
- P1 的 Android 管理入口先用 PWA 管理页通过 `platform.admin.v1`；原生 Android 壳为 P2 规划（WebView 包 PWA + native bridge + View extension host，TWA 保留，需重新配对）。
- Extension 运行时：P1 只做声明式与 web（隔离 sandbox iframe + 受限 postMessage bridge；P1 不引入短时 token）；资源必须有签名包来源；`webview`/`native` 留 P2。

## 5. P1 接口骨架索引（实现前核对）

| 接口 | 权威位置 | 骨架要点 |
|---|---|---|
| 信封 | [protocol/README.md](../protocol/README.md) | 顶层 `workspaceId?`；`welcome.role?`（提示）；`platform.v1/workspaces.list`；保留 capability `platform.admin.v1` |
| Workspace | [workspaces.md](../server/workspaces.md) | `workspaces.json` schema1；`revision`；默认/legacy；scopes/grants；替换 state v1 单 root（v2） |
| Host API | [host-api.md](../server/plugins/host-api.md) | `host.workspace.list/get`；`host.session.get` 只回 sessionId；instance register 带 workspaceId；按插件策略拒绝 |
| Admin | [admin.md](../server/admin.md) | `status.get`、`instances.list`、workspaces CRUD/update、pluginGrants、plugins/job/devices、`platform.admin.v1` 远程投影 |
| 终端 | [pty docs](../capabilities/pty/README.md)、[hostterm](../capabilities/hostterm/README.md) | `restore`；快照顺序；hostterm list/attach/resize/detach；不 kill |
| 客户端 | [client/extensions.md](../client/extensions.md)、[android-shell.md](../client/android-shell.md) | 实例面板/工作区选择由 Shell 负责；Extension host 不拿设备私钥/长期 token；原生壳 P2 |
| 插件 | [manager.md](../plugins/manager.md)、[manifest.md](../plugins/manifest.md) | manifestVersion 1、多能力；tar.gz；Ed25519 索引；catalog/store；Reconcile |

### 5.1 新增/变更配置键（骨架约定）

- `[admin] remote = false`（默认关闭）。
- `[[workspaces]]`/旧 `workspaceRoot` 只作为首次迁移/种子；运行时权威为 `workspaces.json`（后续 `platform setup`/本地管理创建/修改）。
- `[hostterm] enabled = false`，`sources = ["tmux","screen"]`（P1c 配置；仅授权来源，客户端不能指定命令/socket）。
- `[[pluginRepos]] repoId / indexUrl(https) / publicKeys`（P1f 已定稿；本地配置，`platform setup` 保留；远程只能引用 repoId，不能改 URL/公钥）。CLI 插件操作：`platform plugins list|available|install|update|enable|disable|remove|rollback|operation`；底层 AdminService ops 同名。插件持久目录 `<stateDir>/plugin-store/`。

## 6. 迁移与兼容

| 旧状态 | P1 处理 | 兼容性 |
|---|---|---|
| P0 `state.json` v1 + `workspaceRoot` | 迁移为 `ws-legacy`（full scopes），写 `workspaces.json` 并备份后写 state v2；幂等/崩溃续做 | sessionId 保留；旧发布集回滚需恢复备份（见 storage）。旧 P0 客户端默认工作区仍可用（若授权） |
| P0 设备记录无 role | 加载视为 `operator`；不自动提升 admin | 配对/token 格式不变；admin 需本地 `platform pair --admin`/`devices role` |
| P0 pty 无 `workspaceId`/`restore` | `pty.create` 省略 workspaceId 回退默认工作区；`attach` 省略 restore 走 reset | 旧客户端与旧服务端按各自缺省兼容；新客户端遇旧服务端可去 restore 重试 |
| P0 文件 View 绑定 fs instanceId | 迁移为绑定 `workspaceId + path`；旧布局映射到 ws-legacy；重连按 workspaceId 重解析 | 文件数据不变；新客户端不依赖随机 instanceId 持久化 |
| 旧 `Host API session.get` 返回 workspaceRoot | P1 内置插件升级版本并改为 workspace 列表；不保留双栈 | 混用旧插件会在握手时明确禁用/报版本错误 |
| P0 无插件管理器/Extension | 外部插件从空 catalog 开始；builtins 只读 | 不改变 P0 行为；外部插件未启用时退回纯内置 |

## 7. 阶段顺序（先骨架后实现）

| 阶段 | 内容 | 走通标准 |
|---|---|---|
| P0 ✓ v0.1.0 | 已保存 P0 快照（tag） | commit/tag 保存 |
| P1 设计骨架 | 本页 + 决策 0004/0005/0006 + workspaces/admin/hostterm/plugin manager/extension/native plan | 决策/接口/数据流互相对齐 |
| P1a ✓ | 客户端终端实例面板、重新附着、**再开视图**、stop 仅 pty；按 capability 绑定 | 关闭 Tab 后实例仍在，面板可重开；不误调 stop；单测/E2E（已实现） |
| P1b ✓ | 服务端 VT + `restore:"snapshot"`；Renderer snapshot/reset 回退；并发顺序 | 关闭/刷新后可恢复屏幕；快照/回退/并发测试；旧客户端 reset（已实现） |
| P1c ✓ | `hostterm.v1`（tmux/screen 适配器、默认关闭、无 kill、流关闭回收）+ 面板合并 | fake mux 单测；fake tmux E2E；真实 mux 实机手测待做（已实现） |
| P1d ✓ | Workspace registry + 迁移 + fs 多实例/pty 工作区选择 + 客户端工作区绑定 | 旧状态迁移幂等；两个 workspace fs/pty 走通；hostRoot 不出现在客户端/错误（已实现；E2E 两工作区选择/终端 cwd 通过；scope/grant 初版强制随本阶段） |
| P1e ✓ | AdminService/roles/本地 CLI/console/remote 开关 + scope/grant 运行时即时生效 | 权限拒绝/即时生效（全量 fs/pty 重载需 force）；operator/admin/local-only/remote-disabled 测试；console 仅临时回环（已实现；plugins.install/jobs 已由 P1f 接入） |
| P1f ✓ | plugin manager + 签名 repo/catalog/store + pluginhost Reconcile + 实际可控插件（首个切片） | 安装/启用/更新/禁用/回滚/卸载及失败回滚；动态 provider；受影响实例/流明示失效（核心、CLI 与真实 external process 集成测试已实现；PWA 管理页/Extension 待 P1g） |
| P1g ✓ | PWA 管理页 + remote admin 一键安装/更新 + Extension declarative/web（按首个插件需求） | E2E 从管理员设备发起安装/更新；operator 拒绝；Extension 隔离/令牌测试（已实现；admin 页 + decl/web iframe sandbox + bridge 测试/E2E） |
| P1h ✓ | 文档/handoff/README/发布 smoke、测试记录；原生壳仅 P2 规划 | 检查全绿、Git 快照保存（已收口；真实主机/Tailscale/Android 真机验证待外部环境） |
| Wave 3 设计冻结 | DSH Web 首切片：独立 app origin（第二 Tailscale Serve 端口）、平台内置 DSH 适配器、`webapp.v1` list/open/renew/close、bootstrap/服务端 DSH cookie、PWA `webapp` Renderer | 设计文档/接口/配置见 [server/webapps.md](../server/webapps.md)、[client/webapp-view.md](../client/webapp-view.md)；实现与 E2E 待做 |

> 先功能后广度：P1a 的客户端面板优先级最高（直接解决“实例变野指针”）；随后 P1b/P1d 作为独立数据流并行推进，再统一接入 AdminService/plugin manager。每阶段先写接口/单测，再实现，最后补跨层走通。

## 8. 验收与测试骨架（跨阶段）

- 单元级：registry 校验/迁移、scopes 交集、enforcement 拒绝、fs 路径越界、VT 快照/回退、hostterm 解析/回收、manifest/包校验/签名/冲突、role/local-only/remote 策略、Extension token/隔离。
- 走通级（fake host/临时 repo/临时 home）：服务端装配 + 真实 WSS/CLI；PTY/FS 多 workspace；插件安装→禁用→回滚；admin 远程禁用/启用；console 临时端口；所有响应/日志/错误扫描无 `hostRoot`/token/私钥/终端内容。
- 浏览器 E2E：现有 5 项保留；新增“关闭终端 Tab → 打开实例面板 → 重新附着/恢复画面”和（后续）工作区选择/管理页远程安装；CSP 仍严格。
- 安全/边界：明确同 UID 无沙箱下不可承诺的能力；hostterm 不 kill、不接 GNOME Terminal；远程 admin 默认关闭；`/` 不默认暴露，root 仅本地显式配置。
- 性能/带宽：快照只传可见屏，不回放全部历史；插件下载/安装有超时/大小限制和进度；不增加额外隧道/端口。

## 9. 仍待收口（实现期填写/不阻塞骨架）

- 原生壳的 WebView 兼容/Keystore/迁移细节（P2；见 android-shell.md）。
- Extension declarative 组件/effects schema、web iframe 隔离/路由/bridge 已按 design/client/extensions.md §9 冻结；web 模式为 sandbox opaque iframe + 包内自包含 HTML + 受控 postMessage bridge（P1 无短时 token，后续若引入需 view/extension/audience 绑定）。
- plugin manager 的 job 取消/超时边界（P1f 当前无单独取消操作；Close 取消在途操作）与仓库索引缓存/防回滚增强。
- 主机 mux 会话是否按 workspace/根过滤、是否提供 kill（P1 不提供；后续高风险另议）。
- 是否将托管终端改成 mux-backed 的 `pty.v2`/持久会话（后续另立决策，不在 P1）。
