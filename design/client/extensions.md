# 客户端 Extension（P1）

| 项目 | 内容 |
|---|---|
| 状态 | P1 设计基线（2026-12-19）；P1 只实现 `declarative` 与 `web` |
| 日期 | 2026-12-19 |
| 范围 | 客户端扩展发现/绑定、声明式与 iframe Web 宿主、资源版本、隔离/CSP、客户端 Host API 权限 |
| 相关文档 | [决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)、[Extension 模式](../plugins/modes.md)、[插件 manifest](../plugins/manifest.md)、[插件管理](../plugins/manager.md)、[原生 Android 壳](android-shell.md)、[Shell](shell.md)、[客户端 Host API](host-api.md)、[PWA 约束](pwa.md) |

本文定义 P1 客户端 Extension 宿主。Capability 及其内置 Renderer 继续按原设计工作；Extension 用于插件自定义 UI。P1 不改变 `pty.v1`/`fs.v1` 的 Renderer，也不允许扩展绕过服务端能力/权限检查。`webview`（原生 WebView 宿主）和 `native`（原生编译扩展）属于 P2，P1 必须拒绝/禁用，不得用降级方式执行。

## 1. 模式与边界

| 模式 | P1 | 宿主 | 数据/执行方式 | 安全性 |
|---|---|---|---|---|
| `declarative` | 是 | PWA（TWA 中同一 PWA） | 插件/服务端只提供数据；宿主按白名单组件/effects 渲染 | 不执行插件 JS，首选安全默认 |
| `web` | 是 | PWA iframe | 插件包内静态 Web 资源，运行在隔离 origin/不透明 sandbox 中 | 需要 origin/iframe/token 隔离；不是 PWA 主页面同源代码 |
| `webview` | 否，P2 | 原生 Android WebView | 原生 WebView 扩展宿主 | 需要原生壳；见 [android-shell.md](android-shell.md) |
| `native` | 否，P2 | 原生 Android | 编译进 APK 的受信任扩展 | 最晚引入；签名/权限/升级成本最高 |

- 一个插件在 P1 最多有一个 `clientExtension`；为简化绑定，P1 的 `extensionId` 就是插件 `id`。若以后需要一插件多扩展，再在 manifest 增加扩展 ID，不改变本页的安全规则。
- `Capability` 使用平台内置 Renderer；`Extension` 使用插件自带的客户端 UI。二者可以同时存在，但扩展不得绕过服务端能力/权限或直接访问实例；服务端内核仍不解析扩展私有 payload。
- P1 不加载远程脚本/远程 UI：`clientExtension.entry` 必须是已安装签名插件包内 `client/` 资源；任意远程 Web 应用、第三方 CDN、远程 HTML 注入不在 P1 范围。

## 2. 扩展描述与发现

- 扩展描述来自已安装且已启用的插件 manifest 的 `clientExtension`，包含：`pluginId`/`extensionId`、active 版本、`mode`、`entry`、`clientApi` 兼容范围、资源摘要、声明式 `permissions` 与 `hostApi`。不包含设备密钥、token 或宿主绝对路径。
- 普通客户端只应看到**已安装、已启用且客户端支持该 mode/clientApi** 的扩展描述；可用但未安装的仓库条目只属于插件管理界面，不属于普通视图创建入口。
- P1 需要协议提供只读发现入口（建议 `platform.v1/extensions.list`；参数/结果编码由协议文档后续冻结，当前仅固定语义）：返回扩展描述与资源版本/入口；不得让客户端传入任意资源 URL。客户端在连接/重新握手后刷新扩展列表；P1 不要求向存量连接推送扩展变更事件。
- 扩展资源由平台按“插件 ID + active 版本 + 内容摘要”提供，只允许包内文件路径；不直接暴露宿主文件系统路径。资源不可用/校验失败时视图显示不可用，不执行旧缓存或回退到远程脚本。

## 3. 视图与扩展绑定

