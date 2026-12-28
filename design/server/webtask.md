# WebTask：服务器直接下载探测/下载（`webtask.v1` 首片）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 9 首片已实现并线上验证（2026-12-25）；Wave 11 增加 `list`；Wave 12 增加任务元数据持久化/中断标记；Wave 13 增加同进程内存重试（URL/workspaceId 不持久化） |
| 范围 | 服务端直接探测 URL 是否可无会话下载；可直连则下载到工作区并跳过客户端浏览器文件交接；不处理登录态/上传/浏览器发现 |
| 相关 | [browser](browser.md)、[fs streams](../../design/capabilities/fs/streams.md)、[deploy](../../docs/deploy.md) |

## 1. 目的

客户端原生浏览器负责访问、登录、发现资源 URL。对每个候选 URL，客户端先让服务器做一次**无 Cookie/无登录的直接下载探测**：

- 若是公开直链（附件/二进制/文本，非登录 HTML），服务器直接流式下载到工作区，**跳过平板中转**；
- 若需要登录、JS、验证码或返回登录 HTML，客户端回退到“浏览器下载到平板 + 上传工作区”的文件交接流程。

## 2. 能力与操作

平台保留 capability `webtask.v1`（core service，非插件；所有已认证配对设备可用）；不新增监听端口。

- `probe {url}` → `{direct,reason,status,contentType,filename,size,finalUrl}`（`direct=true` 时 `reason` 为空字符串）：
  - 仅 http/https；拒绝 userinfo；DNS 解析后要求全部地址为公网（拒绝 loopback/private/link-local/multicast/unspecified）；每次重定向重新校验，最多 5 次；不跟随到其他 scheme；不走环境代理；
  - 用 GET + `Range: bytes=0-0`（只读至多前 64KiB 即关闭）；8s 超时；
  - 2xx/206 且（`Content-Disposition: attachment` 或 Content-Type 不是 HTML/XHTML）→ `direct=true`；401/403/407 → `auth_required`；HTML/XHTML 且非附件 → `html_page`；其他状态/网络/私网/大小超限/非法 URL 对应 reason；
  - `filename` 取 Content-Disposition（filename*/filename）否则 URL path basename，清洗后回退 `download`；`size` 取 Content-Length，未知为 0；`finalUrl` 为重定向后 URL。
  - 无 Cookie、无 Authorization、无页面脚本；不读取/返回正文内容（仅丢弃至多 64KiB 以关闭连接）。
- `download {url,workspaceId,path}` → `{jobId}`：
  - path 为工作区相对文件路径（不得为空/绝对/含 `..`/保留临时前缀），父目录自动创建（或要求存在？实现采用安全创建）；目标已存在默认不覆盖，返回 `webtask.exists`；
  - 后台 GET 流式写入 `<targetDir>/.platform-webtask-<id>.tmp`，成功后原子 rename；内容类型再次校验 HTML 非附件则失败 `webtask.not_direct`；上限 2 GiB、连接/整体超时 30s/10min；重定向逐步安全校验；
  - 取消/失败删除临时文件；不覆盖已有文件。
  - 响应判定：401/403/407 → `webtask.auth_required`，404 → `webtask.not_found`，其余非 2xx 或 HTML 非附件 → `webtask.not_direct`；初始 URL 的主机在入队前同步校验，HTTP GET 在后台执行。
