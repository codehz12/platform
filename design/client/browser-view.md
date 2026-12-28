# PWA 语义浏览器视图（browser.v1）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 7 首片已实现并线上验证（2026-12-21）；Wave 8 移动端 HCI 改版已实现（2026-12-25）；Renderer id `browser` |
| 范围 | 单 View 复用；单行紧凑 chrome + 全屏截图 + 手势/滚轮 + 可选元素抽屉与输入 composer；动态视口 resize；不新增布局持久化语义 |
| 相关 | [server/browser.md](../server/browser.md)、[shell.md](shell.md)、[dshremote-view.md](dshremote-view.md)、[webapp-view.md](webapp-view.md) |

## 1. 入口与门控

- 工具栏与首页新增“浏览器”入口（`[data-action="browser"]` / `[data-action="empty-browser"]`），仅在连接 ready 且 welcome capabilities 包含 `browser.v1` 时显示。
- 点击后复用已有 `renderer === 'browser'` View 并聚焦；没有则创建：
  ```ts
  { renderer: 'browser', binding: { capability: 'browser.v1', instanceId: 'browser' }, title: '浏览器' }
  ```
- 不新增全局视图类型以外的服务端布局；不持久化 URL/页面内容/截图/视口尺寸。重载后恢复空浏览器视图，重新 `resize`。
- 关闭 Tab 卸载 Renderer 并尽力发送 `close`；切 Tab/隐藏不卸载（保持现有稳定 View layer 行为），浏览器会话保留。

## 2. 视图交互（Wave 8 移动端 HCI）

### 2.1 紧凑单行 chrome 与菜单

- 顶部只保留一行：后退、前进、刷新（图标按钮，带 `aria-label`）、URL 输入（`.browser-url-input`，`data-role="browser-url"`）、前往（`data-action="browser-go"`）、菜单（`data-action="browser-menu"`）。
- 不再常驻渲染滚动按钮（`browser-scroll-up` / `browser-scroll-down`）、文本/键盘行（`.browser-input-row`）或元素面板；这些按需出现。
- 菜单：`browser-menu` 切换 `.browser-menu` 弹出层，包含 `data-action="browser-toggle-elements"` 与 `data-action="browser-toggle-keyboard"`；选择动作、点击外部或页面操作后关闭。菜单按钮的 `aria-expanded` 同步更新。

### 2.2 截图与动态视口

- `<img class="browser-screenshot">` 以同源 Blob URL 显示 JPEG 截图（PWA CSP `img-src` 允许 `blob:`；新截图替换并 revoke 旧 URL），不使用 `innerHTML`。
- `.browser-screen` 不内滚（`overflow: hidden`），截图宽高 100% 且 `object-fit: fill` 填满整个屏幕区域；点击/滑动坐标按截图实际显示矩形映射。
- mount 并布局后测量 `.browser-screen` 内容尺寸：优先 `getBoundingClientRect()`，回退 `clientWidth/clientHeight`，jsdom（均无尺寸）回退 412×732；四舍五入后 clamp 到客户端 resize 边界（宽 240..1024、高 240..1600）。
- 初始加载发送 `resize{width,height}`（不是 `open`）。`ResizeObserver` 与 window `resize` 均触发约 120ms 去抖检查；当前测量尺寸与最近 snapshot 的宽或高相差任一 ≥8px，且连接 ready 时发送 `resize` 并更新截图；忙碌时挂起，当前操作结束后补发；未连接或正在重连时不发送。
- 重新连接 ready 时：没有 snapshot 或尺寸变化 ≥8px 发送 `resize`，否则发送 `snapshot`（避免把已有会话导航回 about:blank）。
- 输入 composer 打开时位于 flex 流底部，截图区域随之缩小；`ResizeObserver` 再按新尺寸发送 resize，隐藏时不会常驻占高。

### 2.3 直接操作

- 点击/轻触截图或 `.browser-screen`：按显示矩形映射到 `snapshot.width/height`（clamp 到 `0..width-1` / `0..height-1`），发送 `click{x,y}`；忙碌或未就绪时忽略。
- 轻触命中可编辑元素（`tag` 为 `input`/`textarea`/`select`，或 `role` 为 `textbox`/`searchbox`/`combobox`/`spinbutton`）时自动打开输入 composer。
- 垂直滑动：向上滑发送正 `scroll`（页面向下滚），向下滑发送负 `scroll`（页面向上滚）；滑距四舍五入并 clamp 到 ±2000；阈值 16px。`touchmove`/指针移动调用 `preventDefault()` 且 CSS `touch-action: none` 阻止原生滚动。
- 水平滑动：左滑发送 `forward`，右滑发送 `back`（与内容移动方向一致）；触摸/指针滑动后抑制合成的 click，避免滑动被当作点击。
- 同时支持 touch 与 pointer 手势；touch 与 pointer 不会重复触发。
- 桌面 wheel：去抖约 120ms 聚合 `deltaY`（CSS 像素），clamp 到 ±2000 后发送一次 `scroll`；不触发原生滚动。
- 不再提供滚动按钮；所有操作都经过 `canOperate()`（mounted、ready、非 busy）运行时守卫。

