# 原生 Android 壳（P2 规划）

| 项目 | 内容 |
|---|---|
| 状态 | P2 规划（2026-12-19）；P2-1 混合 WebView 壳首片已实现（2026-12-25，见 [android-native-shell-p2-1.md](android-native-shell-p2-1.md)），真机验证待做 |
| 日期 | 2026-12-19 |
| 范围 | WebView 混合壳、PWA 复用、native bridge、WebView 扩展宿主、Keystore/配对迁移、TWA 共存与分阶段计划 |
| 相关文档 | [决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)、[客户端扩展](extensions.md)、[Extension 模式](../plugins/modes.md)、[PWA 约束](pwa.md)、[决策 0003（TWA）](../decisions/0003-android-twa-launcher.md)、[Android TWA 说明](../../docs/android-twa.md) |

本文是 P2 原生 Android 客户端的规划，不是 P1 实现承诺。P1 继续以 PWA/TWA 为主；原生壳只解决 PWA/TWA 无法提供的能力，例如受控 WebView 扩展宿主、原生文件/通知/后台集成和更稳定的设备密钥存储。

> 2026-12-20 P2-0 审计见 [docs/recon/android-p2-0-audit.md](../../docs/recon/android-p2-0-audit.md)：TWA 签名/assetlinks 已校验、Tailscale Serve 在线可达；`.cache/android` 有项目本地 JDK/SDK/adb，但无设备/模拟器、沙箱内 adb 无法启动。真机 WebView 兼容矩阵仍未验证。

## 1. 选型

| 方案 | 说明 | 结论 |
|---|---|---|
| A. 混合壳：原生壳 + WebView 加载现有 PWA + native bridge | 复用 PWA 的协议/认证/连接/Renderer/布局和测试；原生壳只提供宿主与白名单 bridge；后续可加 WebView 扩展宿主 | **采用**（P2） |
| B. 全原生 Compose 客户端 | 重写协议、认证、流、终端/文件 Renderer、布局和 UI；性能/原生体验最好，但双实现维护成本最高 | **当前不采用**；未来只对壳层或确有需要的视图逐步 Compose 化 |

不选择现在重写的原因：P0/P1 的客户端逻辑（协议、流恢复、认证、终端/文件 Renderer）已经由 PWA 验证；全原生会立即产生两套行为，拖慢插件生态和远程管理交付。混合壳可以先解决原生能力缺口，同时保留后续把部分高价值视图原生化的空间。

## 2. 目标与非目标

**目标（P2）**
- 用原生 Android 应用承载同一 `pwa.origin`/PWA 构建，复用现有协议与 UI；必要时提供受控 native bridge。
- 在原生壳内提供 `webview` 模式 Extension 宿主（独立 WebView/隔离存储/短时 token/白名单 bridge）。
- 提供适合原生壳的稳定设备密钥（Keystore）与配对体验，并明确与现有 TWA/Chrome 设备的关系。
- 与 TWA 并行存在，不作为强制升级；保留 TWA 作为 Chrome 兼容和回退入口。

**非目标**
- 不在 P2 第一批实现全原生 Compose 业务 Renderer；不重写服务端协议/权限。
- 不把设备私钥、长期 token 或原始 WSS 交给插件/扩展 WebView。
- 不提供绕过 `platform.admin.v1`/角色/server 权限的本地后门；原生桥只服务 PWA/扩展已有的受控 API。
- 不承诺后台常驻/离线业务；常驻、通知与重连唤醒是单独的电池/系统约束设计。

## 3. 结构

```text
Native Android shell (Kotlin)
├─ Android lifecycle / notification / secure storage / file provider
├─ WebView (same PWA build/origin; protocol + auth + renderers reused)
│   ├─ main PWA view
│   └─ (P2) per-extension WebView host — isolated storage/origin
├─ Native bridge (allowlisted, origin/view scoped)
└─ optional Compose shell chrome / high-value native views (later)
```

- WebView 加载同一 PWA 构建（优先同 `pwa.origin` 的 HTTPS 资源，避免第二套前端）；协议、认证、连接、状态和内置 Renderer 继续由 PWA/JS 实现。原生壳不复制连接协议。
- 原生层只做系统能力：安全存储/设备密钥、文件选择/保存（SAF）、下载、通知、后台/生命周期、分享、应用更新检测、WebView 设置/导航限制等。新增原生能力必须经过 bridge 白名单和权限评估。
- PWA 仍遵守 [PWA 约束](pwa.md)：HTTPS、同源、严格 CSP、设备私钥不可导出、token 只在内存。原生壳不能通过 WebView 设置放宽这些约束。

## 4. Native bridge 白名单

- bridge 只注入主 PWA 的受信任页面；`web`/`webview` 扩展页面使用独立 allowlist，不得调用主页面 bridge 的全部方法。桥接方法按名称、参数 schema、返回类型和调用来源逐项注册；未注册方法不可见。
- bridge 不接受任意 URL/任意文件路径/任意 JS eval/通用 HTTP 代理；不暴露 Android 内部对象、Activity 引用、原始 socket/连接或完整设备密钥。参数做类型/长度/路径约束，错误有界，不返回堆栈/绝对路径。
- 候选能力（最终集合在实现前的 P2 安全评审冻结）：
  - 文件选择/保存（SAF，用户手势、单次授权、最小 MIME/路径范围）；
  - 下载/分享/外部链接打开（协议白名单、用户手势）；
  - 通知/前台服务/重连唤醒（需要独立权限、通知渠道与用户可见开关）；
  - 设备安全存储（Keystore，见 §5；第一版可只用 PWA WebCrypto，避免扩大 bridge 权限面）。
