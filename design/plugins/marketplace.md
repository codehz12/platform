# 受信任插件商店（P1.5）：本地策展签名仓库基线

| 项目 | 内容 |
|---|---|
| 状态 | P1.5 设计基线（2026-12-20；实现基线为 P1f/P1g） |
| 日期 | 2026-12-20 |
| 范围 | 本地/策展受信任仓库、确定性打包与签名索引、本地信任配置、库存查询与安装操作、PWA 插件中心商店视图、本机 console 插件管理、验收链与边界 |
| 相关文档 | [P1 插件管理](manager.md)、[包与分发](package.md)、[manifest](manifest.md)、[插件作者指南](../../docs/plugin-authoring.md)、[管理 API](../server/admin.md)、[客户端扩展](../client/extensions.md)、[隔离与沙箱](../security/sandbox.md)、[部署](../../docs/deploy.md)、[P1 实现记录](../../docs/impl/README.md) |

本文是 P1.5 **curated signed marketplace foundation** 的权威设计。这里的 “商店” 指 **PWA 插件中心（[客户端插件中心](../client/plugin-center.md)）与本机 console 中展示/管理本机已配置受信任静态仓库** 的入口，不是公共插件市场。P1.5 最初位于通用管理页；Wave 2 迁移到独立插件中心，通用“管理”页不再承载插件安装/更新。P1.5 不引入新的运行时信任模型：信任根仍是本机配置的 `[[pluginRepos]]`（HTTPS 索引 + 本地固定的 Ed25519 公钥），代码隔离边界仍是 [隔离与沙箱](../security/sandbox.md) 描述的 P1 同 UID、无 OS 沙箱模型。

## 1. 范围与阶段定位

### 1.1 本阶段包含

- 本地管理员在 `config.toml` 中配置一个或多个 **curated** 静态插件仓库：`repoId`、HTTPS `indexUrl`、一个或多个受信任 Ed25519 公钥。
- 使用仓库内开发工具 `platform-plugin` 生成 Ed25519 仓库密钥、确定性 `.tar.gz` 插件包，以及签名的静态仓库索引 `index.json` / `index.json.sig`。
- `platformd` 的 `pluginmgr` 实时获取并验证仓库索引，通过 `plugins.available` 暴露可选插件摘要，通过 `plugins.install/update/enable/disable/remove/rollback/operation` 执行受信任插件的安装、版本切换与生命周期操作。
- PWA **插件中心**（Wave 2，[plugin-center.md](../client/plugin-center.md)）与**本机 console** 的插件 section：按仓库展示已配置仓库的可用插件，支持搜索、按仓库筛选、展开详情、安装/更新，以及在已安装列表中提供启用/禁用/回滚/移除和更新提示；两者都只调用既有管理员操作。
- 与既有 P1 管理面一致的角色和本地/远程边界：仓库 URL 与公钥永远只由本地配置决定；远端管理员只能引用已有的 `repoId`、`pluginId` 和版本。

### 1.2 本阶段明确不包含

- **公共插件市场**、公共注册表、社区自由提交、社区评分/评论、支付/计费。
- **自动更新**、后台轮询升级、静默替换已安装插件。
- 发布者身份体系、发布者独立签名、举报/下架工作流、仓库管理 UI/CLI。
- **OS 沙箱**、独立 UID、挂载权限、seccomp/AppArmor/cgroup 隔离；这些是开放公共市场前的前置条件。
- 插件包中的 README、截图、图标、发布者主页、分类/标签等展示型元数据。
- 索引防回滚序号、撤销列表、运行时强制 `manifest.permissions`。

### 1.3 为什么公共市场要等沙箱

P1/P1.5 的插件代码与 `platformd` **同 UID** 运行，`manifest.permissions` 只是声明/展示，不是 OS 权限。安装一个插件等价于允许该代码以服务端用户身份执行任意逻辑：它可以读取宿主文件、配置、状态目录，访问 `admin.sock`，并绕过 Host API 直接使用系统能力。当前索引签名只证明“这个仓库的信任根认可这批包”，不证明“包不会危害宿主”。

因此 P1.5 把可安装范围限制在管理员本地明确信任的 curated 仓库。公共市场要接收不受用户本人控制的第三方提交，必须先具备：

- 操作系统级隔离：独立 UID（或等效用户命名空间）、挂载/文件系统授权、默认无网络、最小 capabilities、资源限额；
- 对 `manifest.permissions` 的实际强制执行，而不是只做安装展示；
- 提交/审核/发布者身份/扫描与下架机制；
- 撤销与防回滚能力，以及比当前基础 schema 更完整的元数据。

