# 插件作者指南：从 echo 示例到受信任签名仓库（P1）

| 项目 | 内容 |
|---|---|
| 状态 | P1/P1.5 作者指南（2026-12-20） |
| 日期 | 2026-12-20 |
| 适用 | manifest v1、确定性插件包、Ed25519 签名静态仓库、本地 `[[pluginRepos]]`、PWA 管理页“插件商店” |
| 相关文档 | [插件管理规范](../design/plugins/manager.md)、[商店（P1.5）](../design/plugins/marketplace.md)、[manifest v1](../design/plugins/manifest.md)、[包与分发](../design/plugins/package.md)、[客户端扩展](../design/client/extensions.md)、[部署](deploy.md)、[隔离与沙箱](../design/security/sandbox.md) |

本指南面向要编写、打包、签名和安装外部插件的作者。示例使用仓库中的 [`examples/plugins/echo`](../examples/plugins/echo/main.go)，分别构造 `dev.example.echo`（declarative 客户端扩展）和 `dev.example.web`（web 客户端扩展）。读完应能在本机配置一个受信任 HTTPS 仓库，在 CLI 和 PWA 管理页安装、更新、回滚、移除插件。

> **先记住两个边界**
>
> 1. `platform-plugin` 是仓库内的**开发者工具**，不在平台发布集中，也没有随发布集安装的二进制。以下命令始终用 `go run ./cmd/platform-plugin ...`。
> 2. P1 插件与 `platformd` **同 UID 运行，没有 OS 沙箱**；`manifest.permissions` 只是声明/展示。安装任意插件等价于允许其以服务用户权限执行代码。只配置你信任的 curated 仓库；不要配置来源不明的仓库。

> 插件可调用的平台 Host API（会话、工作区、实例、流、Web 应用注册）见 [host-api.md](host-api.md)；插件开发总览见 [plugin-development.md](plugin-development.md)。

## 1. 前置条件

- 在仓库根目录执行命令，具备 Go 工具链；`go run ./cmd/platform-plugin` 能直接运行。
- 已按 [用户级部署](deploy.md) 构建/安装平台，`platformd` 正常运行，`platform` CLI 可通过 `admin.sock` 访问本地管理面。
- 本地配置文件通常为 `~/.config/platform/config.toml`，权限 `0600`。仓库信任根只能在这里改，改后重启 `platformd` 生效。
- 本地管理员可以执行 `platform plugins ...`；它经 `admin.sock` 调用与远程管理相同的 AdminService。**PWA 管理页**还要求本机配置 `[admin] remote = true`，并用 `platform pair --admin` 配对一个 admin 设备（见 5.3 节）。
- 当前平台服务端 API 版本为 `1`；本文示例使用 `serverApi: ">=1 <2"`。平台不兼容的版本不会被启用，也不会静默降级。
- 不需要安装 `platform-plugin`；发布集只包含 `platformd`、`platform`、`platform-pty`、`platform-fs`、`platform-hostterm`。

## 2. 插件包布局与 manifest v1

当前包是一个普通 `.tar.gz`，且**顶层只允许**以下内容：

```text
manifest.json
bin/<executable>
client/...                 # 可选；客户端扩展资源
```

`pack` 会拒绝其他顶层文件/目录（包括 README、图标、许可证文件），也会拒绝符号链接、硬链接、设备/FIFO、绝对路径、`..`、越界路径、重复项和超限内容。`runtime.command` 必须是包内 `bin/` 下的可执行普通文件；`clientExtension.entry` 必须在 `client/` 下。

`manifest.json` 的 v1 字段：

