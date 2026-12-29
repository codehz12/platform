# 原生 Android 混合壳 P2-1（WebView + SAF + 原生文件桥）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 10 P2-1 首片已实现（2026-12-25）：debug/release APK 构建+签名+单测；真机 WebView/SAF/SAVE 验证待用户安装 |
| 范围 | 独立 applicationId 的原生 WebView 壳，加载同一 Tailscale PWA；系统文件选择器上传；网站 HTTP(S) 下载；PWA Blob 下载经 token 保护的 native save bridge 保存；不实现 Keystore/WebView Extension host/后台服务/Compose 重写 |
| 相关 | [android-shell.md](android-shell.md)、[pwa.md](pwa.md)、[docs/android-twa.md](../../docs/android-twa.md)、[docs/impl/README.md](../../docs/impl/README.md) |

## 1. 结构与复用

```text
/android/nativeapp（Java，独立 appId com.platform.pwa.shell）
  ├─ MainActivity：WebView 宿主，加载 pwa.origin
  ├─ WebViewClient：仅主 origin 允许；外链交系统浏览器；不支持的文件 scheme 拒绝
  ├─ WebChromeClient：onShowFileChooser → ACTION_OPEN_DOCUMENT（多选）
  ├─ DownloadListener：http/https → DownloadManager（带 WebView Cookie）
  ├─ NativeBridge（PlatformNative）：token 校验的分块保存到 Downloads/MediaStore
  └─ WebView 安全设置（JS/DOMStorage/IndexedDB；禁 file/content/mixed；禁文件 URL 跨源；安全浏览；debug 才开远程调试）
```

- 与既有 TWA（`com.platform.pwa`）并存；不修改 TWA manifest/assetlinks；不需要重新验证 Digital Asset Links。
- 复用现有 PWA 的协议、认证/配对、Shell、Renderer、布局和测试；原生层不复制协议、不保存设备私钥/token。
- WebView 存储与 TWA/Chrome 独立：首次在原生壳打开需重新配对；第一版继续用 WebView WebCrypto/IndexedDB（后续 Keystore 另行评审）。
- 复用现有 Android JDK/SDK/Gradle/keystore；`scripts/build-android-native.sh` 构建/签名/校验并输出 `dist/android/platform-<version>-native.apk`。

## 2. 导航与安全约束

- 加载 URL 只能来自构建参数 `-PnativeStartUrl`（HTTPS 根 origin，规范化为 `https://host/`）；与 `pwa.origin` 一致。
- 主 frame 导航仅在相同 origin；外部 http/https 链接用 `Intent.ACTION_VIEW` 交系统浏览器；`file:`/`content:`/`javascript:`/`data:` 等拒绝；子 frame 的 app origin（DSH/code-server）不拦截。
- WebView 设置：`javaScriptEnabled=true`、`domStorageEnabled=true`、`allowFileAccess=false`、`allowContentAccess=false`、`mixedContentMode=NEVER`、`safeBrowsingEnabled=true`（API26+）、`mediaPlaybackRequiresUserGesture=true`、`supportMultipleWindows=false`、`javaScriptCanOpenWindowsAutomatically=false`；不忽略 SSL 错误；`WebView.setWebContentsDebuggingEnabled(true)` 仅 debuggable ADC 构建。
- 不要 `addJavascriptInterface` 暴露任意 URL/文件路径/eval/通用 HTTP；唯一 bridge token 每次页面加载重新生成并通过 `evaluateJavascript` 注入主 PWA 页面；bridge 只接受 token 匹配的保存调用，不返回宿主路径/堆栈；iframe 拿不到 token。
- 不把 `window.__platformNativeToken` 写入日志；token 只用于本次页面保存桥。

## 3. 文件桥协议（`window.PlatformNative`）

- native 注入对象 `PlatformNative`（所有 frame 可见，但方法必须带 token）和主页面变量 `window.__platformNativeToken`。
- 方法（同步 `@JavascriptInterface`，Java 后台线程执行；返回 `"ok"` / 错误字符串 / saveId）：
  ```text
  beginSave(name: string, mime: string, token: string) -> saveId string (success) | "ERR:<code>"
  appendSave(saveId: string, base64Chunk: string, token: string) -> "ok" | "ERR:<code>"
  finishSave(saveId: string, token: string) -> "ok" | "ERR:<code>"
  cancelSave(saveId: string, token: string) -> void
  ```
