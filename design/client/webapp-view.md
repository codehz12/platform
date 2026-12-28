# 客户端 Webapp View（Wave 3：DSH Web）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 3 设计冻结（2026-12-20）；尚未实现 |
| 日期 | 2026-12-20 |
| 范围 | PWA `webapp.v1` 客户端、`webapp` Renderer、应用入口、iframe/bootstrap 握手、错误/重连/关闭、CSP 与布局 |
| 相关文档 | [服务端 Web 应用](../server/webapps.md)、[Extension 宿主](extensions.md)、[Shell](shell.md)、[PWA 约束](pwa.md)、[客户端 Host API](host-api.md)、[Android 壳](android-shell.md)、[插件中心](plugin-center.md) |

本文定义 Wave 3 的客户端侧：PWA 如何发现并打开平台内置的 DSH Web 远程应用。它不复用 P1 `extension` Renderer，也不是原生 WebView；`webapp` 是独立 Renderer，绑定稳定的 appId。服务端协议/网关/DSH 适配器以 [server/webapps.md](../server/webapps.md) 为准。

## 1. 目标与非目标

**目标**
- 在已认证平台连接上，通过现有 WSS `webapp.v1` 发现和打开 DSH；PWA 只在独立 app origin 的 iframe 中显示它。
- 布局只持久化稳定 `appId`；origin、token、viewId、DSH cookie、HTML 不写入本地布局。
- 正确处理 bootstrap token（一次、短时、仅内存/消息/body）、连接重连、DSH 不可用/崩溃、view 关闭与能力消失。
- 保持 PWA 原 CSP 的 `script-src`/`connect-src` 严格性，只把配置的 `webapps.origin` 加入 `frame-src`。

**非目标（Wave 3 首切片）**
- code-server、外部 Web 应用插件、marketplace 安装 DSH、原生 Android WebView/Keystore。
- 多活动 DSH view / 多用户 DSH 会话；首切片一个设备/应用一个活动 view（见 server/webapps.md §6.2）。
- 从 PWA 直接访问 DSH API/WebSocket、注入设备密钥/长期 token/原始 WSS。
- 截图/README 元数据、自动更新、工作区级 DSH 文件隔离；同 UID 边界不因客户端 View 改变。

## 2. 能力与客户端 API

`webapp.v1` 是服务端保留 capability，不是插件能力；仅当 `welcome.capabilities` 包含它时显示应用入口。客户端不把 `webapp.v1` 放入 `requiredCapabilities`（P0/P1 服务端无此能力时仍能使用终端/文件）。

新增 `client/src/capabilities/webapp/client.ts`（通过 `CapabilityClients.webapp` 暴露）：

```ts
interface WebAppInfo {
  appId: string
  name: string
  pluginId: string
  state: 'ready' | 'unavailable'
  workspaceId?: string
}
class WebappClient {
  list(): Promise<{ apps: WebAppInfo[] }>
  open(appId: string): Promise<OpenResult>
  renew(viewId: string): Promise<OpenResult>
  close(viewId: string): Promise<{ closed: boolean }>
}
interface OpenResult {
  viewId: string
  appId: string
  origin: string
  bootstrapPath: string
  appPath: string
  audience: string
  token: string
  expiresAtMs: number
}
```

- 客户端校验：`appId`/`viewId` 非空；`origin`/`audience` 为 `https://` 源、无 path/query/fragment/userinfo；`bootstrapPath`/`appPath` 为以 `/` 开头的同源绝对路径且不得含 `//`、反斜杠/控制字符；`token` 非空且仅保存在内存；`expiresAtMs` 为有限数字；`state` 仅 `ready|unavailable`。畸形响应 → `client.protocol_error`；服务端错误原样传播（`webapp.unavailable` 等）。
- 主要错误码：`webapp.app_not_found`、`webapp.unavailable`、`webapp.invalid_request`、`webapp.view_not_found`；认证/连接错误沿用现有 client 错误映射。客户端 UI 必须显示可读错误，不显示 token/cookie。

## 3. 布局与 Renderer

- 新增 Renderer id `webapp`，Renderer capability `webapp.v1`；layout schema 接受 `renderer:"webapp"` 与 `binding.capability:"webapp.v1"`。
- **绑定**：`binding.instanceId` 是稳定 `appId`（首切片固定 `dsh`）；`target`/`workspaceId` 不使用。布局绝不存 `origin`、`bootstrapPath`、`appPath`、`viewId`、`token`、DSH cookie 或 HTML。
- 新建 `client/src/renderers/webapp/{renderer.ts,index.ts}`。`mount` 时：
  1. 调用 `webapp.v1/list`；没有匹配 app 或 `state!=='ready'` → 显示 `.webapp-error`（“应用不可用”），不创建 iframe。
  2. 调用 `webapp.v1/open {appId}`，得到 `viewId`/`origin`/`bootstrapPath`/`appPath`/`token`。
  3. 校验 open 结果（§2）；创建 iframe，`src = origin + bootstrapPath`，将 iframe 放进视图容器；等待 bootstrap ready 后完成握手。