| 字段 | 必填 | 说明 |
|---|---|---|
| `manifestVersion` | 是 | 必须为 `1` |
| `id` | 是 | 稳定、全局唯一的插件 ID；不要使用内置插件 ID（如 `pty`/`fs`/`hostterm`） |
| `name` | 是 | 展示名 |
| `version` | 是 | 语义化版本；任何包内容变化都应升版本 |
| `description` | 否 | 摘要；索引工具的 `summary` 取自最高版本的该字段 |
| `license` | 否 | 许可证标识；当前不会进入索引/商店详情 |
| `serverApi` | 是 | 平台服务端 API 兼容范围，例如 `>=1 <2` |
| `capabilities` | 否 | 能力契约 ID 列表；**启用时至少一个**；不能声明内置能力或平台保留能力 |
| `runtime` | 是 | 当前必须 `type: "process"`；见下 |
| `permissions` | 是 | 权限声明对象；可为 `{}`；只允许 manifest v1 定义的键 |
| `hostApi` | 否 | 服务端 Host API 允许列表；未声明的调用会被拒绝；不调用可写 `[]` |
| `limits` | 否 | 预留字段；当前不覆盖平台最终上限 |
| `clientExtension` | 否 | 客户端扩展声明；P1 只支持 `mode: "declarative"` 或 `"web"` |

`runtime` 的关键规则：

- `type` 必须是 `process`；`container` 等运行时不是 P1 能力。
- `command` 是包内相对路径，必须在 `bin/` 下且为可执行文件；宿主直接 exec，不经 shell/PATH。
- `args` 是字符串数组；宿主会在 manifest `args` 之后追加 `--socket` 和 `--data-dir`，插件必须解析这两个参数（echo 示例用 `flag` 解析）。
- `workDir` 可选，必须是包内相对目录。
- `env` 只允许 manifest 显式列出的变量；外部插件不继承完整宿主环境（实现会额外保留 `PATH`/`TZ` 等安全默认值）。不要把 secret 依赖为继承环境变量。
- 插件收到的 `--data-dir` 是临时运行时数据目录，当前不提供跨重启持久业务数据；不要把唯一状态只放在这里。

`capabilities`：

- 能力 ID 是契约 ID（如 `echo.v1`），不是插件 ID；最后一段是 `vN` 主版本。`platform.v1`、`platform.admin.v1` 为平台保留。
- 外部插件不能提供内置插件已有的能力；启用时与其它已启用插件的能力冲突会返回 `plugin.capability_conflict`。
- 插件握手时实际报告的能力集合必须与 manifest/索引完全一致，不能少报或多报。

`hostApi`：

- 需要调用的服务端 Host API 分组或方法（如 `session.get`、`instances`、`streams`）必须列出；没有需求时用 `[]`。
- P1 会在 Host API 分发层按插件 ID + 允许列表强制检查；未声明调用返回 `permission.denied`。
- 服务端插件示例 `echo` 不使用 Host API，因此 manifest 中为 `[]`。

`permissions`：

- 只允许 `filesystem`、`devices`、`network`、`clipboard`、`screenCapture`、`inputInjection`、`persistentStorage`；未知键会拒绝 manifest。
- **P1 中这些只是声明和安装展示，不是 OS 权限隔离**。真正强制的是能力归属、Host API 允许列表、实例/流归属和平台控制面约束。
- 客户端扩展的 `hostApi`/`permissions` 只影响客户端扩展宿主；当前 echo 示例使用 `clipboard.write` 演示受控复制。不要依赖扩展权限绕过服务端权限。

`clientExtension`：

- `mode` 仅 `declarative`/`web`；`webview`/`native` 在 P1 被拒绝。
- `entry` 必须在 `client/` 下；资源必须是包内自包含文件，不能依赖任意远程脚本。
- 可选字段包括 `version`、`clientApi`、`permissions`、`hostApi`。客户端宿主按 `hostApi` 允许列表裁剪（例如 `clipboard.write`）。
- `declarative` 只渲染白名单组件；`web` 是自包含 HTML，在受限 iframe 中运行。模式与宿主规则见 [客户端扩展](../design/client/extensions.md)。

manifest 的未知顶层字段会被忽略并记录 warning；未知权限键、未知 `runtime.type`、未知/不支持的 `clientExtension.mode` 不会猜测启用，而是拒绝/禁用。

## 3. 一步步构造 echo 示例

以下命令均在仓库根目录执行。先建立作者工作目录；`dist/` 已被仓库忽略，可用于本地测试产物。插件源目录只放 `manifest.json`、`bin/`、`client/`。

```bash
mkdir -p \
  dist/plugin-src/echo/bin dist/plugin-src/echo/client \
  dist/plugin-src/web/bin dist/plugin-src/web/client \
  dist/plugin-repo
```

### 3.1 构建服务端插件二进制

`dev.example.echo` 使用 echo 示例的默认 `pluginID`/能力：

