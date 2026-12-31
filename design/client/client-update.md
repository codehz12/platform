# 客户端版本兼容与自更新（Wave 15）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 15 已实现并模拟器端到端验证（2026-12-28） |
| 范围 | 版本检查、兼容提示、原生 APK 下载+用户确认安装；服务器发布更新清单/版本化 APK；不实现服务器自动更新、不实现完全静默安装、不把插件市场绑定到 GitHub |
| 相关 | [android-native-shell-p2-1.md](android-native-shell-p2-1.md)、[deploy.md](../../docs/deploy.md)、[plugin-authoring.md](../../docs/plugin-authoring.md) |

## 1. 结论/边界

- GitHub Releases 可作为 APK 制品来源（`apkUrl` 指向具体 tag/asset）；平台服务器负责**兼容清单**（`update.json`），客户端只读取平台服务器清单，不直接依赖 GitHub API 的 latest/prerelease 语义。
- 插件市场与自动更新**不是同一个机制**：插件市场是本地配置的签名 HTTPS 仓库索引（`[[pluginRepos]]`，Ed25519 签名），可以托管在 GitHub Pages/Release，但需要签名；客户端更新是平台服务器的 `update.json` + APK SHA-256 + 固定签名。两者可以共用一个 GitHub 项目地址，但无代码/协议依赖。
- 服务器自身更新仍由本机管理员执行；`N/N-1` 兼容是建议，不是强制。破坏式更新通过 `minSupportedVersionCode` 强制提示/阻止。
- 原生 APK 只能下载后调起 Android 安装确认（普通侧载不能静默安装）；服务器不能从客户端自动升级。

## 2. 服务端更新清单

`scripts/publish-android-update.sh` 生成并写入发布集 `web/update.json`（可由 `platformd` 静态服务同源访问，无需新路由）：

```json
{
  "schema": 1,
  "serverVersion": "0.1.1",
  "androidNative": {
    "package": "com.platform.pwa.shell",
    "latestVersionName": "0.1.1",
    "latestVersionCode": 100,
    "minSupportedVersionCode": 100,
    "mandatory": false,
    "apkUrl": "android/platform-0.1.1-native.apk",
    "sha256": "<hex>",
    "notes": "可选"
  }
}
```

- `apkUrl` 可为相对路径（随发布集静态托管）或绝对 `https://` URL（如 GitHub Release asset）；`latestVersionCode`/`minSupportedVersionCode` 单调；`mandatory` 可选（默认 false）；清单不含 secrets。
- 脚本从 APK 的 `aapt2 dump badging` 读取 package/versionName/versionCode，计算 SHA-256；复制 APK 到 `<release>/web/android/`（使用相对 URL 时）或只生成清单；发布集 `web/` 通过现有静态服务/重新安装生效。脚本不自动重启服务/不自动发布 GitHub。
- 兼容策略：本地 `versionCode < minSupportedVersionCode` → 强制更新；介于 min 和 latest 之间 → 可选更新；等于/高于 latest → 无更新。服务器升级/破坏式变化由发布者提升 min/latest。

## 3. 客户端检查与提示

- Native WebView 在 `onPageFinished`（主页面、token 注入同处）注入：
  ```js
  window.__platformNativeClientInfo = {"package":"com.platform.pwa.shell","versionName":"0.1.1","versionCode":101}
  ```
  不包含 token；PWA 读取；TWA/Chrome 无该对象，不做原生 APK 更新检查（PWA 随服务器自动更新）。
- PWA 启动时（Shell 连接 ready/可见且存在 native info）`fetch('/update.json', {cache:'no-store'})`，严格解析；只在同源请求，失败静默/不阻塞主流程。比较 versionCode 与清单：
  - `< minSupportedVersionCode`：显示强制更新提示（不能仅“稍后”忽略）；
  - `< latestVersionCode`：显示可选更新提示；
  - 否则不显示。
