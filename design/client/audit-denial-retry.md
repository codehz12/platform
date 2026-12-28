# 失败尝试审计与 WebTask 重试（Wave 13）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 13 已实现并线上验证（2026-12-26） |
| 范围 | 策略拒绝的管理变更尝试进入审计；WebTask 失败/取消任务在同一 platformd 进程内重试（不持久化 URL/workspaceId）；管理任务页重试按钮 |
| 相关 | [management-persistence-audit.md](management-persistence-audit.md)、[server/admin.md](../server/admin.md)、[server/webtask.md](../server/webtask.md) |

## 1. 审计：失败/拒绝尝试

- `AdminCall` 的审计改为在策略检查之前注册（仅 `adminMutatingOps`）；成功、业务失败、策略拒绝（`permission.denied`、`admin.remote_disabled`、`admin.local_only`）都产生一条事件；`ok=false, code=<协议错误码>`。
- 只读 op、未知 op 不产生事件；事件字段/脱敏规则不变（无 URL/名称/root/凭据）；target 字段只取顶层 `deviceId/workspaceId/pluginId/jobId`。
- 一次调用只记录一条；策略拒绝时 target 仍尽力提取；事件写入失败只 warning，不影响拒绝/成功结果。
- 与现有 slog 审计一致：slog 也记录拒绝尝试（可保留级别：成功/失败均为审计信息）。
- 测试：managed operator、remote disabled、local-only（devices.role 远程）、未知 op/只读；成功/业务失败；不产生重复事件。

## 2. WebTask 重试

- **不持久化 URL/workspaceId**（URL 可能含短时令牌/敏感参数）；仅在内存中保留 `url`、`workspaceId` 供当前进程重试。`jobs.json` 字段不变，重启后的 `interrupted` 任务 `retryable=false`。
- `webtask.v1/list` 每个 job 新增 `retryable:boolean`：仅当 job 为终态 failed/canceled、且进程内存中有 url/workspaceId、且可重新发起时为 true；queued/running/succeeded 为 false；重启加载的 interrupted 为 false。
- 新 op `webtask.retry {jobId}` -> `{jobId}`（新任务 ID）：
  - 仅 failed/canceled 且内存中 url/workspaceId 存在；否则 `webtask.not_retryable`（`webtask.not_found` 不存在）；参数严格 `{jobId}`；
  - 复用现有 download 校验/路径安全/URL 公网检查/HTML 检查/大小上限；新 job 与旧 job 并存（旧记录保留），path 同旧目标，目标已存在则 `webtask.exists`；新 job 重新开始，不续传；
  - 不写 URL 到日志/审计/磁盘；重试成功后可在 list/status 查看新 job。
- 权限：沿用 webtask.v1 认证；不新增 admin op/能力。
- 客户端：WebtaskClient 严格解析 `list` 的 `retryable` 字段；新增 `retry(jobId)`；任务页失败/取消的下载任务若 `retryable=true` 显示“重试”按钮 `data-action="management-webtask-retry"`，点击后调用 retry 并刷新任务；错误在任务块内显示；无 retryable 不显示按钮；文件面板行为不变。
- 测试：服务 retry 成功（新 job/旧保留/同 path）、不存在、running/succeeded 拒绝、重启 interrupted retryable=false；不泄漏 URL 到磁盘/日志；客户端 list 严格解析 retryable、retry 调用、按钮显隐/失败；E2E 回退。

## 3. 客户端实现结果（2026-12-26）

- `webtask.v1/list` 严格解析每个 job 的 `retryable:boolean`（缺失、非布尔或未知字段均成为 `client.protocol_error`）；`WebtaskJobInfo` 增加 `retryable`。
- `WebtaskClient.retry(jobId)`：本地校验非空字符串，发送 `retry {jobId}`，严格解析 `{jobId}` 新任务 ID；新增 `WebtaskRetryResult`、`isWebtaskRetryableJob` 与 `webtask.not_retryable` 错误文案。
- 管理页任务块：仅 `failed/canceled` 且 `retryable=true` 的下载任务显示“重试”按钮 `data-action="management-webtask-retry" data-job-id="..."`；点击调用 `webtask.retry` 后强制刷新 `webtask.list`，失败信息显示在任务块内；原有取消按钮与刷新行为保留。
- 测试：`webtask-client.test.ts` 覆盖 list 缺失/错误 retryable、retry 调用与畸形结果；`management-center.test.ts` 覆盖按钮显隐（含 running/succeeded/interrupted）、失败/取消任务重试与列表刷新、重试失败错误；`plugin-center-shell.test.ts` 的 list fixture 增加 `retryable:false`。
- 验证：`pnpm typecheck` 通过；client 全量测试 **55 文件 / 651 测试** 通过。未改动服务端、Android、其他 docs。


## 4. 实现结果（2026-12-26）

- 服务端：AdminCall 审计 defer 前移到策略检查之前，仅 adminMutatingOps；成功/业务失败/permission.denied/admin.remote_disabled/admin.local_only 各一条事件；只读/未知 op 不记录；未知/撤销设备在进入 AdminCall 前仍不记录（无 actor）。WebTask job 内存保存 url/workspaceID（不持久化）；list 新增 retryable；retry {jobId}→{jobId} 复用 startDownload；旧 job 保留；重启 interrupted retryable=false；not_retryable 新错误码。
- 客户端：WebtaskClient list 严格解析 retryable、retry()；任务页 failed/canceled 且 retryable=true 显示“重试”按钮、调用失败错误留在任务块。
- 线上验证：用慢速 `httpbin.org/stream-bytes/...` 启动下载 → 管理任务取消（旧 job canceled）→ 点击重试 → 新 job 完成，1,048,576 字节文件写入工作区；jobs.json 显示旧 canceled + 新 succeeded，URL 未写入磁盘；测试设备/文件/测试任务已清理。
- 测试：Go 113 文件 / 703 函数；client 55 文件 / 651 测试；E2E 14。策略拒绝审计为单测/race 覆盖（线上 owner 模式没有可触发的远程拒绝路径）。