- 本地 `View` 存储稳定的 `extensionId`（P1 即插件 ID）、可选的实例 ID/目标参数和本地布局；**不存储可执行的资源 URL/旧版本入口**。创建 Extension View 不应自动创建服务端实例；需要实例时由用户显式新建或从已有实例列表选择，并调用对应能力操作。
- Shell 在视图挂载时解析当前 active 扩展描述，创建扩展宿主上下文并绑定 `viewId`；每个 View 有独立的宿主上下文、权限裁剪和（web 模式）独立 iframe/临时 token。扩展不能读取其他 View 的上下文/布局/数据。
- 插件 update/disable/remove 时：该扩展的现有 View 立即停止/标记“扩展不可用”，不得静默切换到新版本或继续执行旧资源；布局可保留稳定的扩展 ID，用户重新打开时使用新的 active 版本。新版本与 `clientApi` 不兼容时同样不可用，并给出诊断。
- 扩展 View 可以显示/操作服务端能力实例，但实例归属/操作仍由服务端校验；视图关闭只卸载本地视图，不停止服务端实例（除非用户显式执行该能力操作）。Extension 失去与能力的兼容性时，错误应可见，不得伪造成功。

## 4. declarative 模式

- 服务端插件/扩展只发送**数据**（建议通过插件私有能力/通道；具体协议由后续实现冻结），PWA 宿主按平台白名单组件树/字段校验并渲染。禁止 `innerHTML` 直插、任意 HTML/JS、`eval`、动态 `<script>`、任意 URL 导航。
- P1 组件/effects 必须遵循白名单与 typed action：文本/标题/列表/表格/输入/按钮/状态/导航等所需组件由实现冻结；所有字符串转义为文本。effects 只能调用宿主校验后的动作（如提交表单、执行一个已授权的能力请求、打开白名单 URL），不得直接访问浏览器网络/存储/设备 API。
- 声明式数据按不可信输入处理：限制深度/大小/节点数/字符串长度/URL 协议；错误/超时显示平台错误，不把服务端数据当代码。具体组件和 actions schema 未定前，不得让插件发送任意 React/HTML/JSX。
- 客户端 Host API 由 manifest 的 `clientExtension.hostApi` 声明、宿主按 View 裁剪；P1 的最小原则见 §7。

## 5. web 模式（iframe）

- **资源**：入口和资源必须来自已安装签名包的 `client/`，由平台提供；版本 URL 带不可变摘要，可缓存但不能跨版本混用。P1 不允许扩展 iframe 直接加载任意远程页面/脚本作为其 UI。
- **隔离**：iframe 不得与 PWA 主应用同源运行在未隔离上下文。必须采用专用 extension origin 或 sandbox 不透明 origin（不能给它与 PWA 相同的 origin 权限，也不得对不可信内容授予 `allow-same-origin`）。若当前部署无法提供真正隔离的 origin/iframe 方案，`web` 模式必须保持不可用，退用 `declarative`；不能先上线同源 iframe。
- **CSP/导航**：扩展页面使用严格 CSP（仅自身静态资源/必要受控连接；禁止 `eval`、未授权内联脚本、远程脚本）；禁止顶层导航、弹窗和任意协议跳转，外链只能通过宿主用户手势与协议白名单。宿主应限制 iframe 能力（按需求最小 `sandbox`/`allow` 属性）。
- **认证**：不得向 iframe 注入设备私钥、长期访问 token 或原始 WSS 连接。需要访问服务端数据时，由宿主通过受控 bridge/能力代理或**短期、view/扩展/audience 绑定、不可长期存储的 token**；token 在 View 关闭、插件禁用/移除、连接失效时立即失效。token 不得放入 URL 查询串/日志/fragment 持久化；具体传递方式（bridge 或受控 URL）在实现前冻结。
- **存储**：iframe/WebView 存储按扩展/版本隔离，不能读写 PWA 的 IndexedDB/设备密钥/localStorage；扩展不得依赖浏览器凭据共享或跨扩展存储。P1 不承诺扩展离线运行；资源缓存不等于业务数据离线。
- **与声明式一致**：插件 update/disable/remove、客户端 API 不兼容、资源校验失败时，Web View 立即卸载/显示不可用，不复用旧 iframe 结果。
- **P1 范围限制**：将现有完整 Web 应用（如 code-server/DSH Web）作为远程 UI 嵌入属于 P2 的原生 WebView/受控代理方向；P1 `web` 只承载已签名插件包内的受控静态 UI 资源。完整远程 Web 应用的受控网关、短时 view token、独立 origin 与开放决策见 [server/webapps.md](../server/webapps.md)。

