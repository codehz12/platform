# fs.v1 操作

| 项目 | 内容 |
|---|---|
| 状态 | P0 操作字段 + P1（2026-12-19）多工作区/scope 更新 |
| 日期 | 2026-12-19 |
| 相关文档 | [README.md](README.md)、[paths.md](paths.md)、[streams.md](streams.md)、[workspaces.md](../../server/workspaces.md)、[决策 0005](../../decisions/0005-workspaces-scopes-and-admin-plane.md) |

所有操作使用协议请求信封：`capability: "fs.v1"`，`op` 为下表名称。除 `instances` 外，实例相关操作都把 `instanceId` 放在信封的 `instanceId` 字段（不重复放进 `params`）；参数在 `params`，结果在 `result`，二进制数据在帧 payload。路径规则见 [paths.md](paths.md)，大对象传输见 [streams.md](streams.md)。

## P1 scope 要求

工作区未授权/禁用/工作区与实例不匹配由内核返回 `permission.denied`；实例有效 fs scope 不足由文件插件返回 `fs.permission_denied`。插件每次操作按当前有效 scope 判定（不能只依赖启动时缓存）；有效 scope = 工作区 scopes ∩ 本插件 grant。

| 操作 | 所需有效 scope |
|---|---|
| `instances` | 无（只列被授予 fs scope 的可用工作区实例） |
| `list`、`stat`、`read`、`download` | `fs.read` |
| `write`、`mkdir`、`rename`、`upload`、`uploadCommit`、`uploadCancel` | `fs.write` |
| `remove` | `fs.delete` |

P1 操作都在所属实例的工作区内；不支持跨工作区复制/移动。scope 变更/工作区禁用的在途流处理见 [workspaces.md](../../server/workspaces.md) §3/§5。

## `instances`

列出可用的文件实例。

**params**：无。

**result**

```json
{"instances":[
  {"instanceId":"fs-...","workspaceId":"ws-work","label":"Workspace",
   "scopes":["fs.read","fs.write","fs.delete"]}
]}
```

- P1：每个被授予 fs 插件且有效 fs scope 非空、根可用的 enabled 工作区一个实例；`label` 来自工作区，`scopes` 是该实例的有效 fs scope；不返回 `hostRoot`、plugin grant 明细或工作区全局 scopes。无授权/不可用根时可能为空数组。
- 默认工作区的实例排最前（若它被授权），其余按工作区创建时间/ID 稳定排序；旧 P0 客户端只取第一个实例时默认工作区兼容（见 [README.md](README.md)）。实例 ID 是运行时值，客户端文件 View 必须持久绑定 `workspaceId`，重连/插件重载后用 `fs.instances` 重新解析。
- `label` 只是展示用文本，不参与路由。`instances` 不需要 `workspaceId` 或 `instanceId` 信封字段。

## `list`

列出目录内容（分页）。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 目录的相对路径；根为 `""` 或 `"."` |
| `cursor` | string | 否 | 上一页返回的 `nextCursor`；不传表示第一页 |
| `limit` | int | 否 | 每页条数，默认 200，最大 1000；越界返回 `fs.invalid_argument` |

**result**

```json
{
  "path": "src",
  "entries": [
    {"name":"main.c","kind":"file","size":1024,"mtimeMs":1766000000000},
    {"name":"include","kind":"dir","mtimeMs":1766000000000},
    {"name":"link","kind":"symlink","mtimeMs":1766000000000},
    {"name":"dev0","kind":"other","mtimeMs":1766000000000}
  ],
  "nextCursor": null
}
```

- 条目按 `name` 升序排列（UTF-8 字节序）；`nextCursor` 为不透明字符串，`null` 表示没有下一页。
- `kind`：`file`、`dir`、`symlink`、`other`（设备/FIFO/socket 等）。`list` 不跟随符号链接；`size` 仅对 `file` 提供。
- 分页不是快照：翻页期间目录变化可能导致条目移动/重复/缺失；客户端遇到异常应重新从第一页刷新。
- `cursor` 仅对同一实例、同一路径有效；无效游标返回 `fs.invalid_cursor`。

**错误**：`fs.not_found`、`fs.not_dir`、`fs.invalid_path`、`fs.outside_root`、`fs.permission_denied`、`fs.invalid_cursor`、`fs.invalid_argument`、`fs.io`。

## `stat`

查询单个路径的元数据，跟随根内的符号链接。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 文件/目录路径；根为 `""` 或 `"."` |

**result**

```json
{"path":"src/main.c","kind":"file","size":1024,"mtimeMs":1766000000000}
```

