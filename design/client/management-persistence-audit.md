# 管理任务持久化与审计时间线（Wave 12）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 12 已实现并线上验证（2026-12-25） |
| 范围 | WebTask job 元数据持久化/重启中断标记/临时文件清理；管理操作审计日志持久化 + 只读 `audit.list`；诊断页审计时间线 |
| 相关 | [management-actions.md](management-actions.md)、[server/admin.md](../server/admin.md)、[server/webtask.md](../server/webtask.md) |

## 1. WebTask 任务持久化

- `Options` 新增可选 `JobsPath`（platformd 传 `<stateDir>/webtask/jobs.json`；测试用临时路径；空=纯内存旧行为）。
- 持久化内容只含 job 元数据：`jobId,path,state,bytes,total,error,createdAtMs,finishedAtMs`；**不存 URL、Cookie、响应头或文件内容**。
- 创建 job 入队后立即写入；进入终态（succeeded/failed/canceled）后写入；TTL prune 移除后写入；`Shutdown` 取消活跃 job 后写入。写入为临时文件+fsync/rename 原子替换，目录 0700、文件 0600；内存状态的写入失败只记录 warning，不破坏正在进行的下载（但需日志可见）。
- 启动加载：文件不存在=空；读取/校验错误返回 `unavailable`（platformd 启动失败，避免默默丢历史）；旧 job 中 queued/running 视为服务重启中断，改为 `failed`、`error=webtask.interrupted`、`finishedAtMs=now`，尽力删除对应工作区 `<targetDir>/.platform-webtask-<jobId>.tmp`；已完成为 finished 的保留至 TTL。
- `status/list` 返回持久化后的 job；`list` 仍按 createdAt 降序，字段同 Wave 11；`webtask.interrupted` 为新增错误码（retryable=false）；启动后 active job 为空。
- 注意：不实现自动续传/重试；URL 未持久化（可能含短时令牌），重新下载需用户重新发起。

## 2. 审计时间线

- 新增 `internal/auditlog`（有界 JSONL 文件，默认最多 500 条/约 1 MiB，超出滚动保留最近记录）：
  - 事件字段始终含：`id`（递增 uint64）、`tsMs`、`op`、`source`（local/remote/console 等 actor.Source 原样）、`deviceId`、`ok`、`code`；
    可选：`accessMode,effectiveRole,targetDeviceId,targetWorkspaceId,targetPluginId,targetJobId`。
  - 仅记录管理**变更类操作**（`adminMutatingOps`）的尝试（成功/失败均记录），与现有 slog 审计同源；不记录任何 URL、文件名、设备名称、cookie/token/配对码/密钥/文件内容。
  - 目标字段从 params 的 deviceId/workspaceId/pluginId/jobId 提取；不记录 name/root 等。
  - 文件 `<stateDir>/audit.jsonl`；追加写，超限滚动（临时文件+rename）；启动加载最近有效行，坏行跳过并 warning；写入失败只 warning 不影响管理操作。
- 新只读 AdminService op `audit.list {limit?}`：
  - limit 缺省 50，范围 1..200；非整数/越界/未知字段 -> `admin.invalid_request`；
  - 返回 `{events:[...]}`，按 tsMs 降序/最新在前（同 ts 按 id 降序）；无 audit log -> 空数组；
  - 权限：本机允许；managed remote 需 admin+remote；owner remote 允许；非 local-only；只读不产生新审计事件。
  - 读取不返回 hostRoot/文件名/secret；字段与事件结构一致；id/ts 等缺失值按 0/空串。
- `platformd` 启动时打开 audit log（`<stateDir>/audit.jsonl`）注入 kernel Deps；关闭时 flush/close；启动错误 fail closed（同 state 其他文件）。
- 客户端诊断 tab 新增“最近管理操作”时间线：加载 `audit.list {limit:50}`，显示本地时间、op、来源设备（deviceId 或本机）、ok/失败码、目标 ID；按最新在前；刷新当前 tab 重新加载；空态“暂无管理操作”；错误单独显示不影响诊断其他块；textContent-only、无秘密。

## 3. 测试

- webtask：持久化创建/完成/取消/failed；重启加载 running→failed interrupted + temp 清理；TTL prune 写回；文件损坏启动失败；shutdown；list/status 一致；新错误码；不存 URL。
- auditlog：追加、加载、滚动/限额、坏行跳过、写失败不影响操作、字段不含秘密；kernel：audit.list 权限/limit/排序/空；变更操作成功/失败均有事件；read op 不产生事件；local/owner/managed remote 权限。
- client：AdminClient auditList 严格解析；ManagementCenter diagnostics 时间线渲染/排序/空态/错误/刷新；webtask.interrupted 标签。
- E2E 既有 14 回退；线上 Playwright 验证诊断时间线；模拟器可选。

