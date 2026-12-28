# 文件视图“网页下载”面板（WebTask 首片）

| 项目 | 内容 |
|---|---|
| 状态 | 客户端已实现（2026-12-25）；服务端 `webtask.v1` 见 [server/webtask.md](../server/webtask.md) |
| 范围 | 文件视图工具栏入口：输入 URL → 服务器 probe → 可直连则下载到当前目录；否则提示客户端浏览器交接 |
| 相关 | [server/webtask.md](../server/webtask.md)、[files Renderer](renderers/files.md)、[pwa.md](pwa.md) |

## 1. 入口与可见性

- 仅当连接 welcome capabilities 包含 `webtask.v1` 时，文件视图工具栏显示“网页下载”（`data-action="web-download"`）；能力列表缺失（旧服务端/旧测试 double）或未包含该能力时按钮隐藏，即使派发点击也不会打开面板。
- 能力传播：`RendererConnection.capabilities` 是可选的只读 welcome 快照；`ConnectionView` 从连接转发，`ViewHost` 注入 `RendererContext`。Renderer 不接触 socket/token/request 之外的连接状态。
- 按钮和现有工具栏按钮一样受连接状态约束（未 ready 时 disabled），位于“上传”之后。
- 点击打开文件视图内联面板（不写布局，不新增 View，不调用 `setViewTarget`）：
  - 面板 `.webtask-panel`（初始 `hidden`，`data-role="webtask-panel"`）；
  - URL 输入框 `.webtask-input` + `data-role="webtask-url"`（http/https）；
  - 文件名输入框 `.webtask-input` + `data-role="webtask-name"`（可留空，probe direct 成功后回填）；
  - 检测按钮 `data-action="webtask-probe"`；
  - 下载按钮 `data-action="webtask-download"`（probe direct 后启用）；
  - 关闭按钮 `data-action="webtask-close"`；
  - 状态 `.webtask-status`、探测结果 `.webtask-result`、无法直连提示 `.webtask-hint`、进度 `.webtask-progress`、错误 `.webtask-error`。
- 所有动态文本只用 `textContent`/`value`，不拼 HTML；错误和提示不写入 `innerHTML`。

## 2. 流程（实现）

```text
打开面板：清空 URL/文件名/结果/错误，URL 聚焦；不写入布局或本地持久化
输入 URL → 检测（仅本地校验 http/https）
  → webtask.v1/probe {url}
  → direct=true：显示“可直接下载：是”、reason、status、contentType、filename（size>0 时显示大小）
                文件名输入为空才回填 filename；启用下载
  → direct=false：显示“可直接下载：否”及映射后的原因；
                  .webtask-hint = “服务器无法直接下载，请用客户端浏览器打开并下载后上传到工作区。”
                  禁用下载，不回填文件名
修改 URL：作废本次 probe 结果/提示/进度，禁用下载；迟到的 probe 响应按序号丢弃
点击下载：校验文件名/工作区/路径 → webtask.v1/download {url, workspaceId, path}
  → 得到 jobId；默认每 500ms 轮询 webtask.v1/status {jobId}（仅面板仍打开且任务未结束）
  → running：更新 “进度：已下载 / 总大小（百分比）”；total 未知时只显示已下载字节
  → succeeded：停止轮询；显示“已下载到工作区：<当前目录/文件名>”；刷新当前目录 `fs.v1/list`
  → failed：停止轮询；显示可读错误（`webtask.exists` 时提示修改文件名）；重新启用输入/检测/下载以便重试
  → canceled：停止轮询；显示“下载已取消/webtask.canceled”；重新启用控件以便重试
关闭面板：停止计时器、作废在途 probe/download/status 响应、隐藏面板；进行中的下载继续在服务端运行，可在管理 → 任务查看/取消
卸载视图：同关闭面板；在途启动的 download 响应晚到也不再自动取消 jobId；任务由管理页显式取消
```