`kind` 为 `file`/`dir`/`other`；只有 `file` 带 `size`。符号链接解析后的目标跑出根返回 `fs.outside_root`。

**错误**：`fs.not_found`、`fs.invalid_path`、`fs.outside_root`、`fs.permission_denied`、`fs.io`。

## `read`

读取小范围内容，以内联 payload 返回。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 路径（跟随根内符号链接，目标须为普通文件） |
| `offset` | int | 否 | 起始字节偏移，默认 0；负数返回 `fs.invalid_argument` |
| `limit` | int | 否 | 最多读取字节数，默认 `limits.maxPayload`，上限 `limits.maxPayload`（超出按上限截断）；负数返回 `fs.invalid_argument` |

**result 与 payload**

- result：`{"path":"...","size":1234,"mtimeMs":...,"offset":0}`
- payload：从 `offset` 开始的原始字节，长度不超过 `limit`；`offset` 超过文件大小时 payload 为空且仍成功。
- 目标为目录 → `fs.is_dir`；特殊文件 → `fs.not_supported`；父路径不是目录 → `fs.not_dir`。
- 大于 `limit` 的文件通过 `download` 传输。

**错误**：`fs.not_found`、`fs.is_dir`、`fs.not_dir`、`fs.not_supported`、`fs.invalid_path`、`fs.outside_root`、`fs.permission_denied`、`fs.invalid_argument`、`fs.io`。

## `write`

整体写入小文件（内联 payload）。文件较大时使用 `upload`。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 目标路径（跟随根内符号链接；父目录必须存在） |
| `overwrite` | bool | 否 | 已存在时是否覆盖，默认 `true` |

**result**

```json
{"path":"notes.txt","size":128,"mtimeMs":1766000000000}
```

- payload 是完整的新文件内容，长度不得超过 `limits.maxPayload`；超过返回 `fs.too_large`。
- 目标已存在且 `overwrite=false` → `fs.exists`；目标是目录 → `fs.is_dir`；特殊文件 → `fs.not_supported`。
- 实现应在目标所在目录写临时文件后原子替换（读者看到旧版或新版，不看到半写文件）。新文件权限使用服务端默认值，不保留旧文件权限（P0）。

**错误**：`fs.not_found`、`fs.not_dir`、`fs.exists`、`fs.is_dir`、`fs.not_supported`、`fs.too_large`、`fs.invalid_path`、`fs.outside_root`、`fs.permission_denied`、`fs.io`。

## `mkdir`

新建一个目录（不递归创建父目录）。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 新目录路径 |

**result**：`{}`

**错误**：`fs.exists`（路径已存在，含符号链接与根）、`fs.not_found`（父目录不存在）、`fs.not_dir`（父路径不是目录）、`fs.outside_root`、`fs.permission_denied`、`fs.io`。

## `rename`

重命名或移动目录项。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `from` | string | 是 | 源路径；不能是根 |
| `to` | string | 是 | 目标路径；不能是根；父目录必须存在 |
| `overwrite` | bool | 否 | 目标存在时是否允许覆盖，默认 `false` |

**result**：`{}`

- 默认 `overwrite=false`：目标已存在返回 `fs.exists`。
- `overwrite=true`：按 POSIX rename 语义，文件可替换文件、空目录可替换空目录；类型不匹配或非空目标目录返回 `fs.conflict`。
- 不跟随最终分量的符号链接（移动的是链接本身）；父目录中的链接按 [paths.md](paths.md) 解析。

**错误**：`fs.not_found`、`fs.exists`、`fs.conflict`、`fs.invalid_path`、`fs.outside_root`、`fs.not_dir`、`fs.permission_denied`、`fs.io`。

## `remove`

删除文件、符号链接或目录。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 要删除的路径；不能是根 |
| `recursive` | bool | 否 | 目录是否递归删除，默认 `false` |

**result**：`{}`

- 文件/符号链接/特殊文件目录项直接删除（不跟随最终分量）。
- 目录：空目录可直接删；非空目录只有 `recursive=true` 才删除，否则 `fs.not_empty`。
- 递归删除不跟随符号链接到根外；删除链接本身。

**错误**：`fs.not_found`、`fs.not_empty`、`fs.invalid_path`、`fs.outside_root`、`fs.permission_denied`、`fs.io`。

## `download`

打开下载流；字段与语义见 [streams.md](streams.md) 的“下载流”一节。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 要下载的文件（跟随根内符号链接，目标须为普通文件） |
| `offset` | int | 否 | 起始字节偏移，默认 0 |