- `status {jobId}` → `{jobId,state,bytes,total,path,error}`；state: queued/running/succeeded/failed/canceled。形状不变（不含 `retryable`）。
- `list {}` → `{jobs:[{jobId,state,bytes,total,path,error,createdAtMs,finishedAtMs,retryable}]}`：返回仍保留的 job（运行中 + 已完成 TTL 内，先按 `status` 同规则清理过期项）；按 `createdAtMs` 降序、同值按 `jobId` 升序稳定排序；不含 URL/Cookie/正文；未结束的 job `finishedAtMs=0`；参数必须为空对象或缺省，任何字段返回 `webtask.invalid_request`。配置持久化时包含重启后保留的已完成/已中断 job（见 §4）。`retryable` 为 `true` 当且仅当 job 为终态 failed/canceled 且本进程内存仍保有该 job 的 url/workspaceId；queued/running/succeeded 恒为 `false`，重启加载的 interrupted/已完成 job 也为 `false`。
- `retry {jobId}` → `{jobId}`（新任务 ID；严格参数，仅 `jobId` 必填非空字符串，任何其他字段/类型返回 `webtask.invalid_request`）：仅当目标 job 存在、状态为 failed/canceled 且本进程内存保有 url/workspaceId 时可重试；否则不存在返回 `webtask.not_found`，存在但不可重试（含 queued/running/succeeded、重启加载）返回 `webtask.not_retryable`。重试复用 download 的 URL/路径/workspace 校验、公网地址检查、HTML/大小上限与临时文件流程（`startDownload` 共享实现）；创建新 job（新 ID，旧 job 保留，目标 path 同旧 job），不续传、不覆盖目标，目标已存在返回 `webtask.exists`；新 job 元数据照常持久化，list 的 `retryable` 重新计算；URL 不写入日志/审计/磁盘，不自动重试。
- `cancel {jobId}` → `{jobId,state}`。
- 错误码：`webtask.invalid_request`、`webtask.unsupported_url`、`webtask.private_address`、`webtask.auth_required`、`webtask.html_page`、`webtask.too_large`、`webtask.not_found`、`webtask.not_direct`、`webtask.not_retryable`、`webtask.exists`、`webtask.workspace_unavailable`、`webtask.network`、`webtask.timeout`、`webtask.canceled`、`webtask.io`、`webtask.unavailable`、`webtask.interrupted`（启动加载时把上一进程遗留的 queued/running job 标为 failed，`retryable=false`；不自动续传/重试，重新下载需客户端重新发起）。

## 3. 平台集成

- `internal/webtask.Service`：纯 Go HTTP/文件/任务状态；不解析浏览器 Cookie；workspace registry 访问使用 `os.Root` 防止路径逃逸；并发安全；job 表以内存为准，TTL 1h 清理，`Options.JobsPath` 非空时按 §4 持久化元数据（空=纯内存）；测试可通过 `Options.AllowPrivate` 访问本地 httptest 服务器（不经 RPC，生产默认禁止私网）；
- kernel `Deps.WebTask` 可选接口；`webtask.v1` 在 welcome 中当 service 配置时宣告；请求全部由 service 处理，不经过插件；请求超时仅用于 probe/start/status/list（start 立即返回 jobId），下载在后台 job 中执行；无 service 时能力隐藏且 `list` 返回 `webtask.unavailable`；
- platformd 创建 service 并注入 kernel；`JobsPath=<stateDir>/webtask/jobs.json`；不新增配置（上限/超时为常量，后续可配置）；
- 安全：目标 URL 公开网络限制、无凭据转发、HTML 登录页拒绝、工作区 os.Root、已存在不覆盖、临时文件清理；同 UID 无 OS 沙箱；登录后资源仍需客户端浏览器或服务器浏览器会话（后续）。

## 4. 任务元数据持久化（Wave 12）

- `Options.JobsPath` 可选：platformd 传 `filepath.Join(stateDir, "webtask", "jobs.json")`；测试用临时路径；空保持纯内存旧行为。
- 持久化内容仅含 job 元数据：`jobId,path,state,bytes,total,error,createdAtMs,finishedAtMs`；**不存 URL、Cookie、请求头、响应头或文件内容**。文件为 `{"version":1,"jobs":[...]}`，字段与列表/状态输出一致；未知字段/版本、缺失或非法 `jobId`/`path`/时间、重复 `jobId` 等校验错误使 `New` 返回错误（platformd 启动失败，不默默丢历史）。
- 写入时机：创建 job 入队后（在后台 goroutine 启动和 `status`/`list` 可见之前）、进入终态（succeeded/failed/canceled）后、TTL prune 移除后、`Shutdown` 等待活跃 job 结束后的最终写入。状态发布（创建/终态）与对应写入顺序化：`status`/`list`/`cancel` 只在该次写入返回后观察到新状态；`cancel`/`Shutdown` 返回前终态已落盘。`status`/`list`/`cancel` 的惰性 TTL 清理在返回前写回删除。
- 写入为同目录临时文件 + fsync + rename 原子替换；缺失目录以 0700 创建，文件 0600；写入失败只记录 warning，不改变 job 状态、不破坏正在进行的下载或 `cancel` 结果。并发写入串行化且快照在写锁内取得，旧快照不会覆盖新快照。
- 启动加载：文件不存在/空=空表；读取或解析/校验错误返回错误（platformd 启动失败）。`queued`/`running` 视为上一进程中断：改为 `state=failed`、`error=webtask.interrupted`、`finishedAtMs=now`（保留 `bytes`/`total`/`path`/`createdAtMs`），尽力删除工作区 `<targetDir>/.platform-webtask-<jobId>.tmp`（持久化元数据不含 workspaceId，因此按 registry 各工作区以 `os.Root` 尝试删除；不存在/失败忽略），并把改写后的表写回。已终态 job 原样保留至 TTL；过期终态项在加载时清理并写回。启动后无 active job。
- 不实现自动续传/重启重试；URL 未持久化（可能含短时令牌），仅在本进程内存中保留供 Wave 13 `retry` 使用；重启后重新下载需客户端重新发起。