## 6. 资源加载与版本

- 资源 URL/路径由平台按扩展 ID + active 版本 + 摘要生成，使用不可变缓存语义；客户端只通过平台提供的解析结果加载，不接受插件或用户提供的任意 URL。客户端应校验摘要/版本并在不匹配时拒绝执行。
- 客户端维护已加载扩展版本；资源加载失败、manifest 与插件版本不一致、`clientExtension.entry` 越界或扩展被禁用时，视图降级为不可用状态并显示错误，不跨版本拼接资源。
- 插件更新默认不热替换已挂载 View：旧 View 卸载后重新打开才使用新版本；这保证视图生命周期语义可解释，也避免新旧资源/数据结构混用。以后若支持无感升级，需要单独的兼容/迁移设计。

## 7. 客户端 Host API 权限

- `clientExtension.hostApi` 是显式允许列表；宿主按扩展声明和 View 权限裁剪，未声明/不允许的调用返回 `permission.denied`/可见错误。P1 不允许扩展拿到原始 WebSocket、连接对象、设备私钥或完整 PWA 存储。
- P1 可提供的最小客户端 Host API 类别由 [客户端 Host API](host-api.md) 后续冻结；原则是仅暴露受控、view-scoped 的原生能力，例如视图标题、受控剪贴板操作、用户手势触发的文件选择/保存、外链打开（协议白名单）、通知等。每个服务都要有调用者/来源、权限、速率与数据大小约束；高风险能力需明确声明并在安装/首次使用时展示。
- `declarative` 的 effects 只能调用这些服务；`web` 的 bridge/postMessage 只能用白名单消息/仅接受已授权 origin 的消息，不得传递任意 JS eval/对象注入/未校验路径。扩展不能通过客户端 Host API 绕过服务端能力权限。
- 扩展安装时展示声明的服务端 `permissions`/`hostApi` 与客户端 `hostApi`；P1 不宣称服务端 OS 权限已由客户端控制，但客户端调用必须严格按允许列表执行。

## 8. P2 预留

- `webview`：原生 Android 壳内的 WebView 扩展宿主，使用独立 WebView/数据目录、来源/导航/CSP 限制、view-scoped token 与白名单 native bridge；其计划见 [android-shell.md](android-shell.md)。P1 不实现、不得执行带 `webview` 的扩展。
- `native`：受信任编译扩展；需要自己的签名、权限、升级/撤销与 API 版本模型，晚于 WebView。P1 不执行，manifest 中出现该 mode 时禁用扩展并诊断。
- 在 P2 之前，Extension 的 core 边界（数据/资源/视图绑定/权限）保持稳定，避免为原生宿主重写扩展语义。

## 9. P1g 实现冻结（2026-12-19）