- 提示条/弹层（DOM，textContent）：原文案“发现新版本 / 当前版本低于服务器要求，请更新”；按钮“更新到 x.y.z”（调用原生更新）和“稍后”（仅非强制）；可选显示 notes。
- 原生更新桥（token 保护，新增，不记录 token）：
  ```text
  downloadAndInstallUpdate(apkUrl, sha256, versionCode, token) -> "started" | "ERR:<code>"
  ```
  - 只接受 `https://` APK URL（或同源起始 origin 的静态路径，由 PWA 解析成绝对 https）；拒绝 http/userinfo/非 apk；sha256 64 hex；versionCode > 当前安装版本；
  - 后台下载到 app 私有 `files/updates/<versionCode>.apk`（0600，目录 0700，单文件上限 200MiB），校验 SHA-256；再用 `PackageInstaller`/系统安装器调起用户确认安装（`REQUEST_INSTALL_PACKAGES`，Android 8+ 未知来源授权，用户必须确认；不静默）；
  - 错误返回有界 `ERR:AUTH|INVALID|BUSY|NETWORK|HASH|VERSION|INSTALL`，可记录有限状态供 PWA 轮询（可选 `getUpdateState`，不暴露路径/token）；下载/安装失败不破坏旧版本；安装成功由 Android 校验同包名/签名和递增 versionCode；
  - 当前 PWA 不等待安装完成；调用后提示“已开始下载，按系统提示确认安装”，可再次点击前检查 busy。
- 清单/APK 可来自 GitHub Release asset：PWA 用服务器提供的 `apkUrl`（绝对 https）调用原生；服务器不代理/不存 GitHub token；私有 repo 需服务器镜像或另行设计，首片不支持私有 GitHub 直链。

## 4. 测试

- 脚本/服务器：`update.json` 字段/版本/SHA/相对/绝对 URL；发布集静态可访问；不泄密。
- Client：清单严格解析、版本比较（min/mandatory/optional）、native info 缺失不检查、fetch 失败静默、提示按钮调用桥/稍后/强制不可稍后、token/URL 校验、TWA 不显示。
- Android：版本注入 JSON；更新 URL/sha/version 校验；下载大小/哈希/原子写、PackageInstaller/ACTION_VIEW 流程/权限、busy/错误；JVM 策略测试；构建。
- 模拟器/线上：发布一个临时更高 versionCode APK + update.json，0.1.0 客户端看到提示并触发下载（安装确认可验证到系统安装器；不自动安装）；测试后恢复正式 manifest/清理。E2E 既有 14 回退。

## 5. 客户端实现注记（Wave 15）

- 客户端切片位于 `client/src/app/client-update.ts`：严格解析 `update.json`、读取当前帧 `window.__platformNativeClientInfo`、同源 `/update.json`（`cache:'no-store'`，单页最多一次）、版本比较、DOM 提示与一次性检查器。`client/src/main.ts` 在启动、连接 `ready` 与页面可见时触发检查；提示挂载到 `document.body`，不占用 Shell 内部选择器。
- 原生桥检测复用 `client/src/host/files.ts` 的当前帧 token 模式，新增 `NativeUpdateBridge.downloadAndInstallUpdate(apkUrl, sha256, versionCode, token)` 与 `resolveNativeUpdateContext()`；不读取 `top`/`parent`，不记录 token 或 URL。
- 兼容判断严格按设计 §3：`versionCode < minSupportedVersionCode` 为强制更新，`< latestVersionCode` 为可选更新；清单中的 `mandatory` 仅作字段解析/未来扩展，不改变该规则。强制提示无“稍后”且拒绝 `dismiss()`；可选提示关闭仅在内存中记忆，不写 `localStorage`。
- 无原生更新桥（或无法在 HTTPS 下解析 APK URL）时仍显示更新提示，但“更新到 x.y.z”按钮禁用并展示“请安装新版 APK（当前环境不支持自动安装）”；不会假装已开始下载。
- 该切片只覆盖客户端；Android 原生桥与服务端发布清单/脚本按同一设计另行实现与联调。

## 6. Android 原生侧实现注记（Wave 15，2026-12-28）

范围：`android/nativeapp`（`com.platform.pwa.shell`）与本注记；未改 TWA/client/server/docs，未 git commit、未部署。模拟器/真机安装确认链路未实测（见 6.5）。

