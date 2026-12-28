# P0 PWA 壳

P0 客户端选择**浏览器 PWA**，用 TypeScript 实现；终端使用 xterm.js。具体 UI 框架不锁定，但必须满足本文的浏览器约束和 [shell.md](shell.md)、[connection.md](connection.md)、[host-api.md](host-api.md) 的边界。

## 运行形态

- 服务端同时提供 PWA 静态资源与 WSS 接口，二者在浏览器看来是**同源 HTTPS**；不依赖跨域、第三方 CDN 或外部页面。
- 可以安装到 Android 主屏幕（manifest/图标/独立窗口）；P0 可选提供最小 Service Worker 来缓存静态资源并处理版本更新，**不提供离线业务**、后台同步或离线队列。
- 页面刷新/被杀后，浏览器内存中的连接、流游标和 Renderer 状态全部丢失；Host API 的本地偏好和 Shell 的布局/视图定义按本地持久化规则保留（见 [shell.md](shell.md)）。
- 无浏览器插件、无 WebView 扩展、无客户端原生代码；P0 不加载第三方脚本。

## HTTPS 与证书信任

浏览器中的 WebSocket 不暴露服务端证书，JavaScript 无法做证书固定；PWA 必须通过浏览器/操作系统信任的 HTTPS 来源加载。决策 0001 §7 的“配对码携带指纹固定证书”适用于未来原生客户端，不适用于 PWA。

[决策 0002（已确认）](../decisions/0002-pwa-tls-trust.md) 选择 **A：Tailscale HTTPS**：

1. 用 Tailscale 为节点的 `*.ts.net` 名称提供受信任证书（如 `tailscale cert` / `tailscale serve`），并把 HTTPS/WSS 反向代理到只监听本机的平台服务。
2. PWA 静态资源与 WSS 同源（同一个 `https://<node>.<tailnet>.ts.net` 入口）；平台自己的配对/设备认证不变，不把认证外包给 Tailscale。
3. 平台本地 CA 安装方案**不在 P0 实现**；若将来需要不使用 Tailscale 的入口，另立决策。

P0 客户端不实现证书固定、不做“忽略证书错误继续连接”的选项。TLS 必须来自浏览器信任的入口；安全上下文（WebCrypto、剪贴板、Service Worker 等）依赖 HTTPS。部署文档再给出具体的 Tailscale 证书/代理配置步骤。

### 可选 Android TWA 启动器（2026-12-18 已确认）

在不改变本页 PWA 实现与安全边界的前提下，可提供一个可选的 Android TWA 启动器 APK：它只打开同一个固定的 Tailscale HTTPS 入口，让用户从主屏像独立应用一样启动 PWA；不含业务逻辑、远程管理 API 或本地业务缓存。它依赖 Chrome/Custom Tabs 与 Digital Asset Links（`/.well-known/assetlinks.json` 的包名 + 签名指纹）；验证不可用时会退回带工具栏的浏览器体验。包名、签名、构建和真机步骤见 [决策 0003](../decisions/0003-android-twa-launcher.md) 与 [Android TWA 说明](../../docs/android-twa.md)。TWA 不是原生业务壳，不替代本页的 PWA 方案；iOS 与未来原生壳不在本决定范围。

## 安全存储与凭据

- 设备私钥由 WebCrypto 生成不可导出密钥，保存在 IndexedDB；**拿不到 Android Keystore 等硬件安全存储**。短期 token 放内存，不写入 URL、日志或页面标题。
- 凭据只由连接层使用，不通过 Host API 暴露给 Renderer；设备撤销/重新配对流程由安全文档定义。
- 本地存储的只是设备密钥、连接设置和 UI 偏好（布局、文件视图偏好等），不缓存终端屏幕、文件内容或服务端业务状态。
- **入口源必须稳定**：设备私钥与 `deviceId` 存在该 HTTPS 源的 IndexedDB 中；Tailscale 节点名（`*.ts.net`）或入口源变化后旧密钥不可读，旧的 `deviceId` 记录也无法使用。部署应固定主机名；发生源变化时客户端清理本地设备状态并按新设备重新配对，CLI 撤销旧设备。
- PWA/CSP 等安全加固（禁止第三方脚本、限制来源、禁止任意内联）由安全文档细化；P0 先保证不加载不可信内容。

