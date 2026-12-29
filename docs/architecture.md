# 架构总览

本文是面向使用者和新开发者的架构摘要；架构语义以 [design/README.md](../design/README.md) 及其子文档为准。实现细节和历史记录见 [docs/impl/README.md](impl/README.md)。

## 定位

Platform 把 Ubuntu 工作区以“语义协议”而不是像素流暴露给 Android 平板：服务端执行终端、文件、浏览器/网页任务和受管应用；客户端负责本地 UI、输入法、布局与交互。目标是低带宽、可重连、适合移动网络，而不是通用远程桌面。

```text
Android 客户端（PWA / TWA / 原生 WebView 壳）
  Shell / ViewHost / Renderers（终端、文件、浏览器、应用、管理）
        │  WSS + TLS（Tailscale HTTPS），请求/流/重连
        ▼
platformd（Ubuntu，用户级 systemd）
  ├─ Core：配对/设备认证、Session、实例路由、流管理、Host API、管理面
  ├─ Core services：workspaces、webapp 网关、webtask、审计、流量、插件管理
  ├─ 插件进程：pty / fs / hostterm / 受管 dsh / code-server / browser
  └─ 静态 PWA（同一 Tailscale 入口）
        │
        ├─ 工作区文件（/home/<user>/workspace 等）
        ├─ DSH / code-server（独立 app origin + loopback 网关）
        └─ 可选 Headless Chromium / 外部网络出口
```

## 服务端

- `platformd` 是单一控制平面：握手、设备认证、Session、能力实例路由、流缓存/游标/背压、插件监管、管理面。
- 核心状态留在服务端；客户端只保存布局、输入草稿和缓存。关闭 View 不等于停止服务端实例。
- 核心服务不通过插件实现：鉴权/配对、管理 AdminService、工作区 registry、Web 应用网关、`webtask`、审计、流量统计、插件管理器。
- 插件是独立子进程，通过本地 Unix socket RPC 与内核通信；插件只拿受控 Host API，不直接接触客户端 WSS。
- 所有外部入口只有 Tailscale Serve HTTPS；`platformd` 自身只监听回环地址。

## 客户端

- **PWA**：TypeScript + Vite；严格同源 CSP；连接层负责自动重连、请求/流/心跳；Shell 管理 View 与布局。
- **Renderer**：终端、文件、语义浏览器、Web 应用、管理面等平台内置 UI。
- **Android TWA**：可选薄启动器，实际页面由服务器托管的 PWA 提供。
- **原生 Android 混合壳（`Platform Native`）**：独立包 `com.platform.pwa.shell`，WebView 加载同一 PWA；提供 SAF 文件选择、系统下载、PWA Blob 保存桥、分享 URL、本地取送 WebView、APK 自更新。与 TWA 并存，各自独立配对。

## 能力

| Capability | 提供者 | 用途 |
|---|---|---|
| `platform.v1` | core | 核心平台操作：流附着/分离、工作区列表、extension 列表、连接状态 |
| `fs.v1` | `platform-fs` 插件 | 工作区文件浏览/读写/流式上传下载 |
| `pty.v1` | `platform-pty` 插件 | 远端终端 PTY、快照、输入输出流 |
| `hostterm.v1` | `platform-hostterm` 插件 | 发现/附着 tmux/screen 主机会话（默认关闭） |
| `browser.v1` | `platform-browser` 插件 | 服务端 headless Chromium 语义浏览（调试/兜底/执行器） |
| `webapp.v1` | core + `dsh`/`code-server` 插件 | 受控 Web 应用 View |
| `dshremote.v1` | core + DSH 插件 | 只读 DSH 会话快照 |
| `webtask.v1` | core | 服务器直连下载探测/后台任务/持久化/重试 |
| `platform.admin.v1` | core | 管理面；owner 模式所有配对设备，managed 模式需 admin+remote |

## 网页取送与文件

- 公开直链：文件视图“从网页取回”→ `webtask.probe/download` → 工作区。
- 需要登录：客户端 Chrome/原生本地取送 WebView 持有会话；文件经平板中转；服务器不接收 Cookie。
- 原生壳“发送到网页”：工作区文件经 `fs.v1` 流式暂存到原生私有目录 → 网页文件选择器可选择服务器暂存文件或本地文件。
- 文档：[web-transfer-v2.md](../design/client/web-transfer-v2.md)、[deploy.md](deploy.md)、[usage.md](usage.md)。

## 管理、配置与审计

- 管理页 8 个分区：概览、设备与访问、工作区、插件、应用、任务、诊断、配置。
- owner 模式所有未撤销配对设备为 effective owner；managed 模式为 admin + remote。
- 仓库信任根、TLS/监听、`[admin] mode`、DSH/code-server/浏览器命令和秘密始终本地配置；白名单插件设置可通过 owner 客户端写入 `plugin-settings.json`，重启生效。
- 管理变更审计写入有界 `audit.jsonl`；WebTask 元数据写入 `webtask/jobs.json`，不保存 URL。

## 安全边界

- 传输：Tailscale HTTPS/WSS；设备 ECDSA 配对与撤销；token 短期、服务端校验。
- 插件与平台同 UID、**无 OS 沙箱**；仓库签名/包校验/插件信任是供应链边界，不是进程隔离边界。
- `owner` 是单用户受信任模式，不是多用户隔离。
- PWA 严格 CSP、同源、无第三方脚本；PWA 的 `platform.admin.v1` 不是权限依据，服务端每次请求重新检查。
- 详细规则：[design/security/README.md](../design/security/README.md)。

## 当前边界

- 真实 Android 平板/折叠屏/IME/第三方站点登录需真机确认；模拟器和 ARM64 VM 已覆盖构建、服务端/客户端单测与部分 Android 流程。
- 原生壳默认使用前台服务保持 WebView 进程；Android 仍可强制回收，TWA/PWA 不能使用该机制。
- 浏览器 View 是语义截图浏览器，不是完整桌面/浏览器替代；Tailscale 直连/DERP 路径诊断尚未实现。
- 网页取送尚未实现自动登录/验证码、自动下载回传工作区；本地取送页是受控最小 WebView。
- code-server profile 同步默认关闭；扩展复制可能受 VS Code 版本、扩展许可证影响。
- 原生 APK 更新是“下载 + 系统安装确认”，不能静默安装；服务器更新仍需本机执行。

## License

根目录 [LICENSE](../LICENSE) 为 [MITNC-1.1](https://github.com/the-shop/mitnc)（MIT + No Capture，`LicenseRef-MITNC-1.1`，source-available；非 OSI 开源）。