## 5. 任务重试（Wave 13）

- **仅进程内存**：job 新增内存字段 `url`、`workspaceId`，用于当前 platformd 进程内重试；`jobs.json` 的持久化字段保持 §4 的八个元数据字段，绝不写 URL/workspaceId/请求头/Cookie/正文。重启后 `url`/`workspaceId` 为空，因此失败/取消/中断 job 的 `retryable=false`，`retry` 返回 `webtask.not_retryable`，不会自动续传或重试。
- `download` 与 `retry` 共用 `startDownload`：校验 URL 结构/公网地址（同步首跳检查）、工作区相对路径安全、workspace 可用/启用、目标状态、临时文件创建及持久化，随后启动后台下载 goroutine。`retry` 不创建额外校验分支。
- 新 job 使用新 ID、相同目标 path 与相同 URL/workspaceId，旧 job 记录保留（仍可在 status/list 中查看，直至 TTL 清理）；已存在目标返回 `webtask.exists`，不覆盖文件。
- 安全：URL 可能含短时令牌，仍只在内存中使用；`startDownload`/下载完成日志仅含 jobId/op/code，审计、错误文本、list/status 与 jobs.json 均不含 URL/query。`retry` 沿用 webtask.v1 认证，不新增 admin op；无 URL 的 job 不能被重试。
- 客户端：WebtaskClient 严格解析 `list` 的 `retryable` 布尔字段（缺失/非布尔为无效结果）并新增 `retry(jobId)`；任务页对 failed/canceled 且 `retryable=true` 的下载任务显示“重试”（`data-action="management-webtask-retry"`），成功后刷新任务，错误在任务块内显示；无 `retryable` 不显示按钮；文件面板行为不变。

## 6. 测试

- probe：公开二进制/附件 HTML/登录 HTML/401/403/404/redirect/私网/大小超限/文件名；
- download：成功流式+原子 rename、HTML 拒绝、exists、取消清理、超限清理、工作区路径逃逸/不存在；
- list：保留项排序、字段/时间戳（运行中 `finishedAtMs=0`）、过期清理、不含 URL/正文、空参数与未知参数校验；
- kernel：capability 广告、参数校验、错误映射、status/cancel/list，无 service 隐藏；
- 持久化：创建/终态/取消写入、重启 running/queued→failed interrupted + 临时文件清理、已完成 job 跨重启保留、TTL prune 写回、损坏/非法文件启动失败、文件无 URL/正文、目录/文件权限、Shutdown 写回、写入失败 warning 不影响下载、`webtask.interrupted` 不可重试；
- 线上：公开直链下载成功；需登录页面 `direct=false` 并回退提示。
- retry（Wave 13）：failed 重试成功（新 jobId/旧 job 保留/同 path/新 job 持久化）、not_found、queued/running/succeeded 拒绝 `webtask.not_retryable`、canceled 可重试、目标已存在 `webtask.exists`、重启后（含 interrupted）`retryable=false` 且 `retry` 不发起 HTTP/不新增 job、参数严格校验、URL/query/payload 不出现在日志/list/status/jobs.json；kernel 路由与参数校验及 `list.retryable`/status 形状；客户端严格解析/按钮/失败路径与 E2E 回退。
