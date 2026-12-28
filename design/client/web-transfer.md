> 状态注记（2026-12-28）：此早期方案已被 [web-transfer-v2.md](web-transfer-v2.md) 的“从网页取回/发送到网页 + 原生取送 WebView + 文件桥”实现取代；保留作为背景。

# 网页取送：本地 WebView + 服务器工作区文件桥（Wave 14 方案定稿）

| 项目 | 内容 |
|---|---|
| 状态 | 方案定稿，待实现（2026-12-28） |
| 目标 | 把“服务器在网页上传/下载文件”做成清晰任务，而不是增加通用浏览器；覆盖公开直连、需要登录的客户端中转、网页文件选择器直接看到服务器工作区文件 |
| 非目标 | 通用浏览器/标签页/书签/扩展、客户端 Cookie 同步、自动操作任意网站登录/验证码、全局 DocumentsProvider、服务器远程桌面 |
| 相关 | [web-download.md](web-download.md)、[android-native-shell-p2-1.md](android-native-shell-p2-1.md)、[management-actions.md](management-actions.md)、[server/webtask.md](../server/webtask.md)、[server/admin.md](../server/admin.md) |

## 1. 定稿结论

1. **产品名与入口是“网页取送”**：文件视图提供“从网页取回”“发送到网页”，管理页提供传输任务/状态；现有“浏览器”降级为 **服务器浏览器（调试/自动化）**，不再作为日常主入口，也不继续扩展通用 HCI。
2. **不把客户端本地浏览塞进 PWA**。PWA/TWA 继续使用系统 Chrome/Share Target；真正的本地浏览模式只在原生 Android 壳 `Platform Native` 中实现。
3. **自动文件选择只用原生壳内最小本地 WebView**。文件选择器由 `Platform Native` 的 `WebChromeClient.onShowFileChooser` 控制，不实现 Chrome 扩展，不依赖系统 Chrome 的文件选择器，不先做全局 `DocumentsProvider`。
4. **登录态留在客户端**。需要登录的下载/上传走平板一次；服务器永远不接收客户端 Cookie/密码/localStorage。公开资源仍然由服务器 `webtask` 直连下载。
5. **服务器协议只做小幅扩展或不扩展**：v1 复用 `fs.v1`（列出/读取/上传工作区文件）和 `webtask.v1`（公开直连下载/任务），不为客户端会话增加 cookie 代理或通用远程浏览器 API。
6. **PWA 主 WebView 是唯一持有设备密钥/已认证 WSS 的页面**；本地浏览 WebView 不注入 `PlatformNative`/`PlatformShell`，不共享 PWA WebView profile。原生壳通过内部 broker 请 PWA 主 WebView 代为访问工作区。
7. **隔离优先**：本地浏览 WebView 运行在独立 Android 进程 `:localweb`，使用独立 WebView 数据目录（API28+ `setDataDirectorySuffix`）；API26–27 不提供自动文件桥，只保留 Chrome/手动 SAF 回退。禁止用“同进程共享 WebView profile”的捷径。

## 2. 架构

```text
Platform Native（main process）
├─ PWA WebView（现有，已配对，拥有设备密钥/WSS）
│   ├─ 文件/任务/管理 UI
│   └─ ShellBroker JS host（新增，token 保护）
│        ├─ workspace.list / workspace.cacheFile / workspace.uploadCached
│        └─ 通过既有 fs.v1 / webtask.v1 调用服务器
├─ Broker service（导出给 :localweb，非导出给其他 app）
├─ 文件缓存目录（app-private；随机 cacheId）
└─ LocalBrowserActivity（android:process=":localweb"）
     ├─ 最小本地 WebView + 地址栏/前进后退/刷新
     ├─ 独立 WebView profile；不注入任何 JS bridge
     ├─ onShowFileChooser：
     │    ├─ 本地文件 → SAF
     │    └─ 服务器工作区 → broker → 缓存 → content:// URI
     ├─ DownloadListener：http/https → 带 WebView Cookie 抓取到缓存
     └─ 下载确认后 broker → PWA → fs.v1/upload → 工作区
```

- `:localweb` Activity 可以启动、关闭、旋转、退后台；它不持有 PWA 的设备密钥或长期 token。它只需要访问 app 私有缓存和内部 broker。
- PWA 主 WebView 保持运行（主 Activity 在本地浏览时不被销毁，且不在 broker 需要时调用 `webView.onPause()`）；如果主进程被杀，本地浏览显示“会话已失效”，退回系统 Chrome/手动模式。
- 本架构不启动第二套服务器浏览器，不改变 TWA、`browser.v1`、`webtask.v1` 的既有语义。