在这些条件满足前，不能把公共提交的插件作为可安全安装的对象，也不能把工作区 scopes/plugin grants 宣传为对恶意插件的隔离。

## 2. 数据流

```text
插件源码目录
  manifest.json + bin/** + client/**
        │
        │  platform-plugin pack
        ▼
  <id>-<version>.tgz
  （确定性 tar.gz；pack 输出 SHA-256 与字节数）
        │
        │  platform-plugin index（扫描 packages 目录中的 *.tgz）
        ▼
  index.json（schema 1 的原始字节）
  index.json.sig（对该原始字节的 Ed25519 detached 签名）
        │
        │  本地管理员发布到静态 HTTPS 仓库
        ▼
  https://<repo>/.../index.json
  https://<repo>/.../index.json.sig
  https://<repo>/.../<package>.tgz
        │
        │  本机 [[pluginRepos]] 固定 repoId / indexUrl / publicKeys
        ▼
  platformd · pluginmgr
        ├─ plugins.available：实时获取并验证索引，返回摘要；不下载包
        ├─ plugins.list：内置 + 已安装插件
        ├─ plugins.install/update：下载包 → 大小/SHA-256 → 安全解压
        │                        → manifest 与签名索引一致 → 兼容/冲突检查
        │                        → 原子写入 plugin-store → Reconcile
        └─ plugins.operation：查询异步操作状态/阶段/错误
        │
        ▼
  PWA PluginCenter（platform.admin.v1） / 本机 console（admin.sock）
  “已安装/内置” + “插件市场（受信任仓库）” + “任务/健康”
  （PWA 通用 AdminPanel 不再承载插件主流程）
```

关键点：

- **索引实时验证**：当前实现中 `plugins.available`、`plugins.install`、需要访问仓库的 `plugins.update` 都会重新获取索引与签名并验证；`pluginmgr` 不持久缓存索引，`Available` 也不会下载包。后续若增加缓存，仍必须保留签名、repoId、有效期和包哈希校验。
- **远端边界**：远端管理员只能提交已有的 `repoId`、`pluginId`、版本和操作参数。仓库 URL、公钥和本地配置不能由远端传入或修改；管理接口会拒绝未知参数，不会把任意 URL/公钥代理到本地。`plugins.available` 的响应也不包含 package URL。
- **插件中心数据**：PWA 插件中心只读取 `platform.admin.v1` 返回的摘要与状态，不直接访问仓库 URL；需要 `admin` 角色且本机配置 `[admin] remote = true`。本机 console 经 `admin.sock` 身份调用同一 AdminService；本地 CLI 同样经 `admin.sock`。两者不共享 token/会话，也不直接读写 `plugin-store`。
- **安装结果**：安装/更新先写 `plugin-store` 与 catalog，再触发 pluginhost `Reconcile`；失败恢复旧 catalog/旧 active 版本。启用外部插件时，受影响的能力/实例/流按既有 P1 规则明确失效或不可用，不做静默迁移。

## 3. 索引 schema（当前实际支持）

索引是静态 JSON 文档，当前 `schema` 为 `1`。`platform-plugin index` 从插件包的 `manifest.json` 生成它；仓库索引字段名在当前版本冻结。

```json
{
  "schema": 1,
  "repoId": "curated",
  "generatedAt": "2026-12-20T00:00:00Z",
  "expiresAt": "2027-01-19T00:00:00Z",
  "plugins": [
    {
      "id": "dev.example.echo",
      "name": "Echo",
      "summary": "E2E example external plugin",
      "versions": [
        {
          "version": "1.0.0",
          "serverApi": ">=1 <2",
          "capabilities": ["echo.v1"],
          "hostApi": [],
          "permissions": {},
          "package": {
            "url": "echo-1.0.0.tgz",
            "sha256": "lowercase-64-hex",
            "size": 1234
          },
          "clientExtension": {
            "version": "1.0.0",
            "mode": "declarative",
            "entry": "client/extension.json",
            "clientApi": ">=1 <2",
            "hostApi": ["clipboard.write"]
          }
        }
      ]
    }
  ]
}
```

支持字段与语义：