- saveId 随机；name 仅做 sanitize 后的显示名，不允许路径；目标固定为 MediaStore Downloads（API29+）或应用外部 Downloads（API<29）；MIME 只用于 ContentValues；不接受任意目录/URI。
- PWA `BrowserFiles.save` 优先使用 native bridge（存在对象和 string token）：分块读 Blob（建议 64KiB–256KiB）→ Base64 标准编码 → begin/append/finish；失败取消并抛可读 `host.unavailable`，不再走 anchor 避免重复保存；bridge 不可用时保持现有 Blob anchor 路径。
- 网站普通 http/https 下载由原生 `DownloadListener` + DownloadManager（带 WebView Cookie；仅 http/https）落系统 Downloads；`blob:`/`data:` 网站下载不在 P2-1 承诺（PWA 自身 Blob 保存走 bridge）。
- PWA 文件视图上传仍使用 `<input type=file>` → WebView `onShowFileChooser` → 系统 `ACTION_OPEN_DOCUMENT` 多选；返回 Uri[] 给网页。服务器工作区 `DocumentsProvider` 作为后续 P2-1b/P2-2，不在首片。

## 4. 生命周期/限制

- 返回键：WebView 可后退则后退，否则 finish；`configChanges=orientation|screenSize|keyboardHidden` 保持 WebView 不重建；onPause/onResume 调 WebView；reconnect 语义沿用 PWA。
- 无 Keystore、无前台服务/通知、无后台常驻、无 WebView Extension host、无 Compose 重写、无服务器工作区虚拟文档提供者。
- 当前环境无 Android 真机/模拟器：只保证 Gradle 构建、单元/静态测试；真机 WebCrypto/WSS/IME/SAF/下载/SaveBridge/iframe 需用户安装验证。


## 5. 落地结果（2026-12-25）

- 模块 `android/nativeapp`（Java-only；包名/applicationId `com.platform.pwa.shell`，label `Platform Native`）；与 TWA `com.platform.pwa` 并存。
- 入口 `MainActivity`：严格 WebView 配置、origin 导航策略、外部浏览器、SAF `ACTION_OPEN_DOCUMENT` 多选上传、http/https DownloadManager（带 WebView Cookie 头）、Download/JS 桥 token、返回键/生命周期/渲染进程崩溃兜底。WebView 调试仅 debuggable 构建。
- `NativeBridge`：每次主页面加载随机 token（仅通过 evaluateJavascript 注入主页面 `window.__platformNativeToken`）；`PlatformNative.beginSave/appendSave/finishSave/cancelSave` 校验 token+随机 saveId；保存目标固定 MediaStore Downloads（API29+，API26-28 应用外部 Downloads），不接收路径/URI；`ERR:*` 不含宿主路径/堆栈。
- PWA `BrowserFiles.save` 检测当前 frame 的 `PlatformNative` + 非空 token，64 KiB 原始 chunk 分块 Base64 → begin/append/finish；成功不再创建 anchor/Blob URL；任意桥失败 best-effort cancel 并抛 `host.unavailable {operation:'files.save',reason:'native_bridge_failed'}`，不回退 anchor；桥/token 缺失时完整保留原 anchor 延迟清理路径。
- 构建：`scripts/build-android-native.sh [--start-url] [--release|--debug]` 输入 start URL 规范化为 HTTPS DNS origin（与 pwa.origin 比较）、复用 `.cache/android` 与 `android/keystore` 签名、`:nativeapp:assembleRelease|Debug`、aapt2/apksigner 校验；`android/settings.gradle.kts` 仅在 `-PnativeStartUrl` 存在时 include `:nativeapp`，不破坏 TWA 构建。
- 产物：`dist/android/platform-0.1.0-native.apk`（release，签名校验通过，140K）、`platform-0.1.0-native-debug.apk`；包名 `com.platform.pwa.shell`、label `Platform Native`；未改 TWA manifest/assetlinks。
- 测试：`:nativeapp:testDebugUnitTest` 11 项通过（OriginPolicy/BridgePolicy）；client 55 文件/618 测试；E2E 14；TWA `:app:assembleDebug` 在 settings 条件化后仍通过。
- 限制：未做 Android 真机安装/WebView 兼容验证（环境无设备）；未做 Keystore、Extension host、后台服务/通知、服务器工作区 DocumentsProvider、网站 blob/data 下载；中文/IME/iframe/Service Worker 需真机验证。