## 3. 用户入口与流程

### 3.1 入口

- 原生壳首页/文件视图：**网页取送**（仅原生壳且已启用本地浏览能力时显示）；
- 文件行操作：**发送到网页**（把该工作区文件作为“发送文件”带入取送会话）；
- 文件视图：**从网页取回**（原“网页下载”面板，增加 URL 分享预填与“通知客户端打开”提示）；
- 系统 Chrome → Android Share Target：分享 URL 给 Platform Native，打开取送页面/面板并预填 URL（仅 URL）；分享文件时走现有 SAF 上传工作区；
- 管理页任务：只显示服务器直连 WebTask 任务；客户端中转的进度显示在本地取送会话/文件视图上传任务中（v1 不伪造服务器任务）。

### 3.2 公开直连下载

```text
客户端找到 URL
  → 文件视图“从网页取回”
  → 服务器 webtask.probe
  → direct=true 且用户确认目标目录/文件名
  → webtask.download 后台下载到工作区
```

适用：公开直链、附件、非登录 HTML、非私网。已有实现，保持。

### 3.3 需要登录的下载

```text
本地浏览 WebView 打开页面（用户自行登录）
  → 点击下载（http/https）
  → WebView DownloadListener
  → Native 用 WebView CookieManager 的 Cookie 抓取到 app 缓存（不发给服务器）
  → 取送会话显示“保存到工作区 <dir>/<name>”确认
  → PWA broker 从缓存读取并调用 fs.v1/upload 上传到工作区
  → 本地浏览显示完成/失败；文件仍在客户端网站会话内发起
```

- `blob:` / `data:` 下载 v1 不支持自动抓取；显示提示并保留 Chrome/Downloads 回退。
- 下载文件默认不覆盖工作区已有文件；冲突让用户改名/取消。
- 取送会话有明确目标工作区/目录；普通本地浏览下载不自动进工作区，必须由本会话/用户确认。
- 网站必须看到服务器出口 IP 时，使用平板 Tailscale exit node/代理，不在平台内伪造服务器直连。

### 3.4 网页文件选择器选择服务器文件

```text
本地浏览 WebView 的网页：
<input type=file> 被触发
  → onShowFileChooser
  → 原生选择面板：
       [本地文件]  → ACTION_OPEN_DOCUMENT
       [服务器工作区] → broker 获取工作区目录/文件
  → 选择服务器文件
  → PWA 通过 fs.v1 读取并流式写入 app 缓存（cacheId）
  → Native 返回 content:// URI（FileProvider）
  → 网页正常把文件上传到网站
```

- 网页只看到 Android 的 content URI，不会看到服务器路径/认证信息；
- 上传流量从平板到网站；服务器不接收该网站 Cookie；
- 支持 `accept` MIME 过滤；v1 支持单选，`multiple` 输入先明确提示“服务器文件暂不支持多选”或隐藏服务器选项；
- 本地文件选择保留现有 SAF；服务器文件是新增选项。

### 3.5 发送工作区文件到网页

```text
文件视图 → 文件操作“发送到网页”
  → 原生壳打开取送会话，记录 workspaceId/path 作为预选文件
  → 本地浏览打开目标网站；用户登录
  → 页面 file input 触发 → 文件选择器默认/高亮“服务器工作区：<path>”
  → 选择后 PWA cacheFile → content URI → 网页上传
```

不自动提交表单；只提供文件，登录/确认/提交由用户或站点流程完成。

## 4. PWA ↔ Native 内部 bridge

### 4.1 现有 bridge 扩展

保持 `PlatformNative` 仅在 PWA 主 WebView 注入、使用每页面随机 `window.__platformNativeToken`。新增（全部 token 校验，且只允许 PWA 主页面）：

```text
cacheBegin(name, mime, size, token) -> cacheId | ERR:*
cacheAppend(cacheId, base64Chunk, token) -> ok | ERR:*
cacheFinish(cacheId, token) -> cacheUriToken | ERR:*
cacheCancel(cacheId, token) -> void
cacheRead(cacheId, offset, length, token) -> base64 | ERR:*  // 供 PWA 上传缓存文件
brokerReply(requestId, ok, resultJson, token) -> ok | ERR:*
```

`cacheUriToken` 是随机不透明缓存 ID，不是宿主路径；文件落 `<app cache>/transfer/<cacheId>`，目录 0700、文件 0600；缓存 TTL/退出清理。

### 4.2 Native → PWA broker 请求

Native main 进程通过 PWA 主 WebView 注入的 JS host 发起内部请求（不暴露给 local WebView）：