| 字段 | 当前规则 |
|---|---|
| `schema` | 必须为 `1`。未知 schema 拒绝。 |
| `repoId` | 必须与本地 `[[pluginRepos]].repoId` 完全一致；索引内和配置内均不能重复。 |
| `generatedAt` | RFC3339 时间；可用 `platform-plugin index --generated-at` 固定，便于复现构建。 |
| `expiresAt` | RFC3339 时间；必须不早于 `generatedAt`，且当前时间必须早于 `expiresAt`，否则整个仓库视图失败（`plugin.index_expired`）。 |
| `plugins[].id` | 插件 ID；当前索引内唯一；安装/启用时不能是内置插件 ID，不能覆盖内置能力。 |
| `plugins[].name` | 展示名；由索引工具取最高版本 manifest 的 `name`。 |
| `plugins[].summary` | 展示摘要；由索引工具取最高版本 manifest 的 `description`，可为空。 |
| `plugins[].versions` | 非空版本列表。索引工具按语义化版本从高到低写出；版本号唯一。 |
| `versions[].version` | 语义化版本。 |
| `versions[].serverApi` | 服务端 API 兼容范围，如 `>=1 <2`；当前平台服务端 API 版本为 `1`。 |
| `versions[].capabilities` | 能力契约 ID 列表；启用时至少一个；安装/启用时不能与内置插件或其它已启用插件冲突。 |
| `versions[].hostApi` | 该版本声明的服务端 Host API 允许列表；P1 在 Host API 层按它强制执行。 |
| `versions[].permissions` | 声明式权限对象；仅允许 manifest v1 已定义键。当前只用于展示/安装确认，不是 OS 权限。 |
| `versions[].package` | `url`、`sha256`（小写 64 位十六进制）、`size`（字节）；`size` 必须大于 0。三者来自签名索引，安装时用于完整性校验。 |
| `versions[].package.url` | 当前实现允许**相对文件名**（默认，解析到 index 所在目录）或 HTTPS 绝对 URL（`--base-url` 或手工生成）；最终解析结果必须是 HTTPS 且不带 userinfo。 |
| `versions[].clientExtension` | 可选；`mode` 仅 `declarative`/`web`，`entry` 必须在包内 `client/`；还支持 `version`、`clientApi`、`permissions`、`hostApi`。 |
| `versions[].clientExtension.hostApi` | 客户端扩展的受限 Host API（例如 `clipboard.write`）；由客户端宿主按允许列表裁剪。 |

`plugins.available` 返回的是面向客户端的摘要视图，不暴露 package URL：

- 插件级：`repoId`、`pluginId`、`name`、`summary`、`versions`；
- 版本级：`version`、`serverApi`、`capabilities`、`hostApi`、`permissions`、`sha256`、`size`、`compatible`、可选的 `clientExtension`；
- `compatible` 由平台根据当前 `serverApi` 能力本地计算；兼容性不兼容的版本会出现在摘要中，但 UI 禁用安装/更新并显示“serverApi 不兼容”。

当前索引**没有**的字段（后续元数据工作，不要依赖）：README、截图、图标、许可证文件、发布者/主页、更新日志、分类/标签、评分/评论、下载量、弃用标记、撤销标记、发布者独立签名、索引序号/最小版本等。manifest 中的 `license` 字段当前也不会进入索引或商店 UI。`runtime`、`limits` 只存在于包内 manifest，不属于索引摘要。

## 4. 打包、索引、签名与本地信任

### 4.1 开发工具定位

`platform-plugin` 是仓库内的开发/发布辅助命令（`cmd/platform-plugin`），**不包含在平台发布集**中，也不作为已安装的 `platform-plugin` 二进制发布。作者始终在源码仓库中使用：

```text
go run ./cmd/platform-plugin ...
```

发布集只包含 `platformd`、`platform`、`platform-pty`、`platform-fs`、`platform-hostterm`；`admin.sock` 上的插件操作是运行时入口。

### 4.2 `keygen`

```text
go run ./cmd/platform-plugin keygen --out DIR
```

- 生成 Ed25519 密钥对：`DIR/repo.key` 与 `DIR/repo.pub`，并打印公钥。
- `repo.key` 是标准 base64 编码的 32 字节 private seed，文件权限 `0600`；`repo.pub` 是标准 base64 编码的 32 字节公钥，文件权限 `0644`。
- 已存在的 `repo.key` 或 `repo.pub` 不会被覆盖；需要新密钥时使用新目录。
- 私钥只用于 `index` 签名；`platformd` 只读取公钥。私钥不要放进仓库、配置、发布集或服务端。

### 4.3 `pack`

