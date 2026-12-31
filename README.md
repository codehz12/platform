# Platform

Ubuntu 上的插件化低带宽远程应用平台：在 Android 平板上通过语义协议操作远端 Ubuntu 工作区，不传输通用桌面像素流。服务端运行 `platformd` 与受管插件，客户端使用 PWA（可安装为 TWA 或原生 Android 混合壳）。

> 设计树 [design/README.md](design/README.md) 是权威架构来源；实现历史与裁决记录在 [docs/impl/README.md](docs/impl/README.md) 与 [docs/handoff.md](docs/handoff.md)。本文只提供当前状态、快速入口和目录地图。

## 当前能做什么

| 能力 | 状态 |
|---|---|
| 配对、设备认证、TLS/Tailscale HTTPS、自动重连 | 已实现；设备角色/owner 模式/撤销/重命名 |
| 终端 `pty.v1`、主机终端 `hostterm.v1` | 已实现；快照恢复、多工作区、断线重连 |
| 文件 `fs.v1` | 已实现；分块弱网上传/断点续传、下载、工作区路径边界 |
| Web 应用 `webapp.v1` | 受管内置 `dsh` 与 `code-server`；统一 `platformd` 受控 origin 网关 |
| 语义浏览器 `browser.v1` | 受管内置 `platform-browser`：headless Chromium、CDP、截图/元素/点击/输入；移动 HCI 重构 |
| 网页取送 `webtask.v1` | 公开 URL 无 Cookie 探测、后台下载到工作区、进度/取消/状态、任务跨重启持久化、进程内重试 |
| 管理面 `platform.admin.v1` | owner/受管模式；PWA 统一管理页 8 分区；概览待处理、设备在线/重命名、插件+WebTask 任务、诊断与审计时间线 |
| PWA/TWA 客户端 | 文件、终端、应用、浏览器、任务、管理；CSP/同源/WSS；可安装 Android TWA |
| 网页取送（客户端/原生） | 文件视图“从网页取回”；每文件“发送到网页”；Android Share Target 分享 URL 预填；原生壳最小本地取送 WebView（http/https）；PWA 暂存工作区文件 → 网页文件选择器（本地/服务器文件）；Chrome 负责登录/发现；不做通用浏览器/自动验证码 |
| 客户端更新 | `update.json` 清单（版本/最低支持/SHA/相对或 GitHub Release APK URL）；原生壳版本注入；PWA 检查并提示更新；原生桥下载 APK、校验 SHA/包/版本后调起 Android 用户确认安装；服务器更新仍由本机执行 |
| 原生 Android 混合壳 P2-1 | 独立 `com.platform.pwa.shell`；WebView 加载同一 PWA；SAF 文件选择、http(s) 下载、token 分块保存桥；与 TWA 并存；系统栏/挖孔/IME insets、横竖屏/分屏/折叠屏尺寸变化适配（模拟器 3 尺寸验证） |
| 连接诊断 | 客户端应用层 WSS ping（RTT/jitter/丢失）、重连/字节/帧统计；服务端只读 `platform.v1/connection.status`；管理 → 诊断“网络连接”面板；不声称 Tailscale 路径/DERP |
| 插件配置（客户端） | owner/local 可在管理→配置编辑白名单插件设置：hostterm enabled/sources、code-server workspace、profile sync 开关/源路径；写入 stateDir/plugin-settings.json 覆盖文件，重启 platformd 生效；不编辑秘密/命令/仓库/TLS/监听 |
| code-server profile | 可选从桌面 VS Code User 同步 settings/keybindings/tasks/launch/snippets 到 code-server 隔离 profile；可选同步扩展目录（复制缺失项）；不共享 globalStorage/登录态/整个 profile |
| 管理审计 | 变更操作成功/业务失败/策略拒绝记录到有界 JSONL；只读 `audit.list` + 诊断页时间线 |

### 最近验证（2026-12-26）

