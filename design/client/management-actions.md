# 管理页行动化优化（Wave 11）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 11 已实现并线上/模拟器验证（2026-12-25） |
| 范围 | 概览待处理事项；设备在线/最后出现/重命名；操作后重连按钮；任务页合并插件任务与 webtask 下载；文件面板关闭不再取消下载（显式取消） |
| 相关 | [unified-management.md](unified-management.md)、[android-emulator.md](../../docs/android-emulator.md) |

## 1. 服务端增量（对齐契约）

- `devices.list` 设备项新增 `online:boolean`：内核按当前活跃 WSS 连接 deviceID 计算；本地/远程/owner 同源。
- 新 AdminService op `devices.rename {deviceId,name}` → `{}`：
  - name 复用 `auth.validateDeviceName`（UTF-8，≤现有 MaxDeviceNameRunes，允许空串清除显示名）；
  - 持久化 `devices.json`；未知设备 `auth.failed`；非法名 `auth.invalid_request`；写失败 `unavailable`；
  - managed 远程：admin+remote 可调用；owner 远程：可调用；本机/CLI admin.call 可调用；审计记录操作者/设备，不记录 secret；
  - 不改变 role/token/lastSeen/revoked；已撤销设备也允许改名（用于历史清理）。
- `webtask.v1/list {}` → `{jobs:[{jobId,state,bytes,total,path,error,createdAtMs,finishedAtMs}]}`：
  - 返回内存中仍保留的 jobs（运行中 + 已完成 TTL 内），按 createdAtMs 降序；
  - 不含 URL/Cookie/内容；字段与 status 对齐 + 时间戳；结束前 finishedAtMs=0；
  - kernel 路由/参数校验与 `status/cancel` 同；无 service 时隐藏能力。

## 2. 客户端增量

- `WebtaskClient.list()` 严格解析上述结果；能力客户端集合包含 webtask；管理页通过注入的 `webtask` 使用。
- `ManagementCenter` 新可选依赖：`onReconnect?()`、`webtask?: {list,cancel}`、`prompt?`（默认 window.prompt；测试注入）。
- 概览“待处理”：
  - 插件 failed/restarting、或非 disabled 但不健康 → 按钮跳 `plugins`；
  - webtask 有 queued/running → `tasks`（显示数量）；有 failed → `tasks`（显示最近失败数）；
  - 离线超过 7 天或 lastSeen 为 0 的活跃设备 → `access`（显示数量）；
  - 无异常显示“暂无需要处理”。
  - 只在概览激活/刷新时加载所需数据；错误不阻塞其他块；文本 textContent。
- 设备与访问：
  - 列增加“状态/最后出现”：online→在线；否则离线 + lastSeen 本地时间（或“从未连接”）；保留 effectiveRole/owner 标记；
  - 行增加“重命名”按钮 `data-action="management-device-rename"`，prompt 输入，空串允许清除；调用 `devices.rename`；成功刷新设备并保持当前 tab；非法/失败显示错误；不发任意 HTML；
  - 设备表按 online 优先、lastSeen 降序排序（revoked 仍保留）。
- 操作重连：已有 `management-reconnect-hint` 增加“重新连接”按钮 `data-action="management-reconnect"`；点击调用 `onReconnect` 并保持提示可见直到连接状态变化/用户关闭；Shell 注入 `connection.connect?.()`。
- 任务页：
  - 插件任务沿用 `jobs.list`；下载任务调用 `webtask.list`；分区/统一列表均可，必须显示 state/path/bytes/error；
  - running/queued 下载任务提供“取消” `data-action="management-webtask-cancel"`；取消后刷新列表；
  - 刷新当前 tab 同时重新加载两类任务；webtask 能力缺失时只显示插件任务并提示不可用；
  - 任务页加载失败分别显示错误；下载 job 文本不显示 URL/内容。
- 文件视图 `webtask` 面板：
  - 关闭面板/卸载视图只停止轮询，不再自动取消已启动的下载（后台任务继续，在管理→任务可见/取消）；
  - 面板中运行态提供“取消下载” `data-action="webtask-cancel"`；取消后显示 canceled；更新既有测试与设计。
- 无新 View/布局持久化；管理 overlay 语义、权限门控不变。

## 3. 测试

- 服务端：online 由活跃连接计算；devices.list 含 online；devices.rename 权限/持久化/校验/未知/审计/owner+managed；webtask list 排序/字段/无 URL/内核路由。
- 客户端：webtask list parser；ManagementCenter 概览 attention 与跳转、设备在线/排序/重命名、重连按钮、任务合并/取消/刷新、错误隔离；文件面板关闭不取消/显式取消；E2E 既有 14 回退。
- 模拟器：native 壳管理页概览/设备/任务基本打开与刷新（可选）。


## 4. 实现结果（2026-12-25）

- 服务端：`devices.list` 增加 `online`（活跃已认证连接）；`devices.rename` 已接入 AdminService（managed admin+remote / owner / local；持久化、审计 targetDeviceId，不记 name/凭据）；`webtask.v1/list` 返回内存保留任务（jobId/state/bytes/total/path/error/createdAtMs/finishedAtMs，按 createdAt 降序，不返回 URL）。
- 客户端：概览“待处理”（插件 failed/restarting、webtask running/failed、离线>7天或从未连接设备，按钮跳 plugins/tasks/access；无异常显示“暂无需要处理”）；任务页合并插件任务与下载任务、支持取消/刷新/错误隔离；设备页在线/最后出现排序和重命名；重连提示按钮；Shell 注入 webtask 能力与 `connection.connect()`；文件面板关闭不取消、显式取消按钮。
- 验证：Go **109 文件 / 671 测试**（含 full pass）；client **55 文件 / 638 测试**；E2E 14 通过；线上部署后 Playwright 验证管理 overlay 打开、概览“暂无需要处理”、设备页重命名按钮、重连按钮；模拟器重新配对后验证管理页概览“待处理/暂无需要处理”、设备与访问 tab（在线/最后出现/重命名按钮）与工作区 tab，日志截图在 `$HOME/android-emulator/logs/w11-emu-*.png`；测试设备清理回用户设备。
- 限制：webtask 任务仍为内存 TTL 1h，platformd 重启丢失；无独立传输队列持久化；无配对二维码、审计时间线（后续候选）。