## 浏览器能力限制

| 能力 | P0 实现 | 已知限制 |
|---|---|---|
| 后台连接 | 前台保持 WSS；断线后重连 | Android Chrome 可能冻结/杀掉后台标签页，连接不可长期可靠；服务端保留流，回前台后恢复或按流过期重建 |
| 蓝牙键盘/快捷键 | xterm.js 捕获并转成终端字节；少量本地快捷键（复制/粘贴等） | 浏览器会拦截部分组合键（如 Ctrl+W/Ctrl+T）；中文 IME/组合输入由 xterm.js 处理；无法保证所有桌面快捷键 |
| 剪贴板 | `navigator.clipboard` | 通常需要用户手势/权限；被拒绝时显示失败 |
| 文件选择 | `<input type="file">`/File API，读取时按块切片 | 只能选浏览器提供的文件，不能任意浏览设备目录 |
| 文件保存 | Blob + 下载 | 大文件占用页面内存；不能保证“另存为”对话框；不能边下载边落盘（后续原生壳改进） |
| 通知 | Notification API（可选） | 需要权限；依赖浏览器/页面生命周期，不能保证后台即时提醒 |
| 本地存储 | IndexedDB / localStorage | 可能被用户清理；容量有限；不能替代服务端状态 |
| 离线 | 不做 | 断网时只显示连接状态，不能在本地编辑/提交 |

页面进入后台或锁屏时，连接层可能无法及时收包/心跳；恢复可见时按 [connection.md](connection.md) 的规则检查并重连。Renderer 不做“假装仍在运行”的离线交互。

## PWA 与本地文件

- **上传**：文件 Renderer 通过 Host API 选择 `File`，用 `fs.upload` 打开流，按块读取 `File.slice()` 作为 payload，发送到服务端；大文件不需要一次读入内存。
- **下载**：`fs.download` 的块进入本地缓冲区（P0 用 Blob 组装）；完成后通过 Host API 触发浏览器保存。会话内断线可按已收字节 `offset` 继续，页面刷新后未保存的部分丢失，重新下载。
- 不依赖 File System Access API、OPFS 或原生存储权限作为 P0 主路径；后续如需降低大文件内存占用，优先考虑原生壳或更完善的浏览器下载策略。
- 上传/下载进度由 Renderer 计算（已发送/已确认或已接收字节）；P0 不传周期性的进度消息。

## 何时切原生壳

P0 之后，如果日常使用中出现以下任一情况，按决策 0001 §5 评估原生 Android 壳（Kotlin/Flutter 等）或原生壳 + 系统 WebView 的混合形态：

- 后台连接/锁屏恢复成为明显痛点，浏览器生命周期无法满足；
- 蓝牙键盘快捷键、IME、文本选择/复制粘贴体验不足；
- 需要硬件安全存储、可靠通知、系统文件选择/保存或流式下载到磁盘；
- 大文件传输、终端渲染、输入延迟等性能不达标；
- 需要原生 Shell 之外的系统能力。

切换时保留协议、流/缓存层和 Renderer 数据层，只替换 Shell、Host API 适配和 WebView/原生渲染承载。原生壳可以按决策 0001 §7 做证书固定。

## P0 不做

- 原生 Android 应用（可选 TWA 启动器只是对 PWA 的薄包装，见上方说明）、iOS 客户端。
- 离线模式、本地持久化业务状态、Service Worker 后台同步。
- 多页面/多窗口共享连接、浏览器扩展。
- 客户端扩展（插件母）、WebView 承载、声明式视图。