- Go：**118 测试文件 / 740 测试函数**，全量通过；
- Client：**62 文件 / 763 测试通过**；
- Playwright E2E：**14 项通过**；
- Android：native JUnit **41 项**；debug/release APK 构建与签名校验；
- ARM64 QEMU VM：Go 全量 + client typecheck/unit/build 通过（修复了 2 个 TCG 时序敏感测试后复跑通过）；
- 自包含 Android 模拟器（KVM/API 36/x86_64）已验证 WebView 配对、WSS、PWA Blob 下载桥、SAF 上传和管理页；
- 线上：PWA 部署、WebTask 直连下载/取消/重试、任务跨重启保留、审计时间线实际显示事件。

## 快速开始

```bash
# Go 测试（缓存放在仓库内）
export GOCACHE="$PWD/.cache/go-build" GOMODCACHE="$PWD/.cache/go-mod" GOPATH="$PWD/.cache/go" GOTOOLCHAIN=local
go test ./...

# 客户端
cd client
pnpm install --store-dir "$PWD/../.cache/pnpm-store"
pnpm typecheck
pnpm test
pnpm build
pnpm test:e2e        # Playwright，需要本机 Chromium/测试服务

# 发布/部署（用户级）
scripts/build-release.sh
scripts/install-release.sh --force dist/release-0.1.1
platform setup
platform doctor
```

部署、systemd、Tailscale、配对和回滚见 [docs/deploy.md](docs/deploy.md)。

## Android

- **TWA 启动器**：可选，包名 `com.platform.pwa`；见 [docs/android-twa.md](docs/android-twa.md)。
- **原生混合壳 P2-1**：包名 `com.platform.pwa.shell`，与 TWA 可同时安装；构建：

```bash
scripts/build-android-native.sh --debug
scripts/build-android-native.sh          # release，使用 android/keystore 签名
```

产物：

```text
dist/android/platform-0.1.1-native.apk
dist/android/platform-0.1.1-native-debug.apk
```

原生壳的 WebView、SAF、保存桥和与 TWA 共存说明见 [docs/android-twa.md](docs/android-twa.md) 与 [design/client/android-native-shell-p2-1.md](design/client/android-native-shell-p2-1.md)。

### Android 模拟器

主目录下有自包含模拟器（KVM、Android 16/API 36、x86_64），不写入系统目录：

```text
$HOME/android-emulator/
```

使用说明见 [docs/android-emulator.md](docs/android-emulator.md)。VM 回归与模拟器不同：

- `vm/arm64/`：QEMU TCG **Ubuntu ARM64** 回归虚拟机，不是 Android 模拟器；见 [vm/arm64/README.md](vm/arm64/README.md)。

## 目录地图

```text
.
├─ README.md                     ← 当前总览
├─ design/                       ← 设计树（权威）：decisions/protocol/capabilities/server/client/plugins/security/plan
├─ docs/                         ← 实现记录、部署、Android、模拟器、调研
├─ cmd/                          ← platformd、platform CLI、平台插件/原生壳入口
├─ internal/                     ← 内核、管理、鉴权、工作区、WebTask、审计、浏览器适配等
├─ pkg/                          ← 协议、RPC、插件工具包
├─ plugins/                      ← fs、pty、hostterm 等插件
├─ client/                       ← TypeScript PWA（Renderer、管理页、测试、E2E）
├─ android/                      ← Android TWA（app）与原生混合壳（nativeapp）
├─ deploy/                       ← systemd 单元与配置示例
├─ scripts/                      ← 检查、release、安装、Android 构建
├─ examples/                     ← 示例插件
├─ vm/arm64/                     ← ARM64 Ubuntu 回归 VM
└─ dist/                         ← 构建产物（gitignored）
```

## 文档入口

完整索引见 [docs/README.md](docs/README.md)。最常用：