## 6. 模拟器回归（2026-12-25）

- 自包含 Android 模拟器：`$HOME/android-emulator`（KVM x86_64，Android 16/API 36，自带 JDK/SDK/AVD/脚本；不是 `vm/arm64` Ubuntu VM）；见 [docs/android-emulator.md](../../docs/android-emulator.md)。
- 模拟器实测：WebView 打开 PWA + 配对成功/WSS 连接；PWA Blob 下载（1.14 MB）经 `PlatformNative` 保存到 Downloads；SAF 上传（1.14 MB）到工作区成功。
- 同步修复：activity START_URL metaData 读取；SAF 返回时连接未就绪导致首次 upload 立即 `client.not_connected` → 文件 Renderer 首个 upload 前等待连接 ready（单测覆盖）。


## 7. 屏幕/系统栏适配（2026-12-27）

- Android 15/16 强制 edge-to-edge：`MainActivity` 不再直接把 WebView 作为 content view，而是 `FrameLayout` 包裹 WebView，按 `systemBars | displayCutout | ime` insets 设置容器 padding；API<30 用 `getSystemWindowInset*`。
- Manifest：`resizeableActivity=true`，`configChanges` 增加 `screenLayout|smallestScreenSize|keyboard|navigation|density`，横竖屏/分屏/折叠屏尺寸变化不重建 WebView。
- 模拟器验证 320×640、800×1280、1280×800 三种尺寸（截图在 `$HOME/android-emulator/logs/res-*.png`）；状态栏/导航栏不再覆盖 PWA。真机 IME/分屏/折叠屏仍需验证。

## 8. 前台保活与恢复（2026-12-29）

- 原生壳新增 `PlatformKeepAliveService`（`specialUse` FGS）：`MainActivity.onCreate/onResume` 启动，`startForeground` 显示常驻通知（渠道 `platform_keepalive`，低重要性；内容点击返回 `MainActivity`，动作“暂停后台保活”）。
- Manifest 增加 `FOREGROUND_SERVICE`、`FOREGROUND_SERVICE_SPECIAL_USE`、`POST_NOTIFICATIONS`，service `stopWithTask=true` 和 `PROPERTY_SPECIAL_USE_FGS_SUBTYPE`；Android 13+ 请求通知权限，拒绝时仍可启动但通知可能不可见并给 Toast；不使用 WakeLock/WifiLock、不做开机自启。
- 生命周期：`onPause` 仍 `WebView.onPause()`；`onResume` 调 `WebView.onResume()` 后执行 `window.__platformOnForeground?.()` 并恢复 FGS（通知栏“暂停”只暂停到下次前台恢复）；返回退出（`isFinishing`）和划掉任务停止服务。
- PWA：`ClientController` 在 `view/visible` 时监听 `visibilitychange`、`pageshow`、`focus`、`online`，若连接处于 `disconnected`/`reconnecting` 调用幂等 `Connection.connect()`（重连退避期间 `connect()` 会 `retryNow()`），不重建 Shell；同时暴露 `window.__platformOnForeground` 给原生壳。
- 验证（Android 16 x86_64 模拟器，debug APK）：允许通知后 `dumpsys activity services` 显示 `PlatformKeepAliveService isForeground=true`；HOME 25–30 秒返回后 PID 相同、WebView 显示原 Shell（未重载）；通知栏“暂停后台保活”后 service 消失，回到应用后 service 恢复。真机/Doze/厂商 ROM 仍需验证。
- 限制：前台服务不能保证不被强制停止；TWA/纯 PWA 无法使用该机制；没有把协议连接下沉到原生 Service，因此后台期间仍可能断流，但回到前台会立即重连；后续若需要后台持续传输再评估 native service。