```bash
go build -o dist/plugin-src/echo/bin/plugin ./examples/plugins/echo
```

`dev.example.web` 由同一份最小源码用 `-ldflags -X` 改写默认值，与 E2E 的做法一致：

```bash
go build \
  -ldflags "-X main.pluginID=dev.example.web -X main.pluginVer=1.0.0 -X main.capability=web.v1" \
  -o dist/plugin-src/web/bin/plugin ./examples/plugins/echo
```

echo 插件实现 `pluginkit.Plugin`（ID/版本/能力/Init/请求处理等），用 `pluginkit.Serve` 提供本地 RPC；它要求 `--socket` 和 `--data-dir`，与宿主追加的参数匹配。更复杂的插件可参考 `pkg/pluginkit` 与 [插件管理规范](../design/plugins/manager.md)。

### 3.2 写 `dev.example.echo` 的 manifest 与 declarative 扩展

```bash
cat > dist/plugin-src/echo/manifest.json <<'EOF'
{
  "manifestVersion": 1,
  "id": "dev.example.echo",
  "name": "Echo",
  "version": "1.0.0",
  "serverApi": ">=1 <2",
  "capabilities": ["echo.v1"],
  "runtime": { "type": "process", "command": "bin/plugin", "args": [] },
  "permissions": {},
  "hostApi": [],
  "clientExtension": {
    "version": "1.0.0",
    "mode": "declarative",
    "entry": "client/extension.json",
    "clientApi": ">=1 <2",
    "hostApi": ["clipboard.write"]
  }
}
EOF

cat > dist/plugin-src/echo/client/extension.json <<'EOF'
{
  "schemaVersion": 1,
  "title": "Echo 扩展",
  "blocks": [
    { "type": "heading", "text": "Echo 扩展" },
    { "type": "text", "text": "由签名插件包提供声明的静态界面；不执行内联 HTML。" },
    { "type": "list", "items": ["客户端只渲染白名单组件", "复制文本需要 clipboard.write 授权"] },
    { "type": "table", "columns": ["插件", "能力"], "rows": [["dev.example.echo", "echo.v1"]] },
    { "type": "status", "text": "Extension host OK", "tone": "info" },
    { "type": "button", "label": "复制示例文本", "action": { "type": "copyText", "text": "echo-extension-copy" } }
  ]
}
EOF
```

### 3.3 写 `dev.example.web` 的 manifest 与 web 扩展（可选）

```bash
cat > dist/plugin-src/web/manifest.json <<'EOF'
{
  "manifestVersion": 1,
  "id": "dev.example.web",
  "name": "Web Demo",
  "version": "1.0.0",
  "serverApi": ">=1 <2",
  "capabilities": ["web.v1"],
  "runtime": { "type": "process", "command": "bin/plugin", "args": [] },
  "permissions": {},
  "hostApi": [],
  "clientExtension": {
    "version": "1.0.0",
    "mode": "web",
    "entry": "client/index.html",
    "clientApi": ">=1 <2",
    "hostApi": ["clipboard.write"]
  }
}
EOF

cat > dist/plugin-src/web/client/index.html <<'EOF'
<!doctype html>
<html><head><meta charset="utf-8"><title>Web Demo</title>
<style>body{font-family:system-ui;padding:1rem}h1{font-size:1.2rem}</style></head>
<body><h1>Web 扩展</h1><p id="status"></p><button id="copy">复制</button>
<script>
document.getElementById('status').textContent = 'WEB-EXTENSION-READY';
document.getElementById('copy').addEventListener('click', function () {
  parent.postMessage({type: 'platform.extension.copyText', text: 'web-extension-copy'}, '*');
});
</script></body></html>
EOF
```

这两个包分别对应 E2E 的 `dev.example.echo` 与 `dev.example.web`。`examples/plugins/echo/main.go` 中默认 `pluginID`/`pluginVer`/`capability` 可被 `-ldflags -X` 覆盖；如果你复制源码另作插件，记得同时修改 manifest 与构建参数，使 ID、版本、能力一致。

### 3.4 生成仓库签名密钥

```bash
KEYDIR="$HOME/.config/platform-plugin/keys"
go run ./cmd/platform-plugin keygen --out "$KEYDIR"
cat "$KEYDIR/repo.pub"
```

