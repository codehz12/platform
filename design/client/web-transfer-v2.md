# 网页取送（Wave 14）：Chrome/分享、最小本地取送 WebView、服务器工作区文件桥

| 项目 | 内容 |
|---|---|
| 状态 | Wave 14 已实现并模拟器/单测验证（2026-12-28）；真机第三方站点/IME/下载待验证 |
| 范围 | 文件视图“从网页取回/发送到网页”；Android Share Target URL；原生壳最小本地取送 WebView；PWA→原生暂存文件→网页文件选择器（服务器工作区文件交接）；不做通用浏览器/自动验证码 |
| 相关 | [web-download.md](web-download.md)、[android-native-shell-p2-1.md](android-native-shell-p2-1.md)、[docs/quickstart.md](../../docs/quickstart.md) |

## 1. 产品语义

- `从网页取回`：原“网页下载”；公开 URL 走服务器 `webtask`，需要登录时回退 Chrome 下载 + 上传工作区。
- `发送到网页`：文件视图中对文件操作；客户端把工作区文件流式暂存到原生壳私有缓存，然后打开最小本地取送 WebView。网页 `<input type=file>` 出现时，原生选择器同时提供“本地文件”和已暂存的服务器文件。
- 浏览器/Chrome 负责访问/登录/发现；平台负责取送与文件交接，不新增通用浏览器。

## 2. Android Share Target（URL）

- `MainActivity` intent-filter：`ACTION_SEND` + `text/plain`（`exported=true`）；只读取 `EXTRA_TEXT` 中第一个 `http/https` URL；参数缺失/非 HTTP 时正常启动 PWA。
- 分享 URL 加载到 PWA 的同一 HTTPS origin 的 fragment：
  ```text
  https://<pwa-origin>/#web-download=<url-encoded-url>
  ```
  fragment 不发送给服务器；不写日志/审计。`onNewIntent` 同样处理（已加载时 `loadUrl` 到该 fragment）。
- 客户端读取 hash（boot 与 hashchange）：清除 hash（replaceState），保存 pending URL；未配对时等配对完成；已配对/连接 ready 时打开文件 View 并打开“从网页取回”面板预填 URL。若无法自动打开，至少不丢 URL。

## 3. 原生壳文件暂存桥（PWA 主 WebView，token 保护）

在现有 `PlatformNative` bridge 增加方法（均要求主页面 token；不返回宿主路径）：

```text
beginTransfer(name, mime, token) -> transferId | "ERR:<code>"
appendTransfer(id, base64Chunk, token) -> "ok" | "ERR:<code>"
finishTransfer(id, token) -> "ok" | "ERR:<code>"
cancelTransfer(id, token) -> void
openTransferBrowser(token) -> "ok" | "ERR:<code>"
```

- 暂存文件写入 app 私有目录 `files/transfer/<id>.bin`（名称清洗，仅显示名；上限 2GiB/文件；文件权限 0600，目录 0700）；元数据（id/name/mime/size）保存在同目录索引；不写宿主绝对路径到 JS/日志。
- `begin/append/finish/cancel` 同步 `@JavascriptInterface`，后台线程执行；分块 64KiB 原始字节（Base64）；错误返回有界 `ERR:*`；token 每次页面加载随机；崩溃/取消清理临时 .part；暂存保留供后续选择，最多保留最近 20 个，超出最旧清理（实现可调）。
- `openTransferBrowser` 启动 `LocalBrowseActivity`（独立 Activity；建议独立进程 `:transfer`，不注入 PlatformNative bridge）。没有暂存也允许打开（地址栏浏览/本地文件上传）。
- PWA 侧 `BrowserFiles` 新增：
  ```ts
  nativeTransferAvailable(): boolean
  stageForTransfer(file: {name: string; blob: Blob}): Promise<void>
  openNativeTransferBrowser(): Promise<void>
  ```
  分块/错误语义与 save bridge 一致；bridge 不可用抛 `host.unavailable`；不泄露 token/宿主路径；暂存失败 cancel。