**result**：`{"path","size","mtimeMs","streams":{"data":{...}}}`，`data.direction` 为 `server->client`，`content` 为 `fs.chunk`。

**错误**：`fs.not_found`、`fs.is_dir`、`fs.not_dir`、`fs.not_supported`、`fs.invalid_path`、`fs.outside_root`、`fs.permission_denied`、`fs.invalid_argument`、`fs.io`。

## `upload`

开始或恢复上传（写入临时文件，未提交）。字段与语义见 [streams.md](streams.md) 的“上传流”一节。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 目标文件路径 |
| `size` | int | 是 | 总字节数，≥ 0 |
| `sha256` | string | 否 | 整文件 SHA-256（64 位小写 hex）；格式非法返回 `fs.invalid_argument` |
| `overwrite` | bool | 否 | 目标已存在时是否允许覆盖，默认 `false` |
| `uploadId` | string | 否 | 恢复未完成上传；需与原上传参数一致 |

**result**

```json
{
  "uploadId":"up-...","path":"build/out.bin","offset":0,"size":10485760,
  "streams":{"data":{"streamId":"st-ul...","direction":"client->server","content":"fs.chunk","ack":"cumulative"}}
}
```

- 目标已存在且 `overwrite=false` 时，在开始阶段就返回 `fs.exists`（提交时仍会再次检查）。
- `uploadId` 不存在/已提交/已取消/过期 → `fs.upload_not_found`；恢复参数不一致 → `fs.upload_mismatch`。上传临时文件与状态按工作区实例隔离，不跨实例提交。

**错误**：`fs.invalid_path`、`fs.outside_root`、`fs.not_found`、`fs.not_dir`、`fs.is_dir`、`fs.exists`、`fs.permission_denied`、`fs.invalid_argument`、`fs.upload_not_found`、`fs.upload_mismatch`、`fs.io`。

## `uploadCommit`

校验上传数据并原子提交到目标路径。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `uploadId` | string | 是 | `upload` 返回的标识 |

**result**

```json
{"path":"build/out.bin","size":10485760,"mtimeMs":1766000000000}
```

幂等：提交成功后的保留期内重复提交返回同一结果。失败的状态机语义见 [streams.md](streams.md)。

**错误**：`fs.upload_not_found`、`fs.size_mismatch`、`fs.hash_mismatch`、`fs.exists`、`fs.is_dir`、`fs.not_dir`、`fs.not_empty`、`fs.invalid_path`、`fs.outside_root`、`fs.not_found`、`fs.permission_denied`、`fs.io`。

## `uploadCancel`

取消未完成上传，清理临时文件与状态。

**params**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `uploadId` | string | 是 | 要取消的上传 |

**result**：`{}`

**错误**：`fs.upload_not_found`（未知/已过期/已提交/已取消）。

## 错误码

| 错误码 | 触发条件 | `retryable` |
|---|---|---|
| `fs.invalid_path` | 路径格式非法、试图删除/重命名根等 | false |
| `fs.outside_root` | 路径或符号链接越出工作区根 | false |
| `fs.invalid_argument` | 参数类型/范围非法（负偏移、坏 sha256、limit 越界等） | false |
| `fs.invalid_cursor` | 分页游标无效或不属于当前目录 | false |
| `fs.not_found` | 路径不存在 | false |
| `fs.exists` | 目标已存在且不允许覆盖 | false |
| `fs.not_dir` | 路径的一部分不是目录 | false |
| `fs.is_dir` | 期望文件但目标是目录 | false |
| `fs.not_empty` | 目标目录非空且未允许递归 | false |
| `fs.permission_denied` | 服务端用户无权限，或该实例工作区的有效 fs scope 不足/已撤销 | false |
| `fs.conflict` | rename 覆盖时类型不匹配等冲突 | false |
| `fs.not_supported` | 对特殊文件进行读写等不支持的操作 | false |
| `fs.too_large` | 内联读写超过 `maxPayload` | false（改用 upload/download） |
| `fs.io` | 其他文件系统 I/O 错误（磁盘满、只读文件系统等） | 视情况 |
| `fs.upload_not_found` | uploadId 不存在、过期、已提交或已取消 | false |
| `fs.upload_mismatch` | 恢复上传时参数与原上传不一致 | false |
| `fs.size_mismatch` | 上传实际字节数与声明大小不一致 | 可恢复上传后重试 |
| `fs.hash_mismatch` | 整文件或分块摘要不匹配 | false（需重新上传） |