- 生成 `repo.key`（标准 base64 的 32 字节 Ed25519 seed，`0600`）与 `repo.pub`（标准 base64 公钥，`0644`）。
- `keygen` 不会覆盖已存在的 key 文件；已经有密钥时请换新目录，或复用现有密钥。
- `repo.pub` 文件末尾有一个换行；写入配置的字符串里不要带换行。
- 生产环境的 `repo.key` 应离线保管，不要放在运行 `platformd` 的主机、仓库、发布集或配置文件里。`platformd` 只需要公钥。

### 3.5 打包

```bash
go run ./cmd/platform-plugin pack \
  --source dist/plugin-src/echo \
  --out dist/plugin-repo/echo-1.0.0.tgz

go run ./cmd/platform-plugin pack \
  --source dist/plugin-src/web \
  --out dist/plugin-repo/web-1.0.0.tgz
```

`pack` 会打印每个包的 `pluginId`、`version`、`sha256`、`size`。同一份源目录重复打包应得到相同字节；不要先打包、改包、再拿旧索引继续发布。

### 3.6 生成并签名索引

```bash
go run ./cmd/platform-plugin index \
  --packages dist/plugin-repo \
  --repo-id curated \
  --key "$KEYDIR/repo.key" \
  --expires-days 30
```

- 扫描 `dist/plugin-repo/*.tgz`，生成 `index.json` 与 `index.json.sig`（默认写回 `--packages` 目录）。
- 默认包 URL 是相对文件名（`echo-1.0.0.tgz`），会相对于 `indexUrl` 解析；因此 `index.json`、`index.json.sig` 和 `.tgz` 必须由同一个仓库目录提供。
- 包与索引分目录时使用 `--base-url`：

  ```bash
  go run ./cmd/platform-plugin index \
    --packages dist/plugin-repo \
    --repo-id curated \
    --key "$KEYDIR/repo.key" \
    --base-url https://plugins.example.invalid/packages
  ```

  `--base-url` 必须是 HTTPS，不能带 userinfo、query 或 fragment；它会为每个包生成绝对 URL。索引与签名仍由 `indexUrl` 指向。
- 默认过期时间 = `generatedAt + 30 天`；`--expires-days` 最小为 1；可用 `--generated-at RFC3339` 固定生成时间以便复现。当前 CLI 没有单独的 `--expires-at` 参数。
- 索引输出是原始字节，签名是对这串原始字节的 64 字节 detached Ed25519 签名；之后不要改写 `index.json` 的格式或空白，否则签名失效。

## 4. 提供 HTTPS 仓库并配置本地信任

### 4.1 静态 HTTPS 仓库

把 `dist/plugin-repo/` 中的 `index.json`、`index.json.sig` 和所有 `.tgz` 以静态文件方式通过 HTTPS 提供。要求：

- `indexUrl` 是 HTTPS，不能带 userinfo/fragment；
- 签名文件位于 `indexUrl` 路径后加 `.sig`（例如 `.../index.json` → `.../index.json.sig`）；
- 使用默认相对包 URL 时，包与索引位于同一路径；使用 `--base-url` 时，包位于该 HTTPS 前缀下；
- 重定向次数、响应大小和超时都有限制；仓库应返回正常的 200 和完整字节，不要对包做额外压缩/改写；
- `platformd` 必须信任仓库的 TLS 证书。生产环境应使用受信任 CA 签发的 HTTPS 静态主机（或部署环境已有的受信任 HTTPS 方案），不要使用自签名证书或明文回退。

**本地测试（E2E 使用的 TLS 方式）**：仓库 E2E 使用 openssl 自签名证书和 `client/e2e/support/tls-proxy.mjs` 提供 `/plugin-repo/`，并由 `platformd` 通过 `SSL_CERT_FILE` 信任该证书：

```bash
mkdir -p dist/repo-tls
openssl req -x509 -newkey rsa:2048 -nodes \
  -keyout dist/repo-tls/localhost.key \
  -out dist/repo-tls/localhost.crt \
  -days 2 \
  -subj '/CN=localhost' \
  -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1'

E2E_TLS_PORT=18443 E2E_BACKEND_PORT=8787 \
E2E_KEY="$PWD/dist/repo-tls/localhost.key" \
E2E_CERT="$PWD/dist/repo-tls/localhost.crt" \
E2E_PLUGIN_REPO="$PWD/dist/plugin-repo" \
node client/e2e/support/tls-proxy.mjs
```