- 文件视图：
  - 工具栏原“网页下载”文本改为“从网页取回”（保留 `data-action="web-download"` 兼容）；面板内文案同步。
  - 工具栏/每文件行新增“发送到网页”动作（`data-action="send-to-web"`，需要 native transfer）；对选中文件走现有 fs 下载流式读取/进度，最终通过 `stageForTransfer` 暂存，再调用 `openNativeTransferBrowser`；失败显示在任务/错误区，可取消/清理。
  - 当原生桥不可用时隐藏相关按钮（TWA/浏览器场景保持原样）。
- 分享 URL 处理由 Shell/main 统一完成；文件视图通过共享事件/预填参数打开“从网页取回”面板。

## 4. LocalBrowseActivity（最小本地取送 WebView）

- 独立 WebView + 极简 UI：URL 输入框、前往、后退、刷新；页面加载目标网站；只允许 http/https；不拦截同源/跨站导航（明确模式）；禁止 file/content/mixed、安全浏览、debug 才远程调试；不使用 PWA 的 `PlatformNative` bridge。
- `onShowFileChooser`：
  - 始终提供“本地文件”（系统 `ACTION_OPEN_DOCUMENT`，多选）；
  - 若有暂存文件，提供“服务器文件”列表（名称/大小）；选择后返回自定义 `ContentProvider` 的只读 `content://` URI（流式读取 `.bin`，不整文件进内存，不暴露路径）；支持单文件；多选可只对本地文件支持；取消回调清空。
- 下载：http/https DownloadListener → DownloadManager（带 WebView Cookie）；blob 不做自动回传（后续）；下载落系统 Downloads；用户回 PWA 文件视图上传工作区。
- 安全：独立 Activity/进程与 PWA WebView 存储隔离（WebView data directory suffix 或独立进程）；不把本地网页 Cookie 交给服务器；不记录 URL/内容；地址/错误不得插入 HTML；不自动打开未知 scheme。
- 从 PWA `openTransferBrowser` 启动；可选 intent extra `url`（仅 http/https）用于预留。

## 5. 测试

- Android：Share intent URL 解析（http/https/多文本/缺失/非法 scheme）；transfer bridge token/分块/取消/文件权限/索引/最近 N 清理/无宿主路径；LocalBrowseActivity/chooser 策略和 provider MIME/openFile（JVM 纯逻辑 + build）；TWA/旧功能不回归。
- Client：`BrowserFiles` stage/open 分块/错误/无 bridge；文件视图按钮文案/发送到网页/进度失败/隐藏；hash share 打开与未配对 pending；既有测试；E2E 14。
- 模拟器：分享 URL 启动 PWA（预填）；打开本地取送页；本地文件/暂存文件选择器（至少手动 smoke）；真机 IME/网站实际登录仍待用户。

## 6. 客户端实现注记（Wave 14，2026-12-28）

- 原生暂存桥：`client/src/host/files.ts` 新增 `NativeTransferBridge` 接口与 `NATIVE_TRANSFER_CHUNK_SIZE`（复用 64KiB/标准 Base64/每页 token）；`NativeSaveBridge` 与 `FilesHost` 形状保持兼容，`FilesHost` 的三个 transfer 方法为可选，浏览器/TWA 不实现。
  - `nativeTransferAvailable()` 仅检查当前 frame（`globalThis`/同 frame `window`）的 `PlatformNative`、非空 `__platformNativeToken` 与 `begin/append/finish/cancelTransfer` + `openTransferBrowser` 全部函数；不读 `top`/`parent`。
  - `stageForTransfer` 失败（含 begin 返回 `ERR`/非法 id、append/finish 非 `ok`、Blob 读取失败、bridge 抛错）先尽力 `cancelTransfer`，再抛 `host.unavailable`，details 为 `{operation:'files.save', reason:'native_transfer_failed'}`；无 bridge/token 或不完整时抛 `{operation:'files.save', reason:'native_transfer_unavailable'}`；不做 anchor 回退，错误消息/details 不含 token。
  - `openNativeTransferBrowser` 调用 `openTransferBrowser(token)`，仅 `ok` 成功；失败 details 为 `{operation:'files.transfer.open', reason:'native_transfer_open_failed'}`，无 bridge 时为 `native_transfer_unavailable`。
  - 既有 `save()` 行为不变（仅抽取共用分块 helper，错误 shape 仍为 `native_bridge_failed`）。