```text
window.__platformShellHost.handle(requestId, method, paramsJson)
PWA 回复：PlatformNative.brokerReply(requestId, ok, resultJson, token)
```

有界请求、超时、请求 ID 去重；PWA 页面重载/关闭时失败返回。方法：

```text
workspace.currentTarget {} -> {workspaceId, label, path}
workspace.list {workspaceId, path} -> {entries:[{name,kind,size,mtimeMs}]}
workspace.cacheFile {workspaceId, path} -> {cacheId,name,mime,size}
workspace.uploadCached {cacheId, workspaceId, targetDir, name?, overwrite?}
                    -> {uploadId? / fs path, size}
```

- PWA 用已有 `fs.v1`/`FileRenderer` 的下载/上传底层实现；不新建服务器 cookie/代理接口；
- 只允许当前 View 的当前工作区/有权限工作区；路径在 PWA 侧用 `os.Root` 语义校验，native 不构造 host 绝对路径；
- `workspace.list` 不返回 hostRoot；本地文件选择面板只收到条目；
- 网络/权限/设备撤销错误以有界错误码返回 native，不泄露 token/路径/服务端内部信息；
- 若 PWA 连接未 ready，broker 返回 `client.not_connected` 语义的 native 错误，UI 提示先连上服务器。

### 4.3 跨进程边界

- `:localweb` 与 main process 通过 app 内 `Messenger`/绑定服务通信，Service `exported=false`，只允许同 app/同 UID；不开放给其他 app。
- 请求参数/响应只含 cacheId、相对路径、错误码、大小/进度，不传 Cookie/token/设备密钥。
- 缓存文件位于同 app cache 目录，两进程同 UID 可读写；local ContentProvider 只打开自己缓存的随机 ID，校验 realpath 不越界。
- 主进程 PWA 崩溃/被回收：broker 请求失败，local 界面给出“回到 Platform 重新连接/使用 Chrome 手动上传”的提示，不自动降级绕过认证。

## 5. 本地浏览 WebView 规范

- 运行于 `:localweb`，创建前（API28+）`WebView.setDataDirectorySuffix("localweb")`；API26–27 不启用自动文件桥（隐藏服务器文件选项，使用 Chrome/SAF 手动）。
- 设置：JavaScript/DOMStorage/IndexedDB 允许；`allowFileAccess=false`；`allowContentAccess=true`（只给临时 content URI）；mixed content NEVER；安全浏览；不忽略 SSL；可多窗口/下载由原生控制；
- 导航：仅 http/https；不加载 PWA origin（防止把 PWA 应用/错误的会话当普通网站；显示提示或交系统浏览器）；不注入 `PlatformNative`、`PlatformShell` 或任何 getter；
- 最小 UI：后退/前进/刷新、URL、前往、菜单（关闭/切换目标/本地文件）；不做标签页/书签/历史/扩展；
- `onShowFileChooser`：选择器面板包含本地/服务器；回调必须一次消费、取消返回空、页面跳转取消旧回调；限制文件数/大小；MIME 过滤；
- `DownloadListener`：仅 http/https；Cookie 仅在该 native 抓取请求中使用，禁止写日志/给服务器；fetch 有超时、大小上限（建议 v1 2 GiB，与 webtask 对齐）、重定向限制、用户确认；blob/data 明确不支持；
- 下载/上传进度在本地会话 banner 显示；页面导航/关闭时取消未确认下载，清理缓存；已确认上传按 PWA 协议可重试；
- 本地 WebView 崩溃/渲染进程退出使用独立错误页，不影响 PWA 主 WebView；主 WebView 崩溃仍按现有 fatal。

## 6. 服务器协议边界

- `webtask.v1`：公开直连探测/下载/重试/状态/取消/列表保持；不加入客户端 Cookie 或浏览器会话；
- `fs.v1`：直接复用 `list/read/download/upload/uploadCommit/uploadCancel` 等；PWA broker 用已有客户端能力；
- 不上传/不同步客户端 Cookie、密码、localStorage、IndexedDB 设备密钥；
- v1 不新增服务器“客户端中转任务”持久化：客户端中转的进度在本地会话/PWA 上传任务；如果后续要跨重启任务中心，另立 API（避免现在过度设计）；
- 公共上传（无登录、服务器直接提交表单）不在 v1；未来可作为 webtask 的新执行器，保持任务语义一致；
- 现有 `browser.v1` 保留为服务器执行器/调试；不删除代码，不扩成主 UI；后续可把 Playwright 等执行器挂到 webtask 下。

## 7. 分阶段与验收