- bridge 调用需按页面来源/View/扩展权限、频率和数据量限制；未知/过期/未授权调用拒绝并可见。扩展 WebView 不得获得 PWA 主页面或设备的长期 token/私钥；需要服务端数据时使用受控 bridge 或短期 view-scoped token（见 [extensions.md](extensions.md)）。

## 5. 密钥、存储与配对迁移

- TWA 使用 Chrome 的存储：设备密钥在 Chrome 的 IndexedDB/WebCrypto 中，不可导出。原生 WebView 有独立存储，**不能无损读取 Chrome 的现有设备密钥**；从 TWA 切换到原生壳需要重新配对（新的设备记录）。
- 原生壳可以采用两种方式：
  1. 第一版仍使用 WebView 内 WebCrypto 设备密钥/IndexedDB（与 PWA 相同实现），但需在新的 WebView 存储中重新配对；
  2. 后续用 Android Keystore 持有 P-256 密钥，经受控 native bridge 参与配对/挑战签名；服务端认证协议保持 JWK 公钥 + ECDSA P-256 签名。是否切换、如何保护签名调用（挑战/来源/短期授权）需单独评审，不能把通用签名能力暴露给任意扩展。
- 无论哪种方式，原生壳和 TWA 是不同应用/存储/设备凭据；用户可以在同一 tailnet 上分别配对，旧 TWA 设备记录可保留或本地撤销。迁移 UI 必须说明“重新配对”，不得让用户以为升级 APK 就保留原设备密钥。
- 建议原生壳使用与 TWA **不同的 applicationId**（便于共存/回退，避免相同包名的升级语义混淆）；原生壳不需要 TWA 的 Digital Asset Links 验证，但可继续通过 `pwa.origin` 加载同一 PWA。独立应用需自己的签名/发布周期；TWA 的 keystore/assetlinks 不因原生壳改变。

## 6. TWA 共存与回退

- TWA 仍是 Chrome Trusted Web Activity 启动器；原生混合壳是独立应用。两者可同时安装、各自持有设备记录；PWA 数据/设备密钥不共享。
- TWA 继续作为兼容入口：Chrome/WebCrypto/IndexedDB/文件行为经过验证；原生壳的 WebView 兼容矩阵未完成前，不强制用户迁移。
- 原生壳发布不应修改 `/.well-known/assetlinks.json` 或 TWA 包签名；TWA 的启动 URL、`pwa.origin` 变更仍按决策 0003 处理。原生壳的更新/签名/分发独立记录。
- 原生壳的 WebView 不进行 TWA 的 Custom Tabs 绑定；若 WebView 版本/系统不支持所需能力，应提示并回退到 TWA/浏览器，而不是默默降低安全要求。

## 7. 分阶段计划（P2）

1. **P2-0 设计与技术验证**：在现有 PWA 上做 WebView 兼容性 spike；验证 WebCrypto/IndexedDB、WSS、流/输入法、文件选择/下载/上传、CSP、返回键/生命周期；记录与 Chrome/TWA 差异。暂不开放 native bridge/扩展宿主。
2. **P2-1 壳与基础原生能力**：独立 applicationId 的原生壳；WebView 加载 PWA；SAF 文件选择/保存、下载、基本通知/生命周期；重新配对流程与 TWA 共存；仍使用 WebView WebCrypto（或同步设计 Keystore）；完成 WebView 兼容矩阵。
3. **P2-2 WebView Extension host**：每扩展独立 WebView/数据目录、资产/版本隔离、view-scoped token、受限导航/CSP、白名单 bridge；实现 `webview` 模式。复用 [extensions.md](extensions.md) 的资源和权限语义。
4. **P2-3 原生集成/可选原生视图**：通知可靠唤醒、后台重连（带用户可见状态）、Keystore 密钥迁移/新配对方案、特定高价值视图的 Compose 化评估；不一次性重写全客户端。

P2 任一阶段都不能把“有 native bridge”当成自动安全；bridge 方法、扩展隔离和 token 方案必须有独立威胁模型/测试（见 §8）。

## 8. 开放问题

- WebView 版本/厂商差异下的 WebCrypto、IndexedDB、Service Worker、WebSocket、文件选择/Blob 下载、剪贴板、IME/软键盘、后台/进程被杀行为与 Chrome/TWA 的差异。
- 原生壳是否长期保留 TWA/Chrome 设备密钥；Keystore 认证与现有挑战/配对协议如何安全集成，如何避免通用签名 bridge。
- native bridge 的精确方法集、权限弹窗/用户手势、调用频率/大小限制；通知/后台的电池与隐私策略。
- 扩展 WebView 的 origin/数据目录/存储隔离、token 传递、资源版本/缓存；与 P1 PWA `web` 模式的 origin 方案是否统一（若统一，需评估 Tailscale HTTPS/wildcard 证书能力）。
- 原生壳的发布/签名/更新策略、应用 ID、迁移提示、回退到 TWA 的 UX。
- 何时/哪些视图值得 Compose 化；在未证明必要前不启动全原生重写。