- 文件视图（`client/src/renderers/files/renderer.ts`）：
  - 入口文案改为“从网页取回”（`data-action="web-download"` 不变），面板标题/`aria-label`/状态/按钮（`取回`、`取消取回`、`data-action="webtask-download"` 不变）/提示中的 webtask 语义同步为“取回”；`webtask` 能力错误/原因标签（`capabilities/webtask/client.ts`）同步更新，`data-action` 与 `data-role` 选择器保持不变。客户端浏览器下载提示仍保留“下载”一词。
  - `DownloadTask` 增加 `mode: 'save' | 'transfer'`；`sendEntryToWeb` 复用同一 fs 流/摘要/续传/进度/取消流程，完成后走 `stageForTransfer` → `openNativeTransferBrowser`，不调用 `files.save`；Blob 生成后即清空 chunk 列表，取消在暂存前生效、暂存期间取消后不再打开取送页。按钮显隐与执行均以 `ctx.host.files.nativeTransferAvailable?.() === true` 为准；工具栏新增 `open-transfer-browser`（“打开取送网页”，不暂存）。
  - 分享 URL 由 `RendererContext.webTransferShare` 提供：文件视图初始 `fs.v1/list` 成功后消费一次并预填面板，不自动 probe、不因挂载失败丢 URL；无 `webtask.v1` 能力时不消费（保留 pending），也不显示面板。
- 分享 URL（`client/src/app/web-transfer-share.ts` + `client/src/main.ts` + `client/src/app/shell.ts`/`view-host`）：
  - `extractWebDownloadFragment`/`takeWebDownloadFragment` 只读取并移除 fragment 中的 `web-download` 成员，保留 `#pair=` 等其他成员；`takeWebDownloadFragment` 出现该成员即 `history.replaceState(pathname+search+remainingHash)`，非法 scheme/解码失败也清除但不入 pending；合法值限绝对 http/https。
  - `main` 在启动时先读分享 fragment、再处理 `#pair=`；监听 `hashchange` 同样处理。URL 只存 `WebTransferShareStore` 内存，不写日志/本地存储、不随请求发送。
  - 仅在已配对（auth ready）+ 连接 `ready` + Shell 已挂载后调用 `Shell.openSharedWebDownload()`（内部打开一个新的文件 View）；每个 URL 自动尝试一次，打开失败时 pending 保留；配对/连接未就绪时等待就绪事件。
  - 无 `webtask.v1` 时自动打开无法显示面板：URL 仍保留在内存 pending，不丢；用户重新配对/重连亦不重复自动弹文件 View。
- 测试：`tests/unit/host-files-transfer.test.ts`（可用性/当前 frame/无 top-parent/分块/空文件/失败取消/错误 shape/token 不泄露/open 成功与失败/无 bridge）；`tests/unit/files-renderer-web-transfer.test.ts`（显隐/文案/发送流/进度/失败/下载中与暂存中取消/桥中途消失/打开取送页/分享预填与能力缺失保留 pending）；`tests/unit/web-transfer-share.test.ts`（解析/清除/保留 pair/非法 scheme/pending store）；`tests/unit/main.test.ts` 新增（配对就绪初始打开、未配对 pending、hashchange、非法 scheme 清除、`#pair=` 与分享共存）。既有 `files-renderer-webtask.test.ts`、`webtask-client.test.ts`、`host-files.test.ts` 等断言随之更新并通过。
- 未改 Android/server 代码；Android 侧 `MainActivity`/`LocalBrowseActivity`/桥实现由并行的 Android 工作项完成。

