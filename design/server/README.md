# 服务端设计

| 项目 | 内容 |
|---|---|
| 状态 | P0 设计初稿 + P1/P2 增补（workspaces/admin/webapps 等） |
| 日期 | 2026-12-18 |
| 范围 | 服务端组件、内核控制平面、Session、流管理器、插件宿主、Host API、持久化 |
| 相关文档 | [协议骨架](../protocol/README.md)、[能力契约](../capabilities/README.md)、[决策 0001](../decisions/0001-p0-baseline.md) |

P0 的服务端是一个**单进程内核 + 每个插件一个子进程**的形态，运行在 Ubuntu 用户环境中；没有容器、没有多用户调度、没有 Session Agent 容器。服务端持有工作区、终端/文件实例和全部业务状态；客户端只负责渲染和本地视图管理。

## 组件图

```text
                       TLS/WSS
  Client  ◀──────────────────────────▶  Server Kernel（单进程）
                                          ├─ 连接/握手/认证入口
                                          ├─ Session 与工作区元数据
                                          ├─ 请求路由 + 权限/会话校验
                                          ├─ 实例注册表（元数据）
                                          ├─ 流管理器（seq/ack/缓存/背压/恢复）
                                          ├─ 插件宿主（启动、监管、重启）
                                          ├─ 服务端 Host API 的宿主侧
                                          └─ 状态存储（JSON）
                                                     │ Unix socket 本地 RPC
                             ┌───────────────────────┴───────────────────────┐
                             ▼                                               ▼
                     终端插件（子进程）                              文件插件（子进程）
                     PTY / shell / 实例                             工作区根 / 文件操作 / 上传临时状态
                             │                                               │
                             └──────────────── 工作区（文件系统、工具链、环境） ────────────────┘
```

## 组件职责

| 组件 | 职责 | 不负责 |
|---|---|---|
| 内核（Kernel/Gateway） | WSS 连接、握手与版本、Session 绑定、信封校验、请求路由、错误映射、权限边界、实例注册表、平台操作（stream.attach/detach） | 不解析能力 `op`/`params`/payload；不做终端/文件业务 |
| 流管理器 | 流 ID、序号、确认、缓存、保留期、重连附着、背压、流结束/过期、清理 | 不理解流内容；不生成业务快照 |
| 插件宿主 | 启动插件子进程、Unix socket 本地 RPC、能力注册与校验、健康/崩溃检测、重启退避、优雅关闭 | 不做容器隔离；P0 不管理第三方插件安装 |
| 终端插件 | 实现 `pty.v1`：PTY、shell 进程、实例、输入/输出流 | 不解析 VT 画面；不做 tmux/持久化 |
| 文件插件 | 实现 `fs.v1`：工作区根、文件操作、流式下载/上传、临时文件 | 不提供 watch/搜索/多根 |
| Session/工作区 | 持久化默认 Session、工作区根路径；工作区是真实文件系统与工具链环境 | 不存客户端 View/布局 |
| 状态存储 | Session 元数据、设备记录、插件私有目录等少量持久状态（JSON） | 不存业务数据的主体（文件在磁盘，终端状态在插件内存） |
| 管理 CLI | 经运行目录中的 `admin.sock`（0600、同 UID）调用运行中的内核：生成配对码、列出/撤销设备、状态检查；不直接写状态文件 | 不提供远程/网页管理入口（P0） |

## P0 假设与边界

- 单用户、一个默认 Session、一个工作区根；每个 P0 能力只有一个首方插件实现。
- PWA 静态资源由同一个 HTTPS 入口提供（可由内核的静态文件处理器或部署层反向代理完成）；静态资源不属于能力协议，也不经过请求路由/权限路径。
- 插件是内核的子进程，同一 UID；P0 只做进程级隔离，不做容器/seccomp/AppArmor。
- 插件持有实例和领域状态；内核只保留路由必需的元数据（实例归属、流状态等）。
- 实例**不持久化**：插件或内核重启后终端实例消失，文件实例在插件重新启动后按工作区根重建。
- 不处理多 Session 调度、第三方插件安装/升级/市场、Windows 节点、Agent Tool Bridge。
- 配对、设备密钥、TLS 信任与设备认证见 [安全设计](../security/README.md)、[配对](../security/pairing.md)、[传输认证](../security/transport.md)；P0 PWA 的 TLS 信任已确认采用 Tailscale HTTPS，见 [决策 0002](../decisions/0002-pwa-tls-trust.md) 与 [客户端 PWA 页](../client/pwa.md)。
- 服务端拥有完整信任；P0 的插件是首方可信代码。操作级权限/审批不阻塞 P0，但内核的会话与实例边界从现在起就保留。