```text
go run ./cmd/platform-plugin pack --source DIR --out FILE.tgz
```

- 源目录只能包含 `manifest.json`、`bin/**`、`client/**`，其余顶层文件/目录会被拒绝。当前没有 README、图标、许可证等附加资源的正式位置。
- 校验 manifest v1、`runtime.command`（包内 `bin/` 下可执行普通文件）、`runtime.workDir`（包内相对目录）和 `clientExtension.entry`（包内 `client/` 资源）。
- 拒绝符号链接/硬链接、设备/FIFO、非普通文件、绝对路径、`..`、越界路径、重复项和超限内容。
- 归档是确定性的：条目按名称排序，uid/gid 归零，mtime 归零，文件模式按可执行位规范为 `0644`/`0755`，目录为 `0755`；相同输入树应产生相同字节和相同 SHA-256。
- 输出通过临时文件 + 原子 rename 写入，并打印 pluginId、version、sha256 与 size。`pack` 是本地作者工具，不负责上传仓库；不要对同一版本重复打包成不同字节后仍沿用旧索引。

大小/结构限制（当前默认）：manifest 最多 256 KiB；压缩包最多 64 MiB；解压后最多 256 MiB；条目最多 4096（含目录）；路径深度最多 16 层。`limits` manifest 字段存在但不改变平台最终上限。

### 4.4 `index`

```text
go run ./cmd/platform-plugin index --packages DIR --repo-id ID --key PRIVATE_KEY_FILE \
  [--out DIR] [--base-url URL] [--expires-days N] [--generated-at RFC3339]
```

- 扫描 `DIR` 下所有 `*.tgz`（不递归），逐个解压并校验包/manifest；同一个 `id + version` 出现两次会拒绝。
- 生成 `schema=1` 索引，并为每个插件写入所有版本；插件 ID 与版本排序稳定。`name`/`summary` 取最高语义化版本 manifest 的 `name`/`description`。
- `package.sha256`/`size` 来自被扫描的实际包字节。
- **包 URL**：默认写相对文件名（如 `echo-1.0.0.tgz`），运行时相对于 `indexUrl` 解析。若包与索引不在同一目录，使用 `--base-url https://host/path` 生成绝对 HTTPS URL；base URL 不能带 userinfo、query 或 fragment。不能依赖客户端提交任意 URL。
- **有效期**：默认 `expiresAt = generatedAt + 30 days`；`--generated-at` 固定生成时间；`--expires-days` 至少 1 天。当前 CLI 没有单独的 `--expires-at` 参数；库层 `IndexOptions.ExpiresAt` 可供内部/测试调用，不改变作者命令面。
- 输出位置默认是 `--packages` 指定目录；`--out` 可改。签名文件固定为同目录的 `index.json.sig`。
- 先写临时文件再替换 `index.json` 与 `index.json.sig` 这一对文件；失败时尽量恢复旧对。重新生成索引（例如改包、改有效期、改 base URL）必须同时重新签名。

签名与验证规则：

- 使用 Ed25519 对 **index.json 的原始字节**签名；`index.json.sig` 是 64 字节 detached 签名，不是 base64/hex 文本。
- 平台从配置的多个 `publicKeys` 中任选匹配的 key 验签；所有已配置 key 都是本地信任根。key 轮换通过本地配置增删公钥完成，不需要远端参与。
- 验签成功后才解析 JSON，并校验 `schema=1`、`repoId`、生成/过期时间、插件/版本字段、权限键、clientExtension 模式/入口和包 URL 解析结果。
- 索引与包完整性不依赖 publisher 独立签名。当前没有发布者签名、没有索引序列号/防回滚；在有效期内重放旧签名索引在协议上不可区分，因此有效期是当前唯一的时效约束。
- 下载包后核对 `size` 与 SHA-256；大小或哈希不符返回 `plugin.hash_mismatch`。下载器只使用 HTTPS，限制重定向次数、超时和最大尺寸；索引大小上限 4 MiB，签名最多 4 KiB，包大小上限 64 MiB。

### 4.5 本地信任根与配置

```toml
[[pluginRepos]]
repoId = "curated"
indexUrl = "https://plugins.example.invalid/index.json"
publicKeys = ["<base64-ed25519-public-key>"]
```