### Phase 0（低难度，先做）
- 文件视图“网页下载”改文案/入口为“从网页取回”；文件行增加“发送到网页”占位（非原生）提示；
- 原生壳 Share Target URL → PWA 面板预填；不新增浏览器；
- 验收：分享 URL 打开取回面板；非原生设备给出 Chrome/手动上传说明；现有 24 个测试/E2E 不回退。

### Phase 1（本地 WebView 基础，中）
- `:localweb` 进程、独立数据目录、最小本地 WebView、地址栏/导航/下载拦截；
- PWA broker 服务（cache/list/uploadCached 的基础请求）和 bridge token 校验；
- 本地文件 SAF 选择回调；
- 验收：模拟器/真机打开本地页面、登录、本地文件上传；本地 WebView 无法访问 PlatformNative / PWA 设备存储；旋转/分屏不重建；PWA 连接保持。

### Phase 2（文件桥，中）
- 服务器工作区文件 chooser、cacheFile→content URI、accept/冲突/取消、大文件流；
- 文件视图“发送到网页”预选服务器文件；
- 验收：网页 input[type=file] 选择服务器文件成功上传；PWA 侧 fs 读取/上传任务正常；网页拿不到 host 路径/token；PWA 断开时错误可读。

### Phase 3（客户端下载回传，中）
- 本地 WebView http/https 下载 → 带 Cookie 抓取缓存 → 用户确认目标 → PWA fs upload 工作区；
- 进度/取消/失败清理/冲突；`blob:`/`data:` 回退提示；
- 验收：登录页面下载成功回到工作区；下载 URL/Cookie 不写日志/审计；服务端 webtask 不变；2 GiB 限制和取消清理通过。

### Phase 4（后置，不阻塞交付）
- 公共上传的服务器执行器/Playwright；
- Chrome 全局 DocumentsProvider（只有确实需要系统 Chrome 自动共享工作区文件时才做）；
- browser 插件接入 webtask 自动化执行器；
- 远程/浏览器自动化脚本和站点适配。

## 8. 测试计划

- Native JVM：bridge token/请求 ID/JSON 校验、cacheId 路径边界、文件名/MIME、取消、大小限制、错误映射；
- PWA：broker host 请求方法、token 保护、workspace 相对路径、list/cache/uploadCached、连接不可用、取消/重试、未知方法/非法参数；
- 模拟器/真机：`:localweb` 进程隔离、独立 WebView 数据、文件 chooser 两个来源、content:// 上传、http/https 下载回传、旋转/分屏/insets、进程被杀恢复提示；
- 安全：local page 无法调用 PWA bridge、缓存 URI 仅当前选择、任意相对路径/目录穿越拒绝、Cookie 不出现在服务器日志/审计、设备撤销后 PWA broker 失败；
- 回归：现有 113 Go 测试/703、客户端 55/651、E2E 14、Android 11 不减少；真机必须验证 IME/SAF/ContentResolver。
- 开源参考许可证：仅依赖/参考 Apache-2.0/BSD/MPL 兼容组件（Android System WebView/AndroidX WebKit/AndroidX Browser/Playwright Apache-2.0）；不复制 GPL/AGPL 代码进入主程序（例如 KasmVNC 仅作可选独立方案评估）。

## 9. 主要风险/未决

1. **双进程复杂度**：`Messenger` broker + PWA WebView 主进程存活；必须处理本地 Activity 打开时 PWA 暂停/恢复和连接保持；
2. **WebView content URI**：不同 WebView/ContentProvider/FileProvider 版本对临时授权的差异，需要真机验证；如果 v1 不稳定，保留手动“缓存到本地 Downloads 再选文件”回退；
3. **大文件/低内存**：缓存和 base64 bridge 的分块、背压、取消；避免把整个文件读入 JS 内存；
4. **网站兼容**：某些站点只接受直接文件选择、跨域/验证码/多选/blob 下载；v1 明确只保证 http/https 单文件、手动登录；
5. **PWA 主 WebView 在后台被系统冻结**：broker 可能失败；失败要明确提示，不自动降级绕过认证；
6. **服务器端不共享 Cookie** 是产品约束，不是缺陷；站点需要服务器 IP 时由用户配置 Tailscale exit node/代理。

## 10. 首片交付物

- `Platform Native` 新增本地 WebView 进程 + broker service + 缓存/ContentProvider；
- PWA 新增 broker host 方法、文件视图入口/发送到网页入口、缓存 bridge 扩展；
- 文档：本文件 + `docs/android-twa.md` + `docs/usage.md` + 隐私/安全说明；
- 模拟器验证截图与真机验收清单；未通过真机前不宣称“自动文件选择”已完成。