## 文档索引

- [kernel.md](kernel.md)：内核控制平面——连接、请求路径、路由、实例注册、权限边界、错误映射。
- [session.md](session.md)：Session 对象、默认 Session、工作区、与实例/连接/持久化的关系。
- [streams.md](streams.md)：流管理器——创建、序号、确认、缓存、背压、恢复、过期与清理。
- [storage.md](storage.md)：P0 持久化状态、目录布局、写入方式与清理。
- [webapps.md](webapps.md)：Wave 3/3b DSH Web 首切片（独立 app origin、`webapp.v1`、bootstrap/会话/网关；Wave 4 后 DSH 适配器所有权见 webapps-plugin.md）。
- [webtask.md](webtask.md)：Wave 9 服务端直连下载探测/下载（`webtask.v1`，无 Cookie 探测 + 工作区后台 job）；Wave 12 job 元数据持久化/重启中断标记；Wave 13 内存 URL 重试（`retry`/`list.retryable`，URL 不落盘）；
- [browser.md](browser.md)：Wave 7 受管内置 `platform-browser` + `browser.v1`（headless Chromium/CDP、截图/语义元素/输入导航）；
- [observability.md](observability.md)：服务器流量/网络日志（listener 字节、WSS 连接/流计数、journald 输出）；
- [owner-mode.md](owner-mode.md)：Wave 6 单用户 owner 模式（`[admin] mode`、有效 owner、远程 pair/revoke/workspace 管理、配置仍 local-only）；
- [webapps-plugin.md](webapps-plugin.md)：Wave 4 A1 受管内置 DSH 插件、Host API `webapp.register/unregister`、插件中心启停/状态、受管内置状态与生命周期（已实现）。
- [dsh-remote.md](dsh-remote.md)：DSH Remote/语义客户端调研；Phase 0 只读 Go POC/CLI 已实现。
- [dshremote-protocol.md](dshremote-protocol.md)：Wave 5 `dshremote.v1` 平台只读协议（sessions.list/snapshot）与代理服务，已实现。
- [webapps-multiapp.md](webapps-multiapp.md)：Wave 5 A2 多 app/每 app origin + `platform-code-server` 受管插件，已实现。
- [code-server.md](code-server.md)：code-server 接入设计/独立 origin/认证/SW/CSP 与 standalone POC；A2/受管插件已实现，Wave 7 线上部署启用并验证 workbench（4.151.0、8444 Serve）。
- [plugins/README.md](plugins/README.md)：插件宿主与插件进程生命周期、崩溃重启。
- [plugins/rpc.md](plugins/rpc.md)：内核 ↔ 插件的 Unix socket 本地 RPC 帧格式与握手。
- [plugins/host-api.md](plugins/host-api.md)：服务端 Host API（流、实例注册、Session 信息、权限边界）。

## P0 不实现的部件

- 独立的 Session Agent 容器 / 每用户容器 / 插件容器沙箱（后续安全阶段）。
- 插件安装器、插件包 manifest 校验、签名、市场、第三方插件管理（见 [插件设计](../plugins/README.md) 与 [隔离/沙箱](../security/sandbox.md)）。
- 多 Session、多用户、RBAC、每用户配额。
- Agent 运行时与 Tool Bridge；Agent 内部工具不经过本服务端控制平面。
- 服务端业务快照/持久化检查点；终端恢复只依赖有界流缓存。

- [plugin-settings.md](plugin-settings.md)：Wave 17 客户端可编辑的白名单插件配置（owner/local；重启生效）。