## 4. 客户端实现结果（2026-12-25）

- `AdminClient.auditList(limit=50)`：新增 `AdminAuditEvent` / `AdminAuditListResult` 与严格解析 `parseAdminAuditListResult`；`id`/`tsMs` 必须为非负整数，`ok` 为布尔，`op/source/deviceId/code` 为字符串，可选 `accessMode/effectiveRole/target*` 为字符串；结果与事件均只接受已知字段，畸形结果统一为本地 `client.protocol_error`（`details.operation = platform.admin.v1/audit.list`）；`limit` 在发请求前校验为 1..200 整数，请求参数固定 `{limit}`。
- `ManagementCenter` 诊断 tab：新增“最近管理操作”区块，使用共享缓存键 `audit`、调用 `audit.list {limit:50}`；诊断激活时独立加载，其他 tab 不触发；刷新当前诊断会强制重新拉取；失败只显示在时间线区块内（`management-audit-error`），不进入 tab 级错误、不影响状态/插件/应用诊断行；空态“暂无管理操作”；事件按服务端返回顺序（最新在前）原样渲染，客户端不再排序；每行 `data-op`，显示本地格式化时间、op、`source/deviceId`（`deviceId` 空为“本机”）、成功/失败与 code、目标 ID 压缩为 `device=... workspace=... plugin=... job=...`；仅用 `textContent`，不显示请求体、URL、名称或凭据，无秘密。块选择器为 `[data-role="management-audit-timeline"]` / `.management-audit-event`。
- WebTask：`WEBTASK_ERROR_LABELS` 增加 `webtask.interrupted` → “下载被服务重启中断，需重新发起”，`WEBTASK_REASON_LABELS` 增加 `interrupted`；管理任务页下载 job 的 `error` 通过既有 `describeWebtaskFailure` 显示可读文本（含 interrupted）。
- 验证：`pnpm typecheck` 通过；`pnpm test` **55 文件 / 646 测试**全通过。测试覆盖 audit 解析/畸形/limit、诊断时间线渲染/顺序/空态/错误隔离/仅诊断加载/刷新重取、webtask interrupted 标签与管理任务错误显示；未触碰 server/android/docs 本次范围外的文件。


## 4. 实现结果（2026-12-25）

- 服务端：`Options.JobsPath`（platformd → `<stateDir>/webtask/jobs.json`，0600/目录0700，原子写）持久化 job 元数据（无 URL）；启动 queued/running → failed `webtask.interrupted`，清理临时文件；创建/终态/取消/prune/Shutdown 写入；`webtask.v1` 新增 `interrupted` 错误标签。审计：`internal/auditlog` 有界 JSONL（默认 500 条/1MiB，坏行跳过、文件写失败仅告警）；kernel `Deps.Audit`，变更类 admin 操作成功/失败记录 id/ts/op/source/deviceId/ok/code/目标 ID；新增只读 `audit.list {limit?}`（1..200，默认50，最新在前），local/managed admin+remote/owner 可读，不产生新事件；platformd 启动打开 `<stateDir>/audit.jsonl`，关闭刷新。策略拒绝的尝试（permission/remote_disabled/local_only/unknown）在现有审计 defer 之前，不记录（与既有 slog 一致）。
- 客户端：AdminClient `auditList` 严格解析；诊断页“最近管理操作”时间线（`[data-role="management-audit-timeline"]`、`.management-audit-event[data-op]`，默认50，独立错误区，刷新重新加载）；`webtask.interrupted` 错误/原因标签。
- 线上验证：启动后 `audit.jsonl` 存在；PWA 重命名测试设备后诊断页显示 `devices.rename · remote/dev-… · 成功 · 目标 device=…`；WebTask 直接下载 1024B 后 `webtask/jobs.json` 记录 succeeded；重启 platformd 后任务页仍显示 `w12-persist-test.bin`（任务持久化）；测试设备/任务/审计测试记录已清理，服务端恢复空 audit/jobs 与用户设备。
- 测试：Go 112 文件 / 695 函数；client 55 文件 / 646 测试；E2E 14；race 审计/webtask 通过。未重复模拟器回归（Wave 11 已完成模拟器管理页验证）。