此时仓库 URL 为 `https://localhost:18443/plugin-repo/index.json`。这个反代会把 `/plugin-repo/` 当作静态仓库，其余路径代理到 `E2E_BACKEND_PORT`（示例设为 platformd 的 8787；仅测仓库时不使用其余路径也可以）。要让 `platformd` 信任这个自签名证书，需要以 `SSL_CERT_FILE` 启动/环境注入；E2E 的 Playwright 还设置了 `ignoreHTTPSErrors`。**这是测试方案，不是生产部署方案**；生产环境不要依赖自签名证书、`ignoreHTTPSErrors` 或关闭证书校验。浏览器访问 PWA 时仍需信任 platformd 自身的 HTTPS 入口；仓库证书只需 platformd 信任（浏览器不直接请求仓库）。

### 4.2 本地 `[[pluginRepos]]`

在 `~/.config/platform/config.toml` 中加入（或合并到已有的 `[[pluginRepos]]`）：

```toml
[[pluginRepos]]
repoId = "platform"
indexUrl = "https://localhost:18443/plugin-repo/index.json"
publicKeys = ["<把 cat $KEYDIR/repo.pub 的结果原样粘入，去掉换行>"]
```

注意：

- `publicKeys` 至少一个、每个都是 base64 编码的 32 字节 Ed25519 公钥；支持 standard/raw/URL-safe base64。配置校验当前**只接受 base64**，虽然 `pluginmgr` 低层解析器也识别 hex。
- `repoId` 不能重复，且必须与索引内的 `repoId` 一致；`indexUrl` 必须 HTTPS、无 userinfo/fragment。配置只接受已定义的键；未知键、错误 TOML 或非法 URL/公钥会使 `platformd` 拒绝启动。
- 这是本地信任决定：远端管理请求不能传入 URL/公钥；`platform setup` 只保留已有 `[[pluginRepos]]`，不会添加/修改仓库；当前也没有仓库管理 UI/CLI。
- 改配置后重启 `platformd`，例如：

  ```bash
  systemctl --user restart platform.service
  ```

  如果使用手工启动的 `platformd`，重启该进程即可。改仓库 URL/公钥只有重启后生效；更新已配置仓库的索引内容不需要改配置，但 `platformd` 必须能继续访问仓库并验证签名。

## 5. 验证仓库与安装

### 5.1 先做本地检查

```bash
platform doctor
platform plugins available --repo curated
platform plugins list
```

- `platform doctor` 只做本地诊断：检查配置可加载、`[[pluginRepos]]` 数量/repoId、`plugin-store/catalog.json` 等；它**不访问插件仓库、不验签、不打印 URL/公钥**。
- `platform plugins available --repo curated` 会实际获取索引与签名并校验，成功即证明 HTTPS、签名、repoId、有效期、包 URL 解析等通过。若这里失败，不要继续安装。
- `platform plugins list` 会列出内置和已安装插件；初始应能看到内置插件，外部插件尚未安装。

### 5.2 用 CLI 安装、启用、更新、回滚、移除

安装会同时保存并默认启用；`--wait` 会轮询操作直到成功/失败。安装 `echo` 与 `web`：

```bash
platform plugins install dev.example.echo --repo curated --version 1.0.0 --wait
platform plugins install dev.example.web --repo curated --version 1.0.0 --wait
```

- 如果只想保存而不启用，加 `--no-enable`；之后用 `enable` 启用。`--no-enable` 只做保存；`enable` 仍会拒绝 `serverApi` 不兼容、与内置插件冲突或与其它已启用插件冲突的版本（内置能力冲突在保存时就会被检查）。
- 已安装的插件 ID 不能再次 `install`（返回 `plugin.already_installed`）；要增加版本或切换版本请用 `update`。
- `update` 保留已安装的旧版本，当前 active 变为目标版本；目标版本已安装时是版本切换，未安装时会从仓库下载。