1. [用户快速上手](docs/quickstart.md) / [日常使用指南](docs/usage.md)
2. [架构总览](docs/architecture.md)
3. [开发指南](docs/development.md)
4. [插件开发指南](docs/plugin-development.md) / [Host API 参考](docs/host-api.md)
5. [部署说明](docs/deploy.md)
6. [总体架构设计（权威设计树）](design/README.md)
7. [Android TWA](docs/android-twa.md) / [Android 模拟器](docs/android-emulator.md)
8. [插件作者详细指南](docs/plugin-authoring.md) / [网页取送设计](design/client/web-transfer-v2.md)
9. [贡献指南](CONTRIBUTING.md) / [安全策略](SECURITY.md) / [发布到 GitHub 检查清单](docs/publishing.md)
9. [调研与背景](docs/background/research-report.md)

## 当前限制与注意

- 原生 Android 壳已通过 KVM 模拟器验证配对、WSS、Blob 保存桥、SAF 上传、管理页、更新提示/下载/系统安装确认（0.1.0→0.1.1 实际安装成功）、前台服务后台保活（HOME 30 秒后同一 PID、切回不重载）；中文 IME、DSH/code-server iframe、Android 强制停止/厂商 Doze、真实平板 WebView 版本仍需真机确认。
- 无 OS/UID 沙箱；插件与 `platformd` 同 UID。owner 模式是单用户受信任部署模式，不是多用户安全隔离。
- 仓库信任根、监听/TLS、`[admin] mode`、DSH/code-server 配置仍为本地配置；远程仅结构化只读/锁定说明。
- WebTask：不转发 Cookie；需要登录/JS/验证码的站点回退到客户端浏览器/本地取送 WebView；不持久化 URL，`interrupted` 需重新发起；任务 TTL 1 小时；最大 2 GiB。
- 网页取送：本地取送 WebView 仅做地址栏/阅读/登录/文件选择，不是完整浏览器；暂存文件保留最近 20 个、上限 2 GiB；本地取送页允许 http/https（因此原生应用 `usesCleartextTraffic=true`，PWA 主 WebView 仍强制 HTTPS/mixed NEVER）；Chrome/系统浏览器共享 URL 的自动中转仍需真实站点验证；不支持自动验证码/全站自动操作。
- 原生壳尚未实现 Keystore 设备密钥、WebView Extension host、服务器工作区 `DocumentsProvider`、网站 `blob:`/`data:` 下载自动拦截；前台服务/通知后台保活已实现（Android 13+ 通知权限、常驻通知可暂停，见 [docs/android-twa.md](docs/android-twa.md) §14）。
- 浏览器是语义截图浏览器，不是完整远程桌面；复杂站点/视频/验证码仍受限。
- Android TWA 真机安装/assetlinks 在线校验与真实设备行为需用户侧最终确认；模拟器不能完全替代真机。

细节以实现记录和设计为准；发现文档冲突时先看 `design/`，再看 `docs/impl/`，最后看历史 `docs/handoff.md`。


## 仓库拆分

- **主体**：`codehz12/platform` — 服务端、PWA、Android、内置插件、设计/文档、构建脚本。
- **插件市场**：`codehz12/platform-plugins` — 签名插件索引、插件包示例、公钥；默认官方仓库。
- 内置 `pty`/`fs`/`hostterm`/受管 `dsh`/`code-server`/`browser` 仍随主体发布，因为发布集的 8 个二进制依赖它们；插件市场承载外部/策展插件。

## 插件市场

默认官方签名插件仓库：

- 仓库：<https://github.com/codehz12/platform-plugins>
- 索引：<https://raw.githubusercontent.com/codehz12/platform-plugins/main/index.json>
- 仓库 ID：`platform`

`platform setup`/默认配置会包含该仓库（公钥见 `deploy/config.toml.example`）。插件仍与服务端同 UID、无 OS 沙箱，只安装信任的插件。

## License

本项目采用 [MITNC-1.1](https://github.com/the-shop/mitnc)（MIT + No Capture，SPDX `LicenseRef-MITNC-1.1`，版权持有人 `bit_hz`）。它是 **source-available** 许可证，不是 OSI 开源；商业使用、fork、转售对未被排除的主体是允许的，限制对象是满足 Section 2(a) 的 Excluded Party（AI 研究/访问不对称的受控组织）。少数条款涉及 AI 训练/抓取/使用，发布前请按需做法律审查。