- `repoId` 必须在本地配置内唯一，且与仓库索引内的 `repoId` 一致。
- `indexUrl` 必须是 HTTPS、无 userinfo、无 fragment；当前配置校验不禁止 query，但建议使用稳定的静态文件 URL。
- `publicKeys` 至少一个；配置校验接受 base64（standard/raw/URL-safe、padded/unpadded）编码的 32 字节 Ed25519 公钥。`keygen` 的 `repo.pub` 就是这种 base64 格式；复制时不要带入文件末尾换行。
- 底层 `pluginmgr` 解析器也能识别 hex 公钥，但当前 `platformd` 的配置校验只接受 base64，因此不要让作者依赖 hex 配置。
- 仓库 URL、公钥、repoId 只允许在本地 `config.toml` 中修改，修改后重启 `platformd` 生效。没有仓库管理 UI/CLI；`platform setup` 只保留已有 `[[pluginRepos]]`，不会代用户新增信任根。`platform doctor` 只报告配置的仓库数量和 repoId，不打印 URL/公钥，也不会访问插件仓库或验签。
- 远端管理请求只能传 `repoId`（以及插件 ID/版本）；不能传 `indexUrl`、`publicKeys` 或任意仓库地址。请求解析拒绝未知字段。
- 信任根的含义是：**本地管理员信任“持有对应私钥的人/仓库”所签发的全部内容**。HTTPS 负责传输保护，Ed25519 索引签名负责完整性与来源；两者都不提供运行时隔离。

## 5. PWA 插件中心与本地 console 商店行为

Wave 2 起，PWA 的插件管理由独立的 **PluginCenter**（[plugin-center.md](../client/plugin-center.md)，建议 `client/src/plugin-center/`，选择器/动作/状态以该页为准）承载；工具栏“插件”与首页“插件”入口只在 `welcome.capabilities` 包含 `platform.admin.v1` 时可见（`admin` + `[admin] remote = true`）。通用 **AdminPanel（“管理”）** 仅保留状态（含只读插件计数/健康摘要）、实例、工作区、pluginGrants、设备只读，不再加载 `plugins.list`/`plugins.available`/`jobs.list`，不调用插件 mutating ops，也不呈现插件商店/安装/更新/回滚区域。`client/src/admin/admin-panel.ts` 的旧插件 section 与 `[data-action="admin-plugin-*"]` 在 Wave 2 迁移到 `PluginCenter` 的 `[data-action="plugin-center-*"]`；旧测试必须迁移或明确替换。

本机 console（`platform console [--plugins]`）经回环 console 进程 → `admin.sock` → AdminService 提供同一插件管理集合，并保留本机 root 操作；它是本机管理员界面，不是远程界面，不能从 Tailscale/LAN 访问。PWA 插件中心、本机 console、CLI `platform plugins` 语义一致，共享 AdminService/pluginmgr 的授权/错误，不共享 UI 或会话。

本机 console 插件 section 的 `--plugins` 仅初始聚焦该 section；不新增 listener/route/仓库编辑。细节见 [服务端管理面 §6.1](../server/admin.md)。

### 5.0 Wave 2 人机交互补充

- 插件中心是 PWA 全屏 overlay，不是布局 View，也不是服务端插件；不写 `LocalLayoutStore`。
- 分区：已安装、插件市场（受信任仓库）、任务/健康；市场顶部固定“只安装本地配置的受信任 curated 仓库”“同 UID/无 OS 沙箱”警告，以及只读禁用占位“公共插件市场未开放（需要 OS 沙箱/独立 UID）”。
- 搜索/仓库筛选/详情/更新徽标/一键安装更新/轮询与本地 console 的现有商店功能保持一致；不显示仓库 URL/公钥输入、仓库管理按钮或假元数据。
- 成功完成 mutating 插件操作后显示“插件变更需重新连接/刷新后对当前 PWA 连接生效”提示（`welcome.capabilities` 是连接快照）；不自动重连/重启。operator 无插件中心入口；只读发现延期。

### 5.1 页面结构

- 顶部固定提示：插件与服务端用户同 UID 运行，没有 OS 沙箱；只安装受信任签名仓库插件；配对、角色/撤销、工作区根路径/创建删除、仓库公钥仅本机管理。
- “已安装/内置”区域：展示内置插件与已安装外部插件，包括启用状态、健康/失败、来源、active/previous 版本、能力、错误码，以及可用的操作按钮。
- “插件商店（受信任仓库）”区域：展示 `plugins.available` 汇总的仓库插件；按仓库分组；顶部有搜索框、仓库筛选器和计数。

### 5.2 搜索与仓库筛选