- `WorkspaceId` 来自当前文件 View 的 `ViewBinding.workspaceId`；目标路径 = 当前工作区相对目录 + 校验后的单段文件名，不读取/显示 `hostRoot`。成功提示只使用本地计算的工作区相对路径，不展示 `status.path`。
- 文件名（trim 后）必须非空，且不能包含 `/`、`\`、NUL，不能是 `.`/`..`，不能是盘符绝对路径；不合法时不发下载请求并聚焦文件名输入框。
- 已存在同名文件：`webtask.exists`（download 抛错或 status failed 的 `error`）显示“目标文件已存在，请修改文件名后重试。”，保留面板和探测结果；首片不自动覆盖、不自动改名。
- 工作区未绑定、URL 非法、未先 probe/URL 已变、probe 非 direct 时均在本地拒绝下载并显示错误，不发 `download`。
- probe reason 支持裸值（`auth_required`、`html_page`、`private`/`private_address`、`network`、`timeout`、`unsupported_url`、`too_large`、`not_found`、`not_direct` 等）和 `webtask.*` 前缀；未知 reason 原样显示为纯文本。请求失败的错误码通过 `WEBTASK_ERROR_LABELS` 映射为中文，并保留 code 与 message。
- status 请求本身连续失败 3 次后停止轮询并显示错误，但仍保留活跃 job 记录，关闭面板后任务继续，可在管理页取消；不会自动刷新列表。
- 下载成功后“下载”按钮保持禁用，直到用户重新检测，避免对同一目标自动重复提交；URL/检测按钮重新可用。
- 面板状态（URL、文件名、probe 结果、jobId、轮询计时器）只是 View 本地内存，不写布局/偏好存储、不记录日志。窗口刷新后不恢复。

## 3. 实现位置

- 能力客户端：`client/src/capabilities/webtask/client.ts`（`WEBTASK_CAPABILITY`、`WebtaskClient`、严格结果解析、`describeWebtaskError`、`describeWebtaskFailure`、`formatWebtaskReason`、`isWebtaskHttpUrl`、`isWebtaskActiveState`、错误/原因标签）；`client/src/capabilities/index.ts` 导出。
- 能力传播：`client/src/renderers/types.ts` 的 `RendererConnection.capabilities?: readonly string[]`；`client/src/app/view-host/connection-view.ts` 转发。
- 文件视图：`client/src/renderers/files/renderer.ts` 的 webtask 面板、probe/download/status/cancel 流程与清理；`FilesRendererOptions.webtaskPollIntervalMs` 仅用于测试注入轮询间隔（默认 500ms）。
- 测试：`client/tests/unit/webtask-client.test.ts`、`client/tests/unit/files-renderer-webtask.test.ts`、`client/tests/unit/view-host.test.ts`（能力传播）、`client/tests/unit/support/files-fakes.ts`（harness 选项）。

## 4. 测试

- capability client：probe/download/status/cancel 的参数信封；必填字段/类型/非负数字/状态枚举/已知字段/`jobId` 回显的严格解析；畸形结果为 `client.protocol_error`；本地参数校验不发请求；错误码与 reason 映射。
- FileRenderer：无/有 `webtask.v1` 的按钮显隐与点击门控；面板开合且不写 target；probe direct 结果展示、空文件名回填、已有文件名不覆盖、启用下载；direct=false 回退提示与禁用；probe 失败错误映射；URL 修改使 probe 失效；下载参数（workspaceId + 当前目录/文件名）、进度轮询、成功刷新列表；`webtask.exists` 改名重试；failed/canceled 显示与停止轮询；文件名非法/未绑定工作区拒绝；关闭与卸载只停止轮询、不取消后台任务；显式取消按钮、取消失败与终态控件有测试。
- ViewHost：welcome capabilities 作为只读快照传入 RendererContext，且不影响旧连接（无 capabilities）的可用性。
- 端到端/线上（不在本客户端单测范围）：公开直链下载到当前目录；需登录页面 probe=false 不启动下载。

## 5. 首片边界

- 面板关闭/页面刷新后不恢复本地面板状态；服务端 `webtask.v1/list` 与管理 → 任务页展示最近任务（内存 TTL 1h，跨 platformd 重启不持久化）。
- 运行态面板提供“取消下载”按钮；关闭面板/卸载只 detach，不取消后台任务。
- 不自动覆盖已有文件，不提供覆盖确认；`webtask.exists` 只提示改名。
- 不把 URL/内容写日志，不保存 URL；不解析或预览下载内容。
- 真实服务端探测/下载、客户端浏览器交接后的上传流程仍由各自设计实现；本文件只描述 PWA 文件视图面板。