```bash
# 停用/启用（保留包与安装状态）
platform plugins disable dev.example.echo --wait
platform plugins enable dev.example.echo --wait

# 更新：需先把新版本打包、重新 index，并发布 index.json/index.json.sig 与包
platform plugins update dev.example.echo --version 1.0.1 --repo curated --wait
# 或省略版本：从源仓库选择最高兼容版本
platform plugins update dev.example.echo --wait

# 回滚到已安装版本；省略版本则使用 catalog 的 previousVersion
platform plugins rollback dev.example.echo --version 1.0.0 --wait
platform plugins rollback dev.example.echo --wait

# 移除（停止并删除该插件的已安装版本；内置插件不可移除）
platform plugins remove dev.example.echo --wait
```

- 不带 `--wait` 时，变更命令立即返回 `operationId` 与初始操作状态；之后可查询：

  ```bash
  platform plugins operation <operationId>
  ```

- `--wait` 最多等待约 2 分钟并每约 200ms 轮询 `plugins.operation`；失败时在输出中给出操作错误并返回非零。管理页使用自己的轮询（约 250ms，最多约 120 秒）。
- 更新/禁用/移除会停止旧插件实例并使关联实例/流失效；已打开的客户端扩展 View 会变为不可用，需要重新连接/刷新。P1 不做活动实例迁移或零 downtime 切换。
- 内置插件（`pty`、`fs`、可选 `hostterm`）只读：不能安装、覆盖、启用/禁用、回滚或移除，也不能声明它们的能力。
- CLI 默认通过 `admin.sock` 连接运行中的内核。若配置改了 `runtime.dir`，按部署文档设置同一运行目录（例如 `PLATFORM_RUNTIME_DIR=/abs/path` 或 `platform --runtime-dir /abs/path ...`）。这些操作需要 `platformd` 正常运行。

### 5.3 在 PWA 管理页验证

1. 确认设备以 `admin` 角色配对（`platform pair --admin`），且本机配置：

   ```toml
   [admin]
   remote = true
   ```

   然后重启 `platformd`。远程管理默认关闭；普通/operator 设备看不到“管理”入口。仓库配置仍只在本机修改，管理页没有仓库编辑 UI。
2. 打开 PWA，点击工具栏“管理”，滚动到“插件商店（受信任仓库）”；应看到 `curated` 仓库中的 `Echo` 和 `Web Demo`。
3. 用搜索框/仓库筛选查找；展开“详情”核对 `serverApi`、`capabilities`、`hostApi`、`permissions`、package SHA-256/size。
4. 点击“安装”（默认勾选“安装后启用”）并等待操作状态变为成功；已安装列表显示插件及健康状态。
5. 在“扩展”面板打开 Echo 扩展（declarative）与 Web Demo 扩展（web iframe）；如果安装后现有连接还没有刷新扩展列表，重新加载/重连页面后再看。
6. 修改版本号、重新打包/签名/发布新版本后，管理页的已安装插件应出现“更新可用”提示；点击更新/回滚/移除并确认结果与受影响提示。

管理页的商店只显示本机 `[[pluginRepos]]` 的仓库，不会有公共市场、评分/评论或自动更新。

## 6. `platform-plugin` 命令与验证链速查

```text
go run ./cmd/platform-plugin keygen --out DIR
go run ./cmd/platform-plugin pack --source DIR --out FILE.tgz
go run ./cmd/platform-plugin index --packages DIR --repo-id ID --key PRIVATE_KEY_FILE \
  [--out DIR] [--base-url URL] [--expires-days N] [--generated-at RFC3339]
```

接受/执行的验收链：

1. `keygen` → `pack` → `index`（生成并签名 `index.json`/`index.json.sig`）→ HTTPS 静态服务器；
2. 本机 `[[pluginRepos]]` 配置 → 重启 `platformd` → `platform plugins available` 验签；
3. `platform plugins install ... --wait` → `pluginmgr` 下载、校验 SHA-256/size/manifest、写入 `plugin-store`、Reconcile；
4. PWA 管理页（或 CLI）完成安装/更新/回滚/移除；必要时重新连接查看扩展；
5. 对应测试：`go test ./cmd/platform-plugin ./internal/pluginmgr/...` 覆盖工具命令、确定性打包、索引/签名/过期/哈希、安装更新回滚与真实外部进程集成。E2E 的签名仓库由 [`client/e2e/global-setup.ts`](../client/e2e/global-setup.ts) 用 Node `crypto` + `tar` 手工构造，并通过自签名 TLS 反代提供；它验证的是运行时链路和管理页，不是 `platform-plugin` 工具命令本身。E2E 的自签名证书/`SSL_CERT_FILE`/Playwright 忽略 HTTPS 错误都只用于测试。