## 7. Android 原生侧实现注记（Wave 14，2026-12-28）

范围：`android/nativeapp`（`com.platform.pwa.shell`）与本注记；未改 TWA/client/server/docs，未 git commit、未部署。真机安装、网站实际登录/IME 仍待用户验证。

### 7.1 Share Target URL

- `AndroidManifest.xml`：`MainActivity` 增加 `ACTION_SEND` + `text/plain` intent-filter（沿用 `exported=true`），`launchMode=singleTask`，`onNewIntent` 同样处理；`launcher`/`MAIN` 启动不变。
- `MainActivity`：冷启动仅在 `savedInstanceState == null` 时消费 share intent（避免进程重建重放旧请求）；`onNewIntent` 在目标 URL 等于当前 WebView URL 时跳过（避免重复 load 循环）。非 SEND、无 URL、非法 URL 均保持当前页/正常 startUrl，不改变原启动路径。
- `ShareTargetPolicy`（纯 Java）：扫描 `EXTRA_TEXT` 的第一个 ASCII `http://`/`https://` token；跳过 `xhttps://` 等粘连前缀；中文等非 ASCII 文本可位于 URL 前后并结束 token；去掉句末 `. , ; : ! ?` 与未配对的右括号，保留平衡括号；拒绝缺失、非 http(s)、无 host、含 userinfo、超长/超扫描上限。共享文本扫描上限 256KiB、单 URL 上限 8KiB。
- `buildShareLoadUrl` 只接受 `OriginPolicy.canonicalizeStartUrl` 校验后的规范 HTTPS 起始 origin，输出 `startUrl + "#web-download=" + percent(sharedUrl)`；编码为 UTF-8、RFC 3986 unreserved 保留、其余 `%HH`（`+` 编码为 `%2B`）。分享 URL 只进入 fragment，从不作为主 frame URL；`OriginPolicy` 同源白名单不变，无任意 host 加载。
- 不写 URL/日志；无新权限。

### 7.2 暂存桥

- `NativeBridge` 在现有 `PlatformNative` 对象上新增 token 校验方法：`beginTransfer(name,mime,token)`、`appendTransfer(id,base64Chunk,token)`、`finishTransfer(id,token)`、`cancelTransfer(id,token)`（void）、`openTransferBrowser(token)`；失败返回有界 `ERR:*`（`AUTH/INVALID/LIMIT/TOO_LARGE/NO_TRANSFER/IO/STORAGE/UNAVAILABLE`），不写日志、不返回宿主路径/token。
- 存储：`filesDir/transfer/<id>.bin`；进行中写 `<id>.bin.part`，finish 关闭并 rename 后才写索引；元数据索引 `index.tsv`（`id<TAB>name<TAB>mime<TAB>size<TAB>createdAt`，newest first）。目录 0700、文件/索引 0600。id 为 128 位随机 URL-safe；显示名经 `BridgePolicy.sanitizeDisplayName`，MIME 经 `normalizeMimeType`；不接收路径/URI。
- 限制：单文件 2GiB；同时进行中最多 4 个；分块复用 save 桥的 Base64 校验上限；完成文件最多保留最近 20 个（按 createdAt，单调递增），finish 时清理最旧 `.bin` 与索引。
- 生命周期：页面导航/`shutdown` 只取消进行中 `.part`，已完成暂存保留；取消进行中删除 `.part`；对已提交 id 调用 `cancelTransfer` 会显式删除对应 `.bin` 与索引行（不是自动清理）。主进程启动 `TransferStore(recover=true)` 清理崩溃遗留 `.part`、索引临时文件、无索引/被淘汰的 `.bin`，并重写索引；打开本地取送页不删除暂存文件。provider/local browser 使用只读模式（`recover=false`），不与主进程进行中暂存竞争。
- `openTransferBrowser` 用 `Intent` 启动 `LocalBrowseActivity`（`NEW_TASK`），不接受 JS 传入 URL/path；成功返回 `ok`，启动失败 `ERR:UNAVAILABLE`。