- 搜索为纯客户端过滤，匹配插件 ID、展示名、摘要，大小写不敏感；输入即时过滤，不触发新的仓库请求。
- 仓库下拉以 `repoId` 为选项，并带仓库内插件数量；“全部仓库”显示可用插件总数。
- 若当前选中的仓库已不在返回结果中，UI 会回退到“全部仓库”。
- 没有可用插件时提示“无可用插件（检查本机 [[pluginRepos]] 配置）”；过滤无结果时提示“没有匹配的插件”。
- 插件中心在打开、手动“刷新”或插件操作完成后重新请求仓库摘要；它没有后台定时刷新，也不会自动安装/更新。本机 console 同样只在加载/刷新/操作后读取。

### 5.3 徽标与详情

- 可用插件卡片徽标包含：仓库、能力数量（跨版本去重计数）、兼容状态（兼容/部分不兼容/不兼容/无版本；任一版本不兼容、部分兼容或全部不兼容对应不同提示）、是否已安装及 active 版本、更新可用/可切换版本提示、客户端扩展模式。
- 已安装外部插件可显示“更新可用 `<version>`”或“可切换版本 `<version>`”徽标；目标取自可用仓库中最高兼容且不同于当前 active 的版本。内置插件显示“内置只读”。
- “详情”展开后按版本列出：`serverApi`、`capabilities`、`hostApi`、`permissions`、`clientExtension`（结构化展示）、package SHA-256 与 size；并明确说明 permissions 只是声明、同 UID、无 OS 沙箱、仓库信任来自本地配置。
- 当前详情没有 README、截图、图标、许可证、发布者、更新日志或分类字段。

### 5.4 安装、更新与已安装操作

- 对**未安装**插件，每个版本行提供安装；默认可勾选“安装后启用”。不兼容版本禁用安装按钮并显示 `serverApi 不兼容`。安装调用 `plugins.install {repoId, pluginId, version, enable}`。
- 对**已安装**插件，不同版本行提供“更新”，已安装插件的卡片也提供指向最高兼容目标的“更新”；调用 `plugins.update {pluginId, version, repoId}`。插件中心的启用/禁用按钮作用于当前 `activeVersion`；CLI 的 `plugins.enable` 可显式指定已安装版本。
- 已安装外部插件卡片提供“启用/禁用”、有 `previousVersion` 时的“回滚到 previousVersion”、以及“移除”；内置插件只显示只读说明，不提供这些操作。
- 所有变更操作按钮在操作进行中禁用；插件中心/console 轮询 `plugins.operation`（默认每 250ms，最多约 120 秒），展示 operation ID、状态、阶段、插件、版本、错误码/消息，完成后刷新相关区；操作失败显示错误。成功后 PWA 显示重连提示，console 不需要 PWA 的 welcome 快照提示。
- 更新/禁用/移除会触发 pluginhost `Reconcile`；现有实例、流和客户端扩展 View 按 P1 规则失效或显示不可用，不会静默切换。插件中心/console 不假装热切换或迁移活动实例。

### 5.5 内置插件与本地专属项

- 内置插件（P1 当前为 `pty`、`fs` 和可选 `hostterm`）是只读 catalog 项：不可安装、覆盖、启用/禁用、移除或回滚；其能力不能被外部插件声明，安装时会被能力冲突检查拒绝。插件中心/console 不向它们显示操作按钮。
- 设备配对、角色/撤销、工作区根路径/默认/创建/删除、仓库信任根（URL/公钥）仍是本地专属管理操作；插件中心/console 没有仓库编辑入口，仓库 URL/公钥只在本机 config/管理员操作。PWA 远程管理只允许已有工作区 label/scopes/enabled 更新、plugin grants 和插件生命周期操作；本机 console 保留本地 root 能力但不新增仓库 URL/公钥输入。
- 插件中心/console 所有服务端字符串均以文本/DOM 渲染，不插入任意 HTML；商店卡片与详情同样不执行仓库提供的脚本。

## 6. 测试与验收链

### 6.1 单元/集成覆盖