### 6.1 客户端信息注入

- `MainActivity.onPageFinished` 在既有的主 origin 判定与 token 注入之后，通过 `JSONObject` 追加 `window.__platformNativeClientInfo = {"package":...,"versionName":...,"versionCode":<long>};`；不包含 token。信息脚本在独立 try/catch 中注入，失败不影响已注入的 token，也不会 `invalidateForNavigation()`。
- `versionCode`：API 28+ 使用 `PackageInfo.getLongVersionCode()`，API 26-27 使用 `versionCode`；`versionName` 缺失时写空串；`getPackageInfo`/JSON 失败则跳过注入。TWA/Chrome 无该对象。

### 6.2 原生更新桥

- `UpdatePolicy`（纯 Java）：要求 `apkUrl` 为绝对 `https://`、有 host、无 userinfo、路径以 `.apk` 结尾（query/fragment 不拒绝，下载时 fragment 不发送）；sha256 必须恰为 64 hex 并转小写；`versionCode > 已安装 versionCode`；单 APK 上限 200MiB；`.apk`/`.apk.part` 文件名与 `content://com.platform.pwa.shell.updates/apk/<versionCode>` 严格映射；错误到 `error:<CODE>` 的映射有界。
- `NativeBridge.downloadAndInstallUpdate(apkUrl, sha256, versionCode, token)`：先校验 token（错误 `ERR:AUTH`），再校验 URL/sha/version（`ERR:INVALID`/`ERR:VERSION`）、单飞 busy（`ERR:BUSY`），然后检查 `canRequestPackageInstalls()`；未授权时通过主线程打开 `Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES`（`package:<pkg>`）并返回 `ERR:INSTALL`，不下载。校验与权限检查通过后启动 daemon 线程，JS 线程立即返回 `started`。
- 后台线程：`HttpURLConnection` GET，connect 15s / read 30s，最多 5 次重定向且每次仅允许绝对 https、有 host、无 userinfo；`Accept-Encoding: identity`；同时按 `Content-Length` 与流式已读字节执行 200MiB 上限；流式计算 SHA-256；写入 `filesDir/updates/<versionCode>.apk.part`（目录 0700、文件 0600），fsync 后校验哈希，再用 `PackageManager.getPackageArchiveInfo` 校验包名与 versionCode（必须等于请求值且大于已安装值）；通过后原子 rename 为 `<versionCode>.apk`，清理其他旧版本 APK 与残留 `.part`。签名一致性由系统安装器校验，桥内不额外比签名。
- 安装：主线程再次检查未知来源权限，然后用 `Intent.ACTION_VIEW` + `application/vnd.android.package-archive` 打开 `content://com.platform.pwa.shell.updates/apk/<versionCode>`，带 `FLAG_GRANT_READ_URI_PERMISSION | FLAG_ACTIVITY_NEW_TASK` 与 `ClipData` 读授权；必须由用户在系统安装确认界面确认，不静默安装。
- 错误映射：`AUTH` token；`INVALID` URL/sha/versionCode 格式或归档不可解析；`BUSY` 已有更新在下载/校验/启动安装；`NETWORK` 网络、HTTP、重定向、下载超限；`HASH` SHA-256 不匹配；`VERSION` 不高于已安装版本或归档包名/versionCode 不符；`INSTALL` 未知来源权限、安装器无法启动、本地写文件/原子发布失败。失败时删除 `.part`，不影响旧版本；不写 URL/token/路径日志。
- `getUpdateState(token)`（可选轮询）：token 错误返回 `ERR:AUTH`；否则返回 `idle` / `downloading` / `ready` / `error:<CODE>`。`ready` 表示 APK 已校验并已发出系统安装确认；单飞标志与状态为进程级静态变量，页面导航/重建不打断进行中的下载，进程死亡后回到 `idle`。不暴露路径/token/URL。

### 6.3 Manifest / Provider

