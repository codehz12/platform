# Browser 插件（受管内置 `platform-browser` + `browser.v1`）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 7 首片已实现并线上验证（2026-12-21）；Wave 8 增加每 view 动态视口 `resize`（2026-12-25） |
| 范围 | 单 view 单 headless Chromium 会话；每 view 动态视口（resize）；截图/点击/文本/按键/滚动/历史/刷新/关闭；不做完整视频流/下载上传/v1 多标签 |
| 相关 | [owner-mode](owner-mode.md)、[plugins/manager](../plugins/manager.md)、[client/browser-view](../client/browser-view.md)、[dshremote](dshremote-protocol.md)、[code-server](code-server.md) |

## 1. 架构

```text
platformd pluginhost
  └─ platform-browser（managed builtin, capability browser.v1）
       └─ 每个 PWA browser View（按 viewId 键控）一个 headless Chromium 进程
            └─ 独立 profile 目录（持久化 cookie/缓存）
                 └─ CDP（仅回环，page WebSocket）
PWA browser Renderer → browser.v1 请求（connection 自动带 viewId）
```

- 插件注册/启停与其他受管内置一致（`[browser] enabled` 本地总闸 + plugin-store managed state）；`browser.v1` 健康时出现在 welcome。
- 配置：

```toml
[browser]
enabled = true
command = "/absolute/no-space/path/to/chrome"
```

- `platformd` 向插件传 `--command=<browser.command>` 与 `--profile-dir=<stateDir>/browser/profiles`；插件数据目录由 pluginhost 提供。
- 每个 view 启动一个 headless Chromium（`--headless=new --remote-debugging-port=0 --user-data-dir=<profile>/<hash(viewId)> --window-size=412,732 --no-first-run --no-default-browser-check --disable-gpu --no-sandbox`），连接 page CDP；插件退出/崩溃时按进程组/Pdeathsig 结束全部子进程。
- 每个 view 独立保存当前 CSS 视口 `width/height`（默认 `412x732`）。连接后以 `Emulation.setDeviceMetricsOverride` 应用该 view 的当前视口（`deviceScaleFactor:1`、`mobile:false`）；`resize` 原地更新该值，后续操作全部使用它。关闭/空闲清理后新会话恢复默认 `412x732`。
- profile 按 viewId 哈希隔离并持久化（0600/0700）；关闭浏览器不删除 profile；不把路径/URL/页面内容写日志。

## 2. `browser.v1` 协议

所有请求由 kernel 原样转发插件，`viewId` 是会话键；`instanceId` 为空。Capability 仅在插件健康时可用。

### 操作

| op | params | 返回 |
|---|---|---|
| `open` | `{url?: string}` | snapshot；url 省略为 about:blank；url 仅 http/https |
| `navigate` | `{url: string}` | snapshot；仅 http/https |
| `snapshot` | `{}` | snapshot；无会话则打开 about:blank；使用该 view 当前视口 |
| `resize` | `{width:integer,height:integer}` | snapshot；整数 JSON number，`width` 240..1024、`height` 240..1600；无会话则先创建；应用当前 view 视口并返回 resize 后的快照（含 JPEG Payload，同 snapshot） |
| `click` | `{x:number,y:number}` | snapshot；CSS 像素，必须在当前 view 视口内 |
| `type` | `{text:string}` | snapshot；`Input.insertText`，≤4096 字符 |
| `key` | `{key:string}` | snapshot；允许 Enter/Backspace/Tab/Escape/ArrowUp/Down/Left/Right/Home/End |
| `scroll` | `{dy:number}` | snapshot；-2000..2000，mouseWheel |
| `back` / `forward` / `reload` | `{}` | snapshot |
| `close` | `{}` | `{closed:true}`，结束该 view 的浏览器进程，可幂等 |

### CDP WebSocket 读上限

- CDP client 在 `newCDPClient` 中调用 `SetReadLimit(2 MiB)`。`github.com/coder/websocket` 默认单消息 32 KiB；`Page.captureScreenshot` 响应的 base64 JPEG（60 KiB payload ≈ 80 KiB JSON）或较大 CDP 事件超过 32 KiB 时，read loop 会以 `read limited at 32769 bytes` 退出，连接关闭后表现为 `browser.not_ready` / 页面加载失败。
- 回归测试 `TestCDPReadsLargeScreenshotSizedResponse` 用 100 KB 响应防止回退；真实 Chromium 外部站点探针（example/baidu/bilibili/zhihu/taobao）通过。

### resize / 视口