- `internal/pluginmgr/pack_test.go`：确定性打包、路径/文件类型/可执行性/大小限制、索引生成与签名、过期索引、`--base-url`/相对 URL 等。
- `internal/pluginmgr/repository_test.go`：索引签名、公钥/多 key、repoId/schema/过期、坏 JSON/坏字段、哈希/大小、包 URL 解析等。
- `internal/pluginmgr/manager_test.go`、`integration_test.go`：安装/更新/启用/禁用/移除/回滚、失败恢复、能力冲突、`Available` 与真实外部进程链路（测试中把真实二进制打成包并安装）。
- 管理面与 CLI 测试覆盖 `plugins.available/install/...`、操作轮询和本地/远程边界；插件中心客户端单元测试覆盖商店搜索/仓库筛选/徽标/更新提示/内置只读、公共市场占位、重连提示与实际调用；AdminPanel 测试须覆盖不再调用 plugins/jobs/旧 `admin-plugin-*` 动作。本机 console Go 测试覆盖 `/api/admin` 插件 op 与 `--plugins`。

### 6.2 真实链路 E2E（当前）

`client/e2e/global-setup.ts` 构造一个真实签名静态仓库，`client/e2e/pwa.spec.ts` 走商店 UI：

1. 构建 `examples/plugins/echo` 为 `dev.example.echo`（声明式扩展）和 `dev.example.web`（web 扩展，使用 `-ldflags -X` 改写默认 ID/能力）。
2. 用 `tar` 生成 `.tgz` 包，计算 SHA-256；用 Node `crypto` 生成 Ed25519 密钥并对索引字节签名；写入 `index.json` 与 `index.json.sig`。
3. 通过 E2E 的 TLS 反代在 `/plugin-repo/` 提供索引与包；平台配置本地 `[[pluginRepos]]`、`[admin] remote = true`，并以 `SSL_CERT_FILE` 让 `platformd` 信任测试证书。
4. 测试先通过本地 CLI `platform plugins available` 验证签名仓库摘要，再由配对为 admin 的浏览器设备打开 **插件中心**（工具栏“插件”/首页“插件”），搜索/安装 echo、web 插件，验证安装操作成功、插件中心刷新/重连提示、客户端扩展列表与 declarative/web 扩展视图；管理页仍可打开但不含插件安装/更新区。

注意事项：

- 该 E2E 仓库是**手工/测试生成的**（Node + tar），不是 `platform-plugin` 工具产物；`platform-plugin` 的 pack/index/keygen 行为主要由 Go 测试覆盖。验收 `platform-plugin` 本身时应运行对应 Go 测试和作者的命令链。
- E2E 使用 openssl 生成的自签名证书（SAN `localhost`/`127.0.0.1`）和 `tls-proxy.mjs`；Playwright 忽略 HTTPS 错误，`platformd` 通过 `SSL_CERT_FILE` 信任仓库证书。这不是生产 TLS 方案，也不代表平台提供自签名证书或 `platformd` 跳过证书验证。生产应使用受信任的 HTTPS（例如部署文档中的 Tailscale HTTPS 入口或受信任的静态 HTTPS 主机）。
- E2E 不替代真实主机的长期证书信任、远端网络策略或外部 Android/真机验证；这些仍按部署文档的边界处理。

### 6.3 手工验收链（建议）

1. 用 `platform-plugin keygen` 生成密钥；用 `pack` 生成至少一个包；用 `index` 生成并签名 `index.json`/`index.json.sig`；通过 HTTPS 静态服务器提供同一目录。
2. 本地配置 `[[pluginRepos]]` 后重启 `platformd`；`platform doctor` 确认配置被识别（它不访问仓库验签）。
3. `platform plugins available --repo curated` 成功列出插件，证明索引下载、签名、repoId、有效期与包 URL 解析均通过。
4. 通过 CLI（`--wait`）、本机 console 或 PWA 插件中心安装/启用插件；`platform plugins list` 中看到来源、active 版本与健康状态。
5. 发布第二个版本并重新 `pack`/`index`/部署；在 UI 中看到更新提示，执行 update 并验证旧版本保留/可回滚；执行 rollback/remove 验证操作结果与受影响的实例/流提示。
6. 检查插件中心提示：同 UID、无 OS 沙箱、permissions 仅展示、内置只读、仓库配置仅本机；operator 无插件中心入口，公共市场只有禁用占位。
7. 安全负向验收：错误公钥、修改后的索引字节、过期索引、哈希不符的包、错误 repoId、非 HTTPS URL、额外顶层文件、非可执行 command 均应被拒绝，且不留下半安装状态。

## 7. 当前限制

