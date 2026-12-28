# 0003 · Android TWA 启动器（可选外壳）

| 项目 | 内容 |
|---|---|
| 状态 | **已确认（2026-12-18 用户确认采用 TWA 方向）** |
| 日期 | 2026-12-18 |
| 范围 | 为现有 PWA 提供一个可选的 Android 主屏启动器（不改变 PWA 客户端与核心协议） |
| 相关文档 | [决策 0001 §5](0001-p0-baseline.md)、[决策 0002](0002-pwa-tls-trust.md)、[客户端 PWA 页](../client/pwa.md)、[Android TWA 说明](../../docs/android-twa.md) |

## 背景

P0 客户端按决策 0001 是浏览器 PWA，不是原生 Android 应用；它通过 Chrome 打开 `https://<node>.<tailnet>.ts.net` 使用。用户希望 Android 主屏能有一个“点开即用”的独立图标形态；同时不希望把业务逻辑迁到原生壳、也不希望为 PWA 引入第二套连接/渲染实现。

评估过 TWA（Trusted Web Activity）、WebView 壳、仅完善 PWA 图标/安装体验三种方式。TWA 能复用 Chrome 的 WebCrypto、IndexedDB、WebSocket、文件选择/保存与现有 PWA，行为最接近当前浏览器验证结果；WebView 壳需要自己处理大量 Web API 兼容与文件下载问题，风险更大。

## 选项

### A. TWA 启动器（已采用）

- 一个很薄的 Android 工程，用 `androidbrowserhelper` 的 `LauncherActivity` 打开已部署的 Tailscale HTTPS PWA 入口。
- 应用只包含 manifest、图标、主题、启动 URL 与签名；**不包含**终端/文件业务逻辑、不缓存业务数据、不提供独立 admin 接口。
- 通过 Digital Asset Links 验证：服务端在 `/.well-known/assetlinks.json` 提供包名与签名证书 SHA-256 指纹。验证失败或设备没有可用 Chrome/Custom Tabs 时退回带地址栏的浏览器体验（仍可用）。
- 包名、签名 key、构建脚本和真机步骤记录在 [Android TWA 说明](../../docs/android-twa.md)；APK 作为独立可选产物放在 `dist/android/`，不随核心发布集 `bin/`+`web/` 打包。

### B. WebView 壳

不采用：需要在壳内处理 file chooser、Blob 下载/保存、剪贴板、通知、返回键、后台连接、WebCrypto/IndexedDB 等与 Chrome 的差异，还要自行更新 WebView 兼容性；高风险、重复实现。

### C. 仅完善 PWA 图标/安装体验

不作为唯一方案：图标与 manifest 仍应补齐（已随 TWA 一并补齐），但 Chrome 安装提示/主屏形态依赖浏览器；用户明确希望有可安装的 APK 启动器。PWA 仍保留并继续可用。

## 决定

1. Android 端提供**可选的 TWA 启动器 APK**，包装现有 PWA；它不是 P0 核心服务端/客户端协议的一部分，也不替代浏览器 PWA。
2. 启动 URL 必须是当前固定的 Tailscale HTTPS 源（`https://<node>.<tailnet>.ts.net/`）；PWA 的 `pwa.origin` 必须与它一致。更换主机名/入口后需要重新构建 APK 并更新 assetlinks 与配对设备。
3. `assetlinks.json` 的 package name 与签名证书 SHA-256 指纹必须和 APK 一致；签名 key 是长期资产，丢失/更换后已安装应用无法直接升级，必须保留并备份（不进入仓库/发布集）。
4. TWA 只负责打开 PWA；不引入远程管理 API、不绕过本地 `admin.sock` 边界，也不改变“关闭 View ≠ 停止实例”等客户端语义。
5. PWA 补齐正式图标与 favicon（`client/public/icons/`、manifest icons），但仍不要求 Service Worker/离线业务；TWA 构建脚本负责签名、assetlinks 与 APK 校验。
6. 后续若需要原生 Android 壳、证书 pinning 或原生扩展，再按决策 0001 §5/§7 和后续决策评估，不把本 TWA 启动器当作该方向的替代决策。

## 代价与边界

- TWA 依赖设备上的 Chrome/Custom Tabs 与 Digital Asset Links；未验证时可能显示浏览器工具栏，无法保证所有 Android 设备的“无栏”体验。
- 启动器不解决 PWA 自身的后台/锁屏、系统文件选择/保存、真实剪贴板权限等浏览器限制。
- APK 的更新需要保留同一签名 key；PWA 主机名变化会导致旧设备密钥/已安装 TWA 的 start URL 失效，需要重建/重新配对。
- TWA 不提供远程管理入口；服务器启停/配置仍只在 Ubuntu 主机本地（CLI/systemd 或后续 loopback 控制台）。

## 可逆性

高：可随时停止分发 APK，保留 PWA 即可；删除 TWA 工程或忽略其产物不影响核心平台、协议与数据。

## 影响

- 客户端新增图标、manifest icons、`android/` TWA 工程与 `dist/android/` 产物；Bubblewrap/Android 工具链不是核心运行依赖。
- 部署文档补充 assetlinks 驻留路径与 TWA 构建/安装步骤（详见 `docs/android-twa.md`）。
- 本决策记录在 [决策列表](README.md) 中；`docs/impl/README.md` 记录构建/验证结果。