- `AndroidManifest.xml` 增加 `REQUEST_INSTALL_PACKAGES`；新增 `UpdateFileProvider`（authority `com.platform.pwa.shell.updates`，`exported=false`、`grantUriPermissions=true`），只读提供 `apk/<versionCode>`，仅当 `filesDir/updates/<versionCode>.apk` 存在；`getType` 返回 APK MIME，`query` 只返回显示名/大小/MIME，`openFile` 仅允许 `r`。
- 既有 `TransferFileProvider`、`files` authority、`usesCleartextTraffic=true` 与其它权限/Activity 未改。

### 6.4 测试与构建

- 新增 `UpdatePolicyTest`（8 个 JVM 测试）：URL/重定向、SHA-256 长度/字符/已知向量、版本比较、200MiB 上限、文件名与 content URI 严格映射、状态有界映射。
- `:nativeapp:testDebugUnitTest`：41 个测试全部通过（Bridge 5、LocalBrowse 4、Origin 6、ShareTarget 8、Transfer 10、Update 8）；`assembleDebug` 与 `assembleRelease` 通过。APK 清单包含 `REQUEST_INSTALL_PACKAGES` 与 `com.platform.pwa.shell.updates` provider；release 用共享 keystore 签名（v2/v3）。
- 未运行模拟器/真机安装确认：下载、未知来源授权、系统安装器读取 provider、同签名升级替换需设备验证。

### 6.5 局限

- 未在本地验证 APK 签名证书（依赖系统安装器）；未实现断点续传、后台 `DownloadManager` 下载、取消更新、下载进度百分比（仅有状态）；状态不跨进程持久化。
- 未知来源权限未授权或授权后，需要用户再次点击更新（PWA 收到 `ERR:INSTALL`）；当前 PWA 不轮询 `getUpdateState`，仅用 `started` 提示。
- 200MiB 上限覆盖声明长度与流式读取；设备存储不足仍可能在写文件时失败并映射为 `ERR:INSTALL`。


## 7. Wave 15 交付与验证（2026-12-28）

- 服务端/发布：`scripts/publish-android-update.sh` 从 APK 读取 package/versionName/versionCode、SHA-256，写 `<release>/web/update.json`（相对 APK 复制到 `web/android/`）并原子更新 `VERSION` 清单（`install-release.sh` 严格校验通过）；支持 GitHub Release 绝对 HTTPS `apkUrl` 模式；不自动上传 GitHub/重启服务。插件市场仍是独立的 `[[pluginRepos]]` 签名索引，与更新清单无代码依赖。
- 客户端：`client-update.ts` 解析清单/原生 info、按 min/latest 判断 mandatory/optional、fetch `/update.json`、DOM 提示、token 保护的 native bridge 调用；默认同源、无 native info（TWA/Chrome）不检查；强制提示不可“稍后”；测试 59 文件/714。
- Android：主页面注入无 token 的 `__platformNativeClientInfo`；`PlatformNative.downloadAndInstallUpdate(apkUrl,sha256,versionCode,token)` 后台 HTTPS 下载、200MiB 上限、SHA 校验、APK 包/版本校验、私有 updates 文件、`ACTION_VIEW` content URI 安装确认；`getUpdateState` 可选；`REQUEST_INSTALL_PACKAGES`/未知来源设置/用户确认；JUnit 41 通过；debug/release 构建签名通过。
- 模拟器端到端：发布临时 0.1.0→0.1.1 更新（`minSupported=100`、`latest=101`、relative APK），0.1.0 release APK 启动并配对后显示“发现新版本”，点击“更新到 0.1.1”下载并弹出 Android 系统“是否更新此应用”，点击 Update 后实际安装成功，`dumpsys package` 显示 versionCode=101/versionName=0.1.1，重启页面不再提示；之后移除测试 update.json/0.1.1 APK 并重建正式发布集，测试设备和文件清理。
- 未验证：真实 GitHub asset 下载/私有仓库（按设计由服务器清单提供 URL，不直连 GitHub API）、非测试两天后的真实站点环境、发布脚本自动上传 GitHub、服务器自更新、下载进度/取消/断点、用户拒绝未知来源授权后的重试流程；系统安装确认由 Android 完成。