- **发现**：`platform.v1/extensions.list` 返回 `{extensions:[{extensionId,pluginId,name,version,mode,entry,resourceVersion,resourcePath,clientApi?,clientHostApi?,capabilities?}]}`。只包含已启用 active 外部插件、`clientExtension.mode` 为 `declarative|web` 且 `clientApi` 兼容平台客户端 API `1` 的扩展；不返回宿主路径/凭据。`extensionId` 即插件 `id`；`resourceVersion` 为 active 发布包 SHA-256；`resourcePath` 形如 `/extensions/<escaped-id>/<escaped-version>/<sha256>/<escaped-entry>`，由服务端校验 active/version/digest，不是任意可传 URL。
- **资源**：`GET/HEAD /extensions/<id>/<version>/<resourceVersion>/<client/...>` 仅从已启用 active 包 `client/` 读取普通文件（拒绝遍历/符号链接/目录/非 client 路径/过大；失败统一 404）。响应带独立 CSP：`default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; font-src 'none'; connect-src 'none'; media-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'`、`nosniff`、`no-referrer`、不可变长缓存；不套用 PWA 静态 CSP。资源为签名的静态内容，无需认证/Origin；不返回包外内容。
- **客户端 View**：`renderer:'extension'`、`capability:'extension.v1'`；`binding.instanceId` 稳定保存 `extensionId`（不是服务器实例 ID），`target` 可选保留。布局只持久化这些稳定 ID，不持久化可执行 URL/版本；更新/禁用/移除后旧 View 不自动切换。ExtensionRenderer 每 5s（可配置，0 关闭）重新读取发现结果；版本/entry/resourcePath 变化或扩展缺失时卸载内容并显示“扩展已更新或不可用，请重新打开视图”。
- **declarative v1 schema**（`entry` 指向 JSON；全部按不可信输入校验）：
  ```json
  {"schemaVersion":1,"title":"Echo","blocks":[
    {"type":"heading","text":"..."},
    {"type":"text","text":"..."},
    {"type":"list","items":["..."]},
    {"type":"table","columns":["A"],"rows":[["x"]]},
    {"type":"status","text":"...","tone":"info|error|warn"},
    {"type":"button","label":"复制","action":{"type":"copyText","text":"..."}}
  ]}
  ```
  限制：≤200 blocks；字符串 ≤8192；list ≤500 项；table ≤32 列/≤500 行且行宽一致；未知 block/action/tone 拒绝。DOM 全部 `textContent`，禁止 `innerHTML`/HTML/JS/动态脚本；仅 `copyText` effect，且需 `clientHostApi` 含 `clipboard.write`，否则按钮 disabled 并提示；通过客户端 HostAPI `clipboard.writeText` 执行。文档 `title` 可更新 View 标题。
- **web mode**：入口 HTML 必须为包内自包含静态文档（内联脚本/样式）；客户端 iframe 设置 `sandbox="allow-scripts"`（**禁止 allow-same-origin**、无 top-navigation/forms/popups）、`referrerpolicy="no-referrer"`、`src=resourcePath`；iframe CSP 由 `/extensions/` 响应头强制，禁止网络/外部脚本/外部导航。宿主与 iframe 仅通过 `postMessage` bridge：只接受 `source===iframe.contentWindow` 且形状 `{type:'platform.extension.copyText',text:string<=8192}`，并需要 `clientHostApi` 含 `clipboard.write`；忽略其他消息。P1 web 不向 iframe 注入设备密钥/长期 token/原始 WSS；采用受限 bridge（不强求短时 token，若后续引入必须 view/extension/audience 绑定且关闭即失效）。不兼容/缺少隔离 origin 时客户端仍可通过 sandbox opaque origin 执行，P2 WebView 另见 android-shell。
- **客户端 Host API 允许列表（P1g）**：目前仅冻结 `clipboard.write`（声明在 `clientExtension.hostApi`；未声明时不启用复制/忽略 web bridge 复制消息）。`clientExtension.permissions` 仍为声明展示，不承诺 OS/客户端隔离；后续扩展需先更新本清单与测试。
- **Shell**：发现列表在连接 ready/重连时刷新；有扩展时工具栏显示“扩展”，面板列出名称/ID/版本/mode，打开 View 不发送能力 create。服务端宣告 `platform.admin.v1` 时显示“管理”入口；Connections 失去该能力时隐藏并关闭远程管理页。P1 不向存量连接推送扩展变更事件；视图侧轮询/重连刷新见上。
- **管理页（P1g）**：PWA 远程 `platform.admin.v1` 管理页为全屏 overlay；仅可执行远程允许操作（状态/实例/工作区 label+scopes+enabled 更新/grants/插件安装更新启停移除回滚/操作轮询/只读设备列表），隐藏并说明本机专属操作。所有服务端字符串以 DOM/textContent 渲染；一键安装/更新后轮询 `plugins.operation`，显示阶段/失败码；远程管理默认仍由 `[admin] remote=false` 关闭，需 admin 设备。Android 一键安装/更新即通过此 PWA 管理页 + 现有 TWA/浏览器完成。本机 `platform console` 仍为独立临时回环页面。

## 10. 既有说明/边界
- `design/client/README.md`、`shell.md`、`pwa.md` 等 P0 文档中“P0 无 Extension”的现状说明：P1g 已通过本页、实现记录与客户端代码扩展，P0 行为保持不变。
- 插件管理/权限/审计的服务端约束见 [manager.md](../plugins/manager.md)；P2 原生壳的隔离与迁移见 [android-shell.md](android-shell.md)。