### 2.4 元素抽屉（可选无障碍模式）

- `.browser-elements-panel` 默认 `hidden`，由菜单 `browser-toggle-elements` 打开/关闭，`browser-elements-close` 关闭；绝对定位于根容器底部（composer 打开时位于其上方），最大高度约 45%，带内部滚动。
- 仍最多展示前 30 个 `[role] name` 按钮（`.browser-element`）；点击发送元素中心坐标 `click`。元素名只用 `textContent` 显示。
- 元素为可编辑类型时，点击后自动打开 composer。列表与截断 hint 保持原有语义。

### 2.5 输入 composer

- `.browser-composer` 默认 `hidden`，由可编辑元素点击/轻触或菜单 `browser-toggle-keyboard` 打开；打开后聚焦 `.browser-text-input`（`data-role="browser-text"`）。
- 包含：文本输入、发送（`data-action="browser-type"`）、Enter/退格/Tab/Esc 按键（`browser-key-enter` / `browser-key-backspace` / `browser-key-tab` / `browser-key-escape`）、关闭（`data-action="browser-composer-close"`）。
- 输入文本由服务端 `type` 发送（≤4096）；成功后清空输入，失败保留；空文本不发送。`browser-key-*` 发送对应 `key`。
- URL 与 composer 输入框的 `keydown` 阻止冒泡：Enter 在 URL 中导航、在 composer 中发送文本；Escape 关闭菜单/元素抽屉/composer 等本地浮层，不触发全局 Shell 快捷键。全局 Shell 不因在输入框打字而触发操作。

### 2.6 状态、错误与连接提示

- 状态行保留 URL/标题/loading/错误/元素截断提示；连接断开显示 `.browser-connection` 可重试提示，保留最后截图但以 `data-stale="true"` 标记，不假装最新。
- 所有服务端字符串用 `textContent`；不把 HTML/URL 注入 DOM；错误码映射为可读中文。
- 不自动轮询/不自动刷新；操作完成/手动刷新时更新一次。

## 3. 数据流

```text
mount →（连接 ready）测量 .browser-screen → resize{width,height}
  → BrowserClient 解析 result + outcome.payload(JPEG)
  → 渲染截图/URL/标题/元素
点击/滑动/滚轮 → click / scroll / back / forward
输入 → type / key
工具栏 → navigate{url} / reload / back / forward
ResizeObserver/window resize（120ms 去抖，≥8px）→ resize{width,height}
重连 ready → 尺寸未变 snapshot{}；尺寸变化或无 snapshot → resize{width,height}
unmount → close{}（best-effort，不阻塞卸载）
```

- 请求通过 `RendererContext.request` 发送，ViewHost 自动注入 viewId；`BrowserClient` 只使用该 request 接口（测试可注入 fake）。
- `BrowserClient.resize(width,height)`：发送 op `resize`，参数 `{width,height}`；客户端只接受整数宽 240..1024、高 240..1600，非法值在请求前以 `client.protocol_error` 拒绝。返回与其它 snapshot 操作共用同一严格解析器（元数据 + JPEG payload）；`BrowserSnapshot.width/height` 表示当前视口，后续 `click` 坐标按最近 snapshot 的视口边界校验。
- 现有 `open` / `navigate` / `snapshot` / `click` / `type` / `key` / `scroll` / `back` / `forward` / `reload` / `close` 操作语义不变。
- 截图为非空 JPEG 且 ≤60KiB（协议负载上限）；未知字段报 `client.protocol_error`；不信任服务端镜像。

## 4. 测试

- capability client：元数据与二进制 payload 解包、错误/协议错误；`resize` 参数校验（整数边界/非法尺寸不发送）、与其它 snapshot 共用的解析、动态视口下的 click 坐标边界。
- renderer：初始 `resize`（回退 412×732、测量、clamp）；ResizeObserver/window resize 去抖、8px 阈值、断开不 resize、重连 snapshot/resize；直接点击映射与 Blob URL 替换/revoke；touch/pointer 垂直滑动（方向/clamp/防原生滚动/抑制 click）与水平滑动（左 forward、右 back）；wheel 去抖/聚合/clamp；可编辑元素自动打开 composer、手动键盘切换、发送文本/按键、清空与焦点、输入键盘事件不外泄；菜单开关/外部关闭；元素抽屉默认隐藏/开关/关闭/点击可编辑元素；busy/未就绪守卫；错误显示与陈旧标记；不产生 HTML 注入；unmount close、监听器与 ResizeObserver 清理。
- Shell：capability 门控、复用已有视图、无能力不显示；保留现有 E2E 回归。
