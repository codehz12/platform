# 客户端设计

| 项目 | 内容 |
|---|---|
| 状态 | P0 设计初稿 + P1 增补（终端实例面板/工作区选择/Extension/原生壳规划）+ Wave 2 插件中心 + Wave 3 DSH Webapp View 设计 |
| 日期 | 2026-12-20 |
| 范围 | PWA 客户端：Shell/View Host、连接与协议状态、Renderer、Host API、PWA 运行约束 |
| 相关文档 | [协议骨架](../protocol/README.md)、[能力契约](../capabilities/README.md)、[决策 0001 §5](../decisions/0001-p0-baseline.md)、[决策 0002（已确认）](../decisions/0002-pwa-tls-trust.md)、[P1 骨架](../plan/p1-skeleton.md)、[决策 0004](../decisions/0004-terminal-sessions-and-snapshots.md)、[0006](../decisions/0006-plugin-manager-extension-and-native-shell.md) |

P0 客户端是运行在 Android 平板浏览器中的 **PWA**（TypeScript）。它只负责本地交互、渲染和本地视图状态；业务状态（PTY、文件、实例、流缓存）都在服务端。所有网络通信走一条 WSS 连接，通过内核访问能力。

## 客户端组件

```text
┌──────────────────────── PWA（浏览器安全上下文）────────────────────────┐
│ Shell / View Host                                                      │
│   ├─ 标签页 / 分屏 / 焦点 / 布局（纯客户端）                           │
│   ├─ View 注册表、View 生命周期、本地持久化                           │
│   └─ 客户端 Host API 的实现（Web API 适配）                            │
│                                                                        │
│ Renderers                                                              │
│   ├─ 终端 Renderer（xterm.js）                                        │
│   └─ 文件 Renderer（列表 / 上传 / 下载）                              │
│                                                                        │
│ Renderer Context                                                       │
│   ├─ 能力客户端（发请求、打开/消费流）                                │
│   └─ Host API（剪贴板、文件选择、标题、存储……）                       │
│                                                                        │
│ Connection / Protocol 层                                               │
│   ├─ 认证连接、hello/welcome、心跳、自动重连                          │
│   ├─ 请求/结果关联、流注册表、seq/ack、未确认缓冲、背压              │
│   └─ stream.attach 恢复、流过期通知                                   │
│                                                                        │
│ PWA 运行时：IndexedDB / WebCrypto / localStorage / File API           │
└────────────────────────────────────────────────────────────────────────┘
                                │ WSS（单连接，多路复用）
                                ▼
                         Server Kernel
```

## 组件职责

| 组件 | 职责 | 不负责 |
|---|---|---|
| Shell / View Host | 标签页、分屏、焦点、布局；View 生命周期；本地持久化；组合 Host API；只决定用户看到的壳 | 不持有业务状态；不直接发网络帧；不解析能力数据 |
| Connection / Protocol | 握手/认证、请求/结果、流注册与复用、seq/ack、未确认缓冲、重连恢复、心跳 | 不解释流 payload；不实现终端/文件业务；不管理布局 |
| Renderer | 能力 UI：终端画面/文件列表；消费流并确认；按能力契约发请求；视图本地状态 | 不建连接；不停止服务端实例；不持久化为权威状态 |
| Client Host API | 给 Renderer（及未来客户端扩展）的服务：剪贴板、标题、文件选择、通知、本地存储等 | 不直接暴露原始 WebSocket；不把设备私钥给 Renderer |
| PWA 运行时 | 浏览器能力、安全存储、页面生命周期 | 不保证后台一直运行；不承诺离线业务 |

## 关键边界

- **服务端是业务状态权威**：PTY、文件、实例、流缓存都在服务端；客户端只存 UI 状态和少量本地偏好。
- **View 管理只在客户端**：新建/关闭 Tab、分屏、焦点、布局不请求服务端；关闭 View 只卸载本地视图并 detach 流，不停止实例。
- **一条连接**：所有 View/能力复用一条 WSS；View 之间靠 `streamId`、`requestId` 和本地 owner 映射隔离。
- **Renderer 不直接碰连接**：通过 Shell 注入的 Renderer Context 使用能力客户端和 Host API；未来客户端扩展也只能拿到受作用域的接口。
- **P0 没有** Client Extension、WebView、声明式视图、effects、动态下载插件；P0 只有两个内置 Renderer。P1 增加 declarative/web Extension 宿主与实例面板/工作区选择；webview/native 扩展与原生 Android 壳为 P2 规划（见 [extensions.md](extensions.md)、[android-shell.md](android-shell.md)）。
- **Wave 3 Webapp View**：PWA 通过 `webapp.v1` client 发现/打开平台内置 DSH Web；新 `webapp` Renderer 绑定稳定 `appId`，在独立 app origin 的 iframe（`allow-scripts allow-same-origin` 等最小 sandbox）中加载，使用平台 bootstrap 页 + 一次性 token 握手；布局不存 origin/token/viewId，关闭/重连/DSH 不可用时显示可见错误并移除旧 iframe。PWA `frame-src` 仅增加配置的 app origin；PWA `script-src`/`connect-src` 不放宽。规范见 [webapp-view.md](webapp-view.md)。
- **Wave 2 插件中心**：PWA 的插件管理从通用“管理”（AdminPanel）拆为独立一级 overlay（工具栏/首页“插件”），只对 admin+remote 且 `welcome.capabilities` 含 `platform.admin.v1` 的连接显示；只复用既有 `platform.admin.v1` ops，不写入布局、不是服务端插件。管理页继续承担工作区/pluginGrants/设备/状态（含只读插件计数），不再承载插件安装/更新主流程。规范见 [plugin-center.md](plugin-center.md)。
- PWA 的 TLS 信任不能固定证书；已确认采用 Tailscale HTTPS，见 [决策 0002](../decisions/0002-pwa-tls-trust.md) 与 [pwa.md](pwa.md)。