## 7. 安全边界与信任要求

### 7.1 签名仓库能保证什么

- 索引签名（Ed25519）和包 SHA-256/size 保证：本地信任的公钥所认可的 index 字节没有被替换，以及下载到的包与签名索引声明一致。
- 它不提供运行时隔离，也不证明代码无恶意。索引签名保护的是“策展来源”，不是“代码安全”。
- 当前没有发布者独立签名、没有索引序列号/防回滚、没有撤销/下架机制。一个仍在有效期内的旧签名索引可以被重放，因此摘要/包更新后应及时重新签名并控制 `--expires-days`；不要把过期时间设得过长。

### 7.2 运行插件就是运行代码

- 插件与 `platformd` 同 UID，能访问该 UID 可访问的宿主文件、配置、状态和 `admin.sock`；`manifest.permissions`、工作区 scopes/plugin grants 都不是对该进程的 OS 隔离。
- 只配置信任的仓库和作者。签名仓库不能阻止被核心信任的仓库发布破坏性插件。对公共来源/未审计插件不要给出信任根。
- 安装/更新/启用会重启或停止插件，影响关联实例/流与客户端扩展；在向用户发布前说明这些影响。
- `network`、`filesystem`、`devices` 等声明目前只用于展示/确认和未来策略输入；不要把它们描述成已经强制执行的权限。

### 7.3 私钥与密钥轮换

- `repo.key` 必须离线保管在签名环境，权限 `0600`；不要提交到 git、不要放进发布集或 `platformd` 配置。`platformd` 只需要 `repo.pub`。
- 每个仓库/环境使用独立密钥；需要轮换时先生成新密钥，在本地 `publicKeys` 中同时配置新旧公钥并重启，再用新密钥发布/签名索引，最后从本地配置移除旧公钥。当前不存在远端撤销机制。
- 私钥泄露时，持有者可以签名任意包；应立即停止信任对应公钥并更换密钥。不要依赖索引过期作为即时撤销手段。

### 7.4 索引有效期与重新签名

- 索引过期后，`plugins.available`、`install` 和需要仓库的新版本 `update` 失败（`plugin.index_expired`）；已安装插件的列表、启停、回滚、移除不依赖该索引。
- 更新/重新签名：重新运行 `platform-plugin index`（保留包文件）生成新的 `index.json` 与 `index.json.sig`，发布到原 URL；如果使用了 `--base-url`，确保包路径仍匹配。修改包或索引内容后必须重新签名，否则 `plugin.signature_invalid`。
- 当前没有自动续签/自动刷新；由作者/发布者按有效期维护。HTTPS 静态服务器若缓存索引/签名，可能导致过期或旧签名被继续返回；应为 `index.json`/`index.json.sig` 配置合适的缓存策略（包可按内容寻址/不可变处理）。

### 7.5 版本、API 与包 URL

- `version` 使用语义化版本；同一插件、同一版本或已安装版本不要用不同字节重复发布。当前平台服务端 API 为 1，示例范围 `>=1 <2`；平台升级后不兼容插件不会静默加载。客户端扩展的 `clientApi` 不兼容时，该扩展不会被列出/运行时不会加载（不是服务端插件安装错误）。
- 能力 ID 用带主版本的契约 ID（如 `echo.v1`）；能力/插件握手必须与 manifest 完全一致。
- 包 URL 默认相对索引 URL；要放到其他主机/目录时使用 `--base-url`（HTTPS、无 userinfo/query/fragment）。最终解析结果必须是 HTTPS；不要依赖明文、重定向到非 HTTPS 或客户端指定的任意 URL。`indexUrl` 同样必须为 HTTPS，签名文件固定在同路径加 `.sig`。

## 8. 故障排查