- Document/renderer 负责在 view 关闭/unmount 时调用 `close(viewId)`（best effort）并撤销 iframe/监听/计时器；关闭 View 不停止 DSH 进程/server app（DSH 是平台级服务），只关闭网关会话与本地视图。
- 同一连接侧不自动创建/停止服务端实例；Renderer 只做 `list/open/renew/close`。

## 4. 入口与 Shell UI

- 工具栏按钮：`button[data-action="webapps"]`，文本“应用”（可在按钮 title/aria 中说明 DSH）；首页快捷动作：`button[data-action="empty-webapps"]`，文本“应用”。
- 两者默认 `hidden`；仅 `connection.capabilities?.includes('webapp.v1') === true` 时显示。能力消失/连接非 ready 时隐藏入口；已打开的 webapp View 按 §6 处理，不继续执行旧 iframe。
- 点击入口后读取 `webapp.v1/list`，显示应用 chooser（简单列表即可；首切片只有一个 `dsh`）。chooser 每行显示 `name`/`state`；`ready` 行可“打开视图”，`unavailable` 行不可打开并显示原因提示。列表刷新与重新握手由 Shell 在 ready 时触发。
- 打开应用只创建本地 View：

```ts
const view = shell.createViewDefinition('webapp', appId, {
  title: app.name || 'DSH',
  capability: 'webapp.v1',
})
await shell.openCreatedView(view, { kind: 'new-tab' }, '打开应用失败')
```

- 不自动创建服务端实例（`webapp.v1/open` 是 Renderer mount 的服务端会话动作，不是能力 create）。用户可关闭 View；布局保留稳定 appId，下次打开重新 resolve/list/open。
- 与“插件中心/管理/扩展”区分：插件中心管理已安装插件，扩展是启用插件的静态 UI，本入口是平台内置/受信任远程 Web 应用。首切片 `webapps.enabled` 才显示。

## 5. Bootstrap 握手与 iframe 隔离

- iframe 必须指向配置的独立 app origin（由 `open` 返回；PWA 不自行拼接/接受用户 URL）：
  - `sandbox`：首切片为 `allow-scripts allow-same-origin allow-forms allow-downloads`；**不**授予 `allow-top-navigation`、`allow-popups`、`allow-modals`、`allow-pointer-lock` 等。应用 origin 与 PWA origin 不同，`allow-same-origin` 只为让 DSH 使用自身 origin 的 Cookie/localStorage，不授予 PWA 源权限。
  - `allow`：如确有需要，仅按最小功能授权；首切片不默认给剪贴板/摄像头/麦克风/文件系统等。`allowfullscreen` 是否开放待移动端验证，首切片默认不授予。
  - `referrerpolicy="no-referrer"`；`title` 使用应用名；不传 `srcdoc`、不通过 URL query/fragment 传 token。
- 握手流程（消息类型固定）：
  1. PWA 设置 `message` 监听器（或在 iframe load 前建立），校验 `event.origin===origin` 与 `event.source===iframe.contentWindow`。
  2. bootstrap 页（平台所有，应用 origin）加载后向父窗口发送 `{type:'platform.webapp.ready'}`（targetOrigin 为 PWA origin）。
  3. PWA 收到 ready 后，以 `targetOrigin=origin` 发送 `{type:'platform.webapp.token', token}`；只发送一次；token 不写 DOM/日志/存储。
  4. bootstrap 页只接受来自 `event.origin===<pwa origin>`、`event.source===window.parent` 的 token 消息；POST 到同源 `/__platform/session`（body `{token}`），成功后 `location.replace(appPath)`；失败显示通用错误并丢弃 token。
  5. PWA 监听 `message`/`load` 超时（约 10–15s）；若未收到 ready、未成功引导或 origin 不符，显示可见错误并移除/停用 iframe；绝不继续使用旧 iframe 页面作为成功结果。
- 任何其他 `postMessage` 类型忽略；PWA 不向 iframe 传设备私钥、长期 token、WSS/Connection 对象；iframe 不获得平台 WSS 地址/凭据。DSH 自身 API/WS 由 iframe 在应用 origin 内处理，平台不解析其业务 payload。
- PWA 静态 CSP：仅通过 `httpapi.Options.FrameSources` 把配置的 `webapps.origin` 加入 `frame-src`；`script-src`/`connect-src`/`worker-src`/`default-src` 等保持 P1 值。应用 origin 的 bootstrap CSP/响应 `frame-ancestors` 由服务端提供；客户端不得用 `X-Frame-Options`/放宽 CSP 解决嵌入问题。

## 6. 生命周期、重连与错误

