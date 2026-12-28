# Host API 参考（插件 → 平台）

本文汇总当前服务端插件可以调用的 Host API；设计与边界细节以 [design/server/plugins/host-api.md](../design/server/plugins/host-api.md)、[rpc.md](../design/server/plugins/rpc.md) 与 [webapps-plugin.md](../design/server/webapps-plugin.md) 为准。

## 调用约定

- 插件是独立子进程，通过本地 Unix socket RPC 与内核通信；`method` 以 `host.` 开头。
- 插件身份由握手绑定，不能通过 params 伪造 `pluginId`。
- 插件只能在 manifest/配置声明的 `HostAPI` allowlist 内调用；未声明或未知方法返回 `permission.denied` / `protocol.unsupported`。
- 错误格式：`{code,message,retryable,details?}`；插件不得把宿主路径、堆栈或 payload 返回客户端。
- Host API 不是安全沙箱：插件与平台同 UID，恶意插件可绕过 API 直接访问宿主机。适用于受信任/受管插件。

## 方法

### `host.session.get`

- params：无
- result：`{"sessionId":"..."}`
- P1 起不返回 `workspaceRoot`；工作区通过下面方法获取。

### `host.workspace.list`

- params：无
- result：
  ```json
  {"workspaces":[{"workspaceId":"...","label":"...","root":"/...","state":"available","scopes":["fs.read"],"default":true}]}
  ```
- 只返回插件被授予且 enabled 的工作区；`scopes` 是插件有效 scope 交集；`root` 仅插件内部使用，不得写入日志/客户端结果/错误。

### `host.workspace.get`

- params：`{"workspaceId":"..."}`
- result：`host.workspace.list` 单个对象
- 错误：未知/disabled/未授权/无 grant → `permission.denied`；参数错误 → `protocol.bad_frame`。

### `host.instance.register`

- params：`{"capability":"fs.v1","instanceId":"...","workspaceId":"..."}`（`workspaceId` 对 fs/pty 必填）
- result：`{}`
- 创建实例成功、返回创建结果前调用；内核校验插件提供该 capability、工作区授权、实例唯一；重复 → `instance.exists`。

### `host.instance.unregister`

- params：`{"instanceId":"..."}`
- result：`{}`
- 错误：`instance.not_found`、`permission.denied`；内核关闭/结束该实例流并移除路由；插件崩溃由内核兜底。

### `host.stream.open`

- params：
  ```json
  {"capability":"fs.v1","instanceId":"...","direction":"server->client","content":"fs.chunk","retentionBytes":1048576}
  ```
  `instanceId`/`retentionBytes` 可选；`direction` 为 `server->client` 或 `client->server`。
- result：`{"streamId":"st-..."}`
- 流描述需放入能力操作结果的 `streams` 字段；同一流同一时刻只能附着到一个客户端连接。

### `host.stream.write`

- params：
  ```json
  {"streamId":"st-...","mode":"delta|snapshot|reset|end","content":"...","digest":"...","error":{"code":"..."}}
  ```
  只有 `mode`、`streamId` 必填；`error` 仅允许随 `end`；payload 为帧数据，不超过客户端 `maxPayload`。
- result：`{"seq":42}`（内核分配）
- 错误：`stream.not_found`、`stream.closed`、`stream.wrong_direction`、`permission.denied`、`internal`。
- 背压：保留缓存满时调用会等待直到客户端 ack/流过期/关闭；这是流控，不是错误。

### `host.webapp.register`

- 需要插件声明并拥有 `webapp.runtime.v1`，且 manifest/配置声明此 HostAPI（或 `webapp` 分组）。
- params：`{"appId":"dsh","name":"DSH","upstreamUrl":"http://127.0.0.1:<port>"}`
- result：`{"appId":"dsh"}`
- `upstreamUrl` 必须是插件自己的 loopback HTTP 代理；app 的独立 origin/listen 由平台配置拥有；不能传 public URL。
- 错误：`webapp.invalid_request`、`webapp.app_conflict`、`webapp.unsupported`、`permission.denied`、`unavailable`。
- 详细规则：[webapps-plugin.md §3.2](../design/server/webapps-plugin.md)。

### `host.webapp.unregister`

- 需要 `webapp.runtime.v1` + HostAPI allowlist。
- params：`{"appId":"dsh"}`；result：`{}`。
- 插件停止/崩溃时内核也会调用 `WebAppUnregisterPlugin` 清理，不依赖优雅退出。

## 不在当前 Host API 内

管理面/AdminService、设备/串口、网络访问控制、插件间直接调用、事件总线、通用 KV/存储、客户端连接管理、直接写协议帧、客户端扩展宿主 API。需要时按最小权限新设计。

## 插件内部使用

Go 插件通常通过 `pkg/pluginkit` 的 `Host`/`HostClient` 调用这些方法；`webapp.register/unregister` 通过可选 `WebAppHost` 接口。不要自行拼 JSON RPC，除非实现其他语言 SDK。最小示例与打包流程见 [plugin-development.md](plugin-development.md) 与 [plugin-authoring.md](plugin-authoring.md)。