- 没有 README、截图、图标、发布者主页、许可证展示或分类/标签等商店元数据；索引也不包含这些字段。包顶层只允许 manifest.json/bin/client，不能随意增加展示资源。
- 没有公共注册表/公共市场、社区提交、评论、评分、支付、发布者身份或独立发布者签名；Wave 2 插件中心只提供禁用的公共市场占位，无假按钮/假数据。
- operator 的只读插件发现/浏览未实现（Wave 2 仅 admin+remote 可见插件中心）；需要单独协议/策略，不复用放宽的 `platform.admin.v1`。
- 没有自动更新/后台升级；更新必须由管理员在 CLI、本机 console 或 PWA 插件中心显式触发。
- 没有仓库管理 UI/CLI；新增/删除/轮换仓库仍需本地编辑配置并重启。`platform doctor` 只做本地配置/状态诊断，不验证仓库。插件中心与 console 均无 URL/公钥输入。
- 没有 OS 沙箱、独立 UID 或挂载权限；`manifest.permissions` 只展示，不能作为安全隔离承诺。安装插件等于授予服务用户代码执行权限。
- 没有远端撤销/下架机制、索引序号/防回滚、发布者 key 撤销、仓库健康检查或自动重试。索引过期是当前唯一时效边界；已安装插件不会因仓库索引过期而被自动移除/停用。
- 索引当前每次查询实时获取，无持久缓存；`plugins.available` 任一已配置仓库验签/过期/下载失败都会使该次汇总失败。没有自动刷新已打开的扩展视图；安装/禁用/更新后需要重新连接、刷新或按现有轮询策略感知。PWA 插件中心因此只显示重连提示，不自动重连。
- 包安装后不提供跨重启的持久业务数据；运行时插件数据目录仍按 P1 临时数据语义处理。

## 8. 未来（公共市场的前置工作）

以下均为后续阶段工作，不属于 P1.5，当前没有对应 flag/字段/API：

1. **运行时隔离**：独立 UID/用户命名空间、只读根、seccomp/AppArmor、cgroup 限额、受限挂载/网络；`manifest.permissions` 在运行时强制。`runtime.type=container` 不可用时对不受信任插件 fail closed，不回退到同 UID 模式。
2. **提交与审核**：发布者身份/签名、提交入口、人工/自动审核、依赖与许可证扫描、SBOM、恶意行为检测、举报/下架、策展白名单与版本发布流程。
3. **撤销与防回滚**：索引序号/单调版本、撤销列表、最小允许版本、发布者 key 轮换/撤销、签名元数据与时间戳；需要明确旧索引重放策略。
4. **商店元数据 schema**：README、图标、截图、许可证、发布者、主页、更新日志、分类/标签、弃用标记、兼容性或最小平台版本、包/内容证书等，并保持向后兼容的 schema 演进。
5. **仓库管理**：本地/远程仓库配置、添加/删除/轮换、索引缓存与失败诊断、仓库健康状态。远程仍不得直接提交 URL/公钥，除非经过新的本地信任确认流程。
6. **可选产品能力**：自动更新（需明确用户同意/回滚策略）、评分评论、支付/计费、多仓库优先级/镜像、发布者独立签名；这些都不应绕过本地信任根和运行时隔离。

## 9. 实现现状与文档对齐

以下早期措辞已在 2026-12-20 同步为本页/代码一致：

1. `plugins.available` 不做持久索引缓存；每次查询实时下载、验签并校验有效期（`pluginmgr.Available`），任一已配置仓库失败会使该次汇总失败。
2. `package.url` 支持相对路径（按 `indexUrl` 解析为 HTTPS，默认由 `platform-plugin index` 生成相对文件名）或显式 HTTPS 绝对 URL（`--base-url`），均拒绝 userinfo；配置的 `indexUrl` 仍必须是 HTTPS。
3. `[[pluginRepos]].publicKeys` 在 `platformd` 配置校验中只接受 base64 编码的 32 字节 Ed25519 公钥；底层仓库解码器虽兼容 hex，但不能绕过配置校验。`platform-plugin keygen` 输出 base64 `repo.pub`。
4. P1.5 包顶层只允许 `manifest.json`/`bin/`/`client/`；索引没有 README/图标/截图/许可证展示元数据，`pack` 会拒绝这些顶层文件；未来商店元数据见 §8。
5. P1 `web` Extension 使用 sandbox opaque iframe + 受限 postMessage bridge，不引入短时 token；未在 P1 实现 token 生命周期。
6. 当前 E2E 的签名仓库仍由 Node `crypto` + `tar` 手工生成；`platform-plugin` 自身由 Go 单测/CLI smoke 与真实 Manager 安装测试覆盖，后续可把 E2E 仓库生成切换为该工具。