### 7.3 LocalBrowseActivity 与 TransferFileProvider

- `LocalBrowseActivity`：`exported=false`、独立进程 `:transfer`；API 28+ 在创建 WebView 前调用 `WebView.setDataDirectorySuffix("transfer")`（每进程一次），与 PWA WebView 数据目录隔离；不注入任何 `addJavascriptInterface`；debug 才开 WebView 远程调试。可选内部 extra `url` 仅接受 http/https，否则 `about:blank`。
- 极简原生 UI（LinearLayout）：URL EditText + Go、Back、Reload、WebView；支持返回键（WebView 历史优先，然后 finish）、横竖屏/分屏不重建。只接受 http/https 导航与初始 `about:blank`，http/https 同站/跨站均不拦截（浏览器语义）；file/content/javascript/data/blob/intent 等其他 scheme 拒绝。WebView 设置：JS/DOMStorage/database 开启，file/content 访问关闭，mixed content NEVER，安全浏览，多窗口/JS 弹窗关闭，不忽略 SSL 错误；地址栏/错误只用原生控件与固定提示，不插入 HTML，不记录 URL。
- 下载：`DownloadListener` 仅 http/https → `DownloadManager`，文件名经显示名清洗、带 WebView Cookie（去控制字符、限长）；blob/data 等提示不支持。Cookie 仅在本机 WebView/本机下载使用，不回传服务器。
- `onShowFileChooser`：无暂存文件直接走系统 `ACTION_OPEN_DOCUMENT`（沿用 GET_CONTENT 回退，本地多选）；有暂存文件则弹出原生 AlertDialog（标题“选择文件”），首项“本地文件”，其后逐个“服务器文件: <名称> (<大小>)”。“本地文件”继续系统多选；“服务器文件”单选，返回 `TransferFileProvider` 的只读 `content://` URI（并对本 package `grantUriPermission`）。旧回调在再次触发/销毁时释放；取消/返回对话框回调 null，回调只消费一次；本地多选、暂存单选。
- `TransferFileProvider`：authority `com.platform.pwa.shell.files`，`exported=false`，`grantUriPermissions=true`，仅 `content://com.platform.pwa.shell.files/staged/<id>`；id 必须通过随机 id 校验且存在于已提交索引；`openFile` 只接受读模式，返回 `ParcelFileDescriptor`（不暴露路径，拒绝写）；`getType` 来自元数据；`query` 提供 `DISPLAY_NAME`/`SIZE`/`MIME_TYPE`，未知/路径列返回 null；insert/update/delete 抛只读异常。暂存文件通过 `.bin` 流式读取，不整文件进内存。
- 无日志；本地取送页不持有 PWA bridge/token/设备密钥。

### 7.4 测试与构建