## 文档索引

- [shell.md](shell.md)：View Host/Shell、标签页/分屏/焦点、View 生命周期、本地持久化。
- [connection.md](connection.md)：连接层、握手、请求/流状态、seq/ack、未确认缓冲、重连与错误。
- [host-api.md](host-api.md)：客户端 Host API（向 Renderer 提供的宿主服务）。
- [pwa.md](pwa.md)：PWA 技术约束、HTTPS/证书、存储、文件与后台限制。
- [renderers/README.md](renderers/README.md)：Renderer 契约与通用规则。
- [renderers/terminal.md](renderers/terminal.md)：终端 Renderer（xterm.js）。
- [renderers/files.md](renderers/files.md)：文件 Renderer。
- [extensions.md](extensions.md)：P1 客户端 Extension（declarative/web）宿主与隔离。
- [plugin-center.md](plugin-center.md)：Wave 2 PWA 插件中心 overlay（admin+remote）、受信任市场概览、本机 console/CLI 分工、测试与切片。
- [webapp-view.md](webapp-view.md)：Wave 3 DSH Web 的 PWA Webapp View/iframe/bootstrap/重连与 CSP 设计。
- [android-shell.md](android-shell.md)：P2 原生 Android 改壳规划（WebView 包 PWA + native bridge）。

## P0 明确不做

- 原生 Android 壳（保留切换位置；后续按决策 0001 §5 评估）。
- 客户端扩展运行时、WebView 承载、声明式 UI、本地 Agent。
- 离线读写/离线队列：断网时界面进入重连状态，业务仍在服务端运行；不做本地权威副本。
- 多窗口/浏览器标签页共享同一连接（P0 单页面应用）。
- 端到端加密（传输由 TLS 保护；P0 不做额外应用层加密）。

- [dshremote-view.md](dshremote-view.md)：Wave 5 PWA DSH 语义“任务”视图（`dshremote.v1`、renderer、只读列表/详情、无自动轮询）。

- [unified-management.md](unified-management.md)：Wave 6 PWA 统一“管理”overlay（概览/设备/工作区/插件/应用/任务/诊断/配置），合并 AdminPanel 与 PluginCenter；owner 模式操作。

- [browser-view.md](browser-view.md)：Wave 7 PWA 语义浏览器视图（browser.v1 Renderer）。

- [web-download.md](web-download.md)：Wave 9 文件视图“网页下载”面板（服务器 probe 后直连下载/回退客户端交接）。

- [android-native-shell-p2-1.md](android-native-shell-p2-1.md)：Wave 10 原生 Android 混合壳 P2-1（WebView + SAF + 原生 Blob 保存桥）。

- [management-actions.md](management-actions.md)：Wave 11 管理页待处理事项/设备治理/任务中心/重连与下载取消语义。

- [management-persistence-audit.md](management-persistence-audit.md)：Wave 12 WebTask 任务持久化与管理审计时间线。

- [audit-denial-retry.md](audit-denial-retry.md)：Wave 13 策略拒绝审计与 WebTask 内存重试。

- [web-transfer.md](web-transfer.md)：Wave 14 定稿：网页取送（本地最小 WebView + PWA broker + 服务器工作区文件桥）。

- [web-transfer-v2.md](web-transfer-v2.md)：Wave 14 网页取送（Chrome/分享、本地取送 WebView、服务器文件桥）。

- [client-update.md](client-update.md)：Wave 15 客户端版本检查、兼容提示与原生 APK 更新。

- [network-status.md](network-status.md): Wave 16.

- [code-server-profile-sync.md](../server/code-server-profile-sync.md): Wave 16.（服务端）