- **连接断开**：Renderer 的 `ctx.connection` 状态非 ready 时，显示连接中/断开覆盖层并暂停新请求；不把旧 iframe 的旧页面当成功继续展示（首切片可保留 iframe 但置灰；实现期以不可交互覆盖层为准）。恢复 ready 后重新 `list`：
  - app ready 且本地仍持有 `viewId`：尝试 `renew(viewId)`；成功则用新 token 重新 bootstrap（重新加载 bootstrap 页/重新握手），失败（`webapp.view_not_found`/过期/服务端重启）则 `open(appId)` 创建新 view 并替换；旧的 iframe 必须先失效/移除。
  - app `unavailable`/list 不含 app：显示“应用不可用/DSH 未就绪”，移除或停用 iframe；不伪装旧内容可用。
  - 连接不可用/认证失败：沿用 PWA 重连/配对 UI，不调用应用 origin 直达 DSH。
- **DSH 重启/崩溃**：即使 iframe 旧页面还渲染，服务端 `open/renew/list` 会返回 unavailable；Renderer 在重连/状态检查时显示错误并撤销旧 iframe；不静默重载到新 DSH（首切片 DSH 不自动重启，恢复需重启 platformd）。
- **关闭/卸载**：Renderer unmount/View 关闭时先移除 iframe/消息监听/计时器，并 best effort `webapp.v1/close(viewId)`；调用失败不阻塞关闭；服务端按 TTL/restart 清理。DSH 进程不因 View 关闭而停止。
- **bootstrap token 过期**：`open` 后 15 分钟内未完成 bootstrap，或 renew 旧 token 已失效 → 显示错误，可重新打开；不重放旧 token。
- 错误状态使用 `.webapp-error`/状态 banner 文本（由 Shell view state 或 Renderer 渲染）；错误文本不含 token/cookie/上游地址/宿主路径。入口/列表不可用或 `webapp.v1` 不足时隐藏入口，不尝试同源 iframe。

## 7. 客户端 Host API 与安全边界

- 首切片 `webapp` View 不新增扩展 Host API；不向 iframe 暴露 `HostAPI`、PWA IndexedDB、设备密钥、WSS/Connection、剪贴板/文件系统等。iframe 的页面能力由其自身 origin 的浏览器 API 决定；平台不授予跨源特权。
- DSH 页面/脚本由受信任首方提供；平台不解析 DSH DOM/业务 payload，也不写 DSH 页面内容。bootstrap 页无外部资源；不把 DSH 的 HTML/错误文本插入 PWA DOM。
- 应用 origin 是独立 origin（同主机不同端口）：PWA `localStorage`/IndexedDB/设备密钥不可被 DSH 读取；DSH cookie 只在其 origin，且实际 DSH cookie 由服务端网关持有；浏览器只持 gateway 会话 cookie（HttpOnly/Secure/SameSite=Strict）。
- 首切片不解决 DSH 在同 UID 服务端的文件/进程权限；客户端隔离不等于服务端隔离（见 [server/webapps.md](../server/webapps.md) §9）。

## 8. 测试与验收

- **单元/组件**：`WebappClient` 响应校验/错误；layout 接受 `webapp`/`webapp.v1` 且只存 appId；Renderer 只在 list ready 后 open、origin/路径校验、ready→token 握手、错误/超时/取消、关闭 close、重连 renew/open/unavailable、不发 token 到错误 origin/source、无 token 写入 DOM/布局/console。
- **浏览器/集成**：bootstrap 页与 PWA 的 postMessage 流程；iframe sandbox 属性/allow 列表；`frame-src` 只新增 app origin；PWA 原 CSP 回归；两个 TLS 反代端口（18443/18444）下真实 DSH 页面、HTTP/WS、DSH cookie 服务端化、无 token 泄漏；DSH 崩溃/重启/关闭后显式错误，无 stale iframe。
- **E2E**：operator 与 admin 的“应用/DSH”入口；打开 DSH、页面可见；关闭 View 调 close；DSH 关闭/重启后入口/视图错误；PWA 现有 12 项 E2E 不回退。
- **不在本客户端切片验证**：code-server、原生 WebView、marketplace、多 webapp 并发、DSH 移动端全矩阵、远程桌面。

## 9. 开放问题（客户端）

1. iframe `allowfullscreen`、剪贴板/文件选择/下载/弹窗等移动端实际需求与最小 `sandbox`/`allow` 集合（首切片默认最小）。
2. 多标签/多 View 同一应用 origin cookie 的会话语义（当前首切片一设备/应用一个活动 view）。
3. 连接断开时保留/移除 iframe 的 UX（必须避免把旧页面当成功）；是否提供“重新打开”快捷按钮。
4. PWA 状态提示与 DSH 自身错误页面的分工；DSH 登录/会话过期的可见诊断。
5. 未来原生 WebView 的 CookieManager/隔离存储/Keystore 与 PWA 共享语义。