| 现象/错误 | 优先检查 | 处理 |
|---|---|---|
| `platform plugins available` 报 `plugin.signature_invalid` | 是否用了错误公钥；`index.json` 签名后是否被修改；是否发布了旧 `.sig` | 用当前私钥重跑 `index`，同时发布 `index.json` 和 `index.json.sig`；核对 `publicKeys` 与 `repo.pub` 均为 base64 32 字节 |
| `plugin.index_expired` | `expiresAt`、`generatedAt`、平台时钟 | 重新运行 `index`（可调 `--expires-days`），发布新索引/签名；确保时钟同步 |
| `plugin.hash_mismatch` | 包是否在 `index` 之后被改写/重打包；服务器是否返回了不同字节 | 重新 `pack`/`index`；确保发布的 .tgz 与索引 SHA-256/size 对应 |
| `plugin.download_failed` | 网络/防火墙、证书信任、404、URL 前缀、重定向 | 检查 `indexUrl` 与实际文件路径；自签名本地测试需让 `platformd` 信任证书（如 E2E 的 `SSL_CERT_FILE`）；生产用受信任 HTTPS |
| `plugin.invalid_index` | `schema`、`repoId` 是否与配置一致；JSON 是否损坏；重复版本/非法字段 | 用 `platform-plugin index` 重新生成；核对配置 `repoId` |
| `plugin.invalid_manifest` | 必填字段、`runtime.type`、`runtime.command`、权限键、`clientExtension.mode/entry` | 对照 manifest v1 修正；P1 不支持 `webview`/`native` 与未知权限键 |
| `plugin.invalid_package` | 顶层多余文件、`bin/plugin` 是否可执行、是否超限/含符号链接 | 删除多余文件（顶层只留 manifest.json/bin/client）；重新构建并确认可执行；重跑 `pack` |
| `plugin.incompatible` | 服务端 `serverApi` 范围（扩展 `clientApi` 不兼容表现为扩展不出现/不可用） | 改为平台支持的 API 范围（P1 服务端 API 为 1）；不要期望静默降级 |
| `plugin.capability_conflict` | 是否占用内置能力或已被另一个启用插件占用 | 换成新能力；停用旧提供者或先移除冲突插件；内置能力/插件不可覆盖 |
| `plugin.already_installed` | 是否对已安装插件用了 `install` | 用 `update`（或 `rollback`）而不是再次 `install` |
| `plugin.operation_in_progress` | 是否有其它安装/更新/启停/移除操作未完成 | 查询 `platform plugins operation <id>` 或等待；变更操作严格串行 |
| 管理页看不到“管理”或没有商店插件 | 设备是否 admin、`[admin] remote=true`、`[[pluginRepos]]` 是否配置、`plugins.available` 是否失败 | 用 `platform pair --admin` 配对并重启启用远程管理；先让 `platform plugins available` 成功；仓库配置只能本机改 |
| 插件安装成功但 `state` 不健康/启动失败 | 可执行文件、能力握手是否与 manifest 完全一致、调用未声明的 Host API、缺少 `--socket`/`--data-dir` 解析 | 查看 `platform plugins list`/日志/操作错误；用 `pkg/pluginkit` 实现协议并核对 manifest、`hostApi` 与握手集合 |
| CLI 连不上 `admin.sock` | `platformd` 是否运行；`runtime.dir` 是否与 CLI 一致 | 启动服务；按部署文档设置 `PLATFORM_RUNTIME_DIR` 或 `platform --runtime-dir ...` |

## 9. 当前限制与后续

- `platform-plugin` 只是仓库内工具，发布集不提供它；请用 `go run`。
- 包/索引/商店当前没有 README、截图、图标、分类、发布者、许可证展示；包顶层只允许 `manifest.json`/`bin/`/`client/`。
- 没有公共市场、社区提交、评分/评论/支付、发布者身份/独立签名。
- 没有自动更新；没有仓库管理 UI/CLI；没有远端撤销、索引防回滚或索引缓存。
- 没有 OS 沙箱/独立 UID/挂载权限；`manifest.permissions` 只展示。公共市场必须等这些隔离与审核/撤销能力具备后再开放，详见 [商店（P1.5）](../design/plugins/marketplace.md) 和 [隔离与沙箱](../design/security/sandbox.md)。