- JVM：`:nativeapp:testDebugUnitTest` 33 项通过（原有 `OriginPolicyTest` 6、`BridgePolicyTest` 5；新增 `ShareTargetPolicyTest` 8、`LocalBrowsePolicyTest` 4、`TransferPolicyTest` 10）。覆盖 share 提取/多 URL/缺失/非法 scheme/userinfo、start origin 构造与百分号编码、LocalBrowse 导航/地址栏策略、暂存 id/名称清洗/MIME/2GiB 限额/索引 round-trip/异常行/条数上限/最近 20 保留/URI 映射/大小格式化。
- 构建：`scripts/build-android-native.sh --debug` 与 `--release` 均成功（`--start-url` 为当前 Tailscale origin，与 `~/.config/platform/config.toml` 的 `pwa.origin` 校验一致）；release `apksigner verify` 通过；产物 `dist/android/platform-0.1.0-native-debug.apk`、`dist/android/platform-0.1.0-native.apk`。
- 模拟器（`$HOME/android-emulator`，Android 16/API 36，debug APK）smoke：
  - Share intent 冷启动后 WebView URL 为 `<origin>/#web-download=<编码后的分享 URL>`；`onNewIntent` 更新为新 URL；无 URL 分享不改变当前页；普通 MAIN 启动为纯 startUrl。
  - 用 DevTools 调 bridge：错误 token 的 `beginTransfer`/`openTransferBrowser` 返回 `ERR:AUTH`；第 5 个并发进行中返回 `ERR:LIMIT`；begin/append/finish 后 `files/transfer` 目录 700、`.bin`/`index.tsv` 600，显示名已清洗；连续 finish 21 个后保留 20 个并淘汰最旧；重启后 `.bin.part`、孤儿 `.bin`、索引 `.tmp` 被清理。
  - 本地取送页运行于 `:transfer`、页面中 `PlatformNative` 为 undefined；http 页面可加载；文件选择器列出“本地文件”和暂存文件；选择暂存文件后页面读到正确名称/MIME/大小/内容（验证 provider query/getType/openFile 与 content URI）。选择“本地文件”能打开 DocumentsUI，取消后返回页面。
  - 本地服务器观察到下载 URL 的请求携带了本地 WebView 通过 `document.cookie` 设置的 Cookie。

### 7.5 偏差与限制

- Manifest 的 `usesCleartextTraffic` 从 `false` 改为 `true`，以支持本地取送浏览器打开 http（设计要求 http/https）；PWA 主 WebView 仍由 `OriginPolicy` 限制为 HTTPS 起始 origin、混合内容 NEVER。若安全评审要求全局禁止明文，需改为仅 https 或另行拆分进程/网络策略。
- WebView 数据目录后缀隔离需 API 28+；API 26–27 只有独立进程隔离，没有 suffix。
- 分享 URL 提取只接受 ASCII URL token（原始非 ASCII URL 应由分享方百分号编码）；含 userinfo 的 URL 被拒绝。分享 URL 的私网/SSRF/可抓取性校验仍由 PWA/server 侧负责，Android 只负责传 fragment。
- 暂存文件列表不按 `<input accept>` 过滤（系统本地选择器按 accept 过滤）；服务器文件暂不支持多选。
- 当前模拟器镜像没有可用的 `download` 系统服务，`DownloadManager` 实际入队/落盘未能端到端验证；代码沿用既有 `MainActivity` 的 DownloadListener 模式。真机仍需验证 WebView 对真实登录站点、IME、下载和文件选择的兼容性。


## 6. Wave 14 交付与验证（2026-12-28）

- 客户端：文件视图“从网页取回/取回/发送到网页/打开取送网页”；分享 URL hash 处理与 pending；BrowserFiles native transfer bridge；58 测试文件/686 测试通过；E2E 14 通过。
- Android：ShareTarget/Url/LocalBrowse/TransferPolicy 纯 JVM 测试 33 项；debug/release APK 构建+签名；模拟器验证 share intent、预填面板、暂存桥/token/保留策略、本地取送页/文件选择器/content URI、http 页面/cookie；`usesCleartextTraffic=true` 仅服务取送页 http，PWA 主 WebView 仍 HTTPS。
- 线上集成：PWA 部署；模拟器 release APK 配对后接受分享 URL 并打开文件视图预填 `https://example.com/`；文件行“发送到网页”成功打开本地取送页（暂存完成）；测试设备/文件清理。
- 未验证：真实第三方站点登录/文件输入、DownloadManager 落盘（模拟器镜像缺 download 服务）、真实平板 IME/Doze、全局 HTTP 策略评审、网页下载自动回传工作区（下一阶段）。