- `resize` 的 `width`/`height` 必须是整数 JSON number（`requiredNumberParam` 可接受 `390`、`390.0`、`json.Number`）；小数、缺失、非数字、NaN/Infinity 或越界均返回 `browser.invalid_request`。
- 与 `snapshot`/`open` 一样，无会话时先创建该 view 的浏览器；成功后更新每 view 视口并立即返回当前页面在新视口下的 snapshot（`result` + JPEG `Payload`）。
- 视口是 view 级状态：`snapshot/click/type/key/scroll/back/forward/reload` 全部使用当前 `width/height`；点击边界、滚动事件中心、元素提取/裁剪和 snapshot 元数据 `width/height` 都取当前值。`close` 或空闲清理后，新会话回到默认 `412x732`。
- CDP 覆盖参数为 `{width, height, deviceScaleFactor:1, mobile:false}`。真实 Chromium 验证 `mobile:true` 会让没有 `viewport meta` 的页面使用 980px 布局视口并缩放到设备宽度，导致元素抽取报告视口外元素（被夹成 0 宽）且坐标与截图像素/输入不一致；因此采用 `mobile:false`，保证截图、元素坐标和输入一致。
- `Page.captureScreenshot` 使用 `captureBeyondViewport:false`、`fromSurface:true`；截图自然尺寸等于当前 view 视口。

### snapshot

- `result`（JSON，≤64KiB 头限制）：
  ```json
  {"url":"https://...","title":"...","width":412,"height":732,
   "elements":[{"id":1,"tag":"button","role":"button","name":"登录","x":10,"y":20,"width":80,"height":30}],
   "elementsTruncated":false}
  ```
  `width/height` 是该 view 当前视口，必须等于 JPEG 的自然尺寸；`elements` 只返回可见、可点击/可输入的候选（a/button/input/textarea/select/contenteditable/[role=button|link]），最多 80；`name` 取 aria-label/placeholder/文本/name/id，**不读取 input 的 value**；坐标与截图同坐标系，按当前视口裁剪。
- 截图 JPEG 放在 plugin `Result.Payload`（客户端 `outcome.payload`），不是 JSON/base64；总 payload 必须 ≤ 60 KiB（协议 MaxPayload 64KiB）。首次 `Page.captureScreenshot` 用 quality=55；超限时仅降低 quality（55→40→25→15→8→4→2）同尺寸重编码、不缩小尺寸，保证 `result.width/height` 始终等于 JPEG 自然尺寸和当前 view 视口；仍超限返回 `browser.snapshot_too_large`。

### 错误

`browser.invalid_request`、`browser.invalid_url`（仅 http/https）、`browser.launch_failed`、`browser.navigation_failed`、`browser.unsupported_key`、`browser.timeout`、`browser.snapshot_too_large`、`browser.not_ready`。错误消息不得含 profile 路径或认证秘密。

## 3. 交互与安全边界

- 浏览器只运行在服务端；客户端收到压缩截图和语义元素，不传视频流；截图每步一次。
- 这是 owner 级可操作工具：所有已配对设备可访问 `browser.v1`；不提供匿名/未认证访问。
- 首片允许任意 http/https URL（包括 tailnet/localhost），**不做 SSRF 防护**；`file://`/`javascript:`/`data:`/`chrome://` 等 scheme 拒绝。需要限制时后续增加站点 allowlist。
- 仍是同 UID、无 OS 沙箱；浏览器页面内容视为不可信，不把 DOM/HTML 直接插入 PWA，不使用 innerHTML。
- CDP 端口仅绑定 127.0.0.1 且由 `--remote-debugging-port=0` 分配；不暴露到网络。日志不记录 URL/标题/截图/表单内容。
- 不做：多标签页、下载/上传、摄像头/麦克风、代理配置、浏览器扩展、密码管理、验证码处理、视频流；这些后续按需扩展。

## 4. 测试

- 单元：URL scheme 校验、key 白名单、元素提取/结果解析、截图上限/编码；`resize` 参数/边界校验、每 view 视口存储与 CDP 覆盖参数（宽高/scale/mobile）、按当前视口裁剪元素；可选真实 Chromium 集成测试。
- 真实 Chromium 集成（`PLATFORM_BROWSER_CHROME`）：默认 `412x732` 打开页面并 snapshot/click/type/scroll/历史/刷新/关闭；`resize 390x500` 后 JPEG 自然尺寸与元数据均为 `390x500`，元素按新视口裁剪，click/scroll 仍可用；放大后新暴露的元素坐标正确且可点击；验证最小/最大视口与无残留进程。
