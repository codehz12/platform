# 用户级部署（构建 → 安装 → 配置 → systemd → Tailscale → 配对/状态 → 升级/回滚）

本页是操作说明。设计依据见 [部署与运维](../design/plan/deployment.md)、[决策 0002](../design/decisions/0002-pwa-tls-trust.md)；本页不重复设计细节。

P0 形态：**单用户 + 用户级 systemd（`systemctl --user`）+ `loginctl enable-linger`**，`platformd` 只监听回环地址；唯一外部入口是 Tailscale Serve 提供的受信任 HTTPS/WSS（`https://<node>.<tailnet>.ts.net`）。不使用自签名证书、明文或 Funnel 回退；Tailscale 不可用时停下来处理入口，而不是放宽监听或信任。

> 安装/升级脚本不启动、不重启、不启用服务，不执行 `loginctl`/`tailscale`，也不覆盖已有配置或不同的 systemd 单元。

## 1. 构建发布集

在仓库任意 cwd 执行（脚本内部定位仓库根）：

```bash
scripts/build-release.sh
# 可选：--version 0.1.0 --out dist/release-0.1.0 --web-dir client/dist --no-web-build --force
```

- 默认版本 `0.1.0`，输出 `<repo>/dist/release-0.1.0/`（`/dist/` 已加入 `.gitignore`）。
- 默认先在 `client/` 运行 `pnpm build`，把 `client/dist` 复制为 `web/`；`--web-dir DIR` 使用已有构建产物（不再自动构建），`--no-web-build` 使用现有 `client/dist`。
- 八个二进制由同一次源码调用 `go build` 构建：`bin/platformd`、`bin/platform`、`bin/platform-pty`、`bin/platform-fs`、`bin/platform-hostterm`（可选 hostterm 适配器）、`bin/platform-dsh`（受管内置 DSH Web 插件）、`bin/platform-code-server`（受管内置 code-server 插件）、`bin/platform-browser`（Wave 7 语义浏览器受管内置插件）。脚本使用仓库内缓存（`GOCACHE`/`GOMODCACHE`/`GOPATH` 默认在 `.cache/`）与 `$HOME/.local` 下的 Go 工具链，不依赖系统级 Go；`GOTOOLCHAIN=local`。
- 发布集只包含 `bin/`、`web/`、`VERSION`；不打包 `client/node_modules`、客户端源码或测试。
- `VERSION` 是文本清单：`version=<版本>`，随后每个文件一行 `<sha256>  <相对路径>`（`bin/...`、`web/...`），可供完整性校验。
- 输出已存在时默认拒绝；`--force` 才替换同名目录。构建失败会清理临时目录，不清空已有 release。
- 原生 Android 壳的 APK 更新清单 `web/update.json` 不在 `build-release.sh` 中生成，按 §9 用 `scripts/publish-android-update.sh` 发布；该脚本会同步更新 `VERSION`，之后仍可用 `install-release.sh` 安装。

## 2. 安装 / 升级发布集

```bash
scripts/install-release.sh dist/release-0.1.0
# 常用选项：--install-service --install-example-config
# 测试：--prefix "$TMP/prefix"；HOME="$TMP/home" scripts/install-release.sh ...
```

脚本先校验 `VERSION`、`bin/` 七个可执行文件、`web/index.html` 以及清单中全部 SHA-256 和文件集合（缺文件、多未登记文件、哈希不符都拒绝），再复制到临时目录校验后替换。用户级布局（`PREFIX` 默认 `$HOME/.local`）：

```text
$PREFIX/lib/platform/releases/<version>/   发布集（bin/ web/ VERSION）
$PREFIX/lib/platform/current               -> releases/<version>
$PREFIX/bin/platform                       -> $PREFIX/lib/platform/current/bin/platform
$HOME/.config/platform/config.toml         配置（手工编辑；安装脚本默认不写）
$HOME/.config/systemd/user/platform.service systemd 用户单元（仅 --install-service）
```

- **同名 release 已存在**：默认拒绝；`--force` 才替换（先校验新发布集，替换失败恢复旧目录）。**P0 与 P1 发布集当前同为 `0.1.0`**，因此从旧的 P0 `0.1.0` 升级到 P1 必须显式使用 `scripts/install-release.sh --force dist/release-0.1.0`（或先重建为不同版本号），否则 `current` 仍指向旧的 P0 发布集（旧 PWA 没有“已有终端”按钮，也没有 `platform-hostterm`）。
- **`current`**：在 `$PREFIX/lib/platform/` 同目录创建临时符号链接再 `rename` 覆盖，原子切换版本；若 `current` 是普通目录/文件则拒绝。
- **CLI 链接**：指向 `$PREFIX/lib/platform/current/bin/platform`，经 `current` 走升级。若目标已存在且不是指向本平台 `current` 的链接（包括普通文件/目录），默认拒绝；仅 `--force` 替换（目录仍拒绝）。**不会覆盖用户非平台文件**。
- **systemd 单元**：仅 `--install-service` 写入 `$HOME/.config/systemd/user/platform.service`（内容来自 `deploy/platform.service`）。已存在且内容相同则跳过；内容不同默认拒绝，`--force-service` 才先备份到 `platform.service.bak.<时间>.<后缀>` 再替换。自定义 `--prefix` 时会把单元里的 `%h/.local/lib/platform/current` 渲染为实际前缀路径。
- **配置**：默认不写。`--install-example-config` 仅在 `$HOME/.config/platform/config.toml` 不存在时复制 `deploy/config.toml.example`（权限 0600）；已存在则保留并提示，**从不覆盖**。
- 安装结束打印后续步骤（配置、`systemctl --user daemon-reload`/`enable --now`、`loginctl enable-linger "$USER"`、Tailscale Serve、`platform status`/`pair`）；脚本本身不执行这些命令。

## 3. 配置

**推荐先使用交互式配置向导**（无 admin 服务也可运行；安装发布集后执行）：

```bash
platform setup
# 或非交互（仍会校验并写配置）：
platform setup --non-interactive --workspace /home/<user>/workspace \
  --port 8787 --origin https://<node>.<tailnet>.ts.net --start-service
```

`platform setup` 会以提问+默认值方式收集 workspace、端口与 `pwa.origin`（会读取 `tailscale status` 的 DNS 名作为默认）、显示/确认已有的 config、写 0600 文件（覆盖已有配置前先备份为 `.bak.<时间>` 并需确认/`--force`）、校验后再原子替换；它不会写 token/配对码/私钥，也不会自动启用 Tailscale Serve 或 `enable-linger`。若安装了用户级 systemd 单元，它可以询问/按 `--start-service` 执行 `systemctl --user daemon-reload` + `enable --now platform.service`；admin 服务就绪后可询问是否立即生成配对码/二维码。没有 systemd 用户总线或未安装单元时会明确说明并打印后续命令，不把失败当成功。配置完成后可用 `platform doctor` 复核。

如果偏好手工编辑，也可以：

```bash
mkdir -p ~/.config/platform
cp deploy/config.toml.example ~/.config/platform/config.toml   # 不要覆盖已有配置
chmod 0600 ~/.config/platform/config.toml
```

编辑 `~/.config/platform/config.toml`：

- 替换 `pwa.origin` 的 `<node>.<tailnet>.ts.net` 占位，使其与实际浏览器访问的 HTTPS 源**完全一致**（`https://`、无路径/尾斜杠）。主机名变化会让旧 IndexedDB 设备密钥不可用，需要撤销旧设备并重新配对。
- 替换 `state.dir`、`runtime.dir`、`workspaceRoot` 的 `<user>`/`<uid>` 占位；`workspaceRoot` 必须已存在且当前用户可读写。
- `web.dir` 可省略（或留空）：`platformd` 从自身可执行文件位置推导发布集 `web/`（`<release>/bin/platformd` → `<release>/web`）；找不到则静态 PWA 请求返回明确的 503 并在日志中记录诊断，不会猜测其他路径或放宽安全约束。也可显式写 `web.dir`。
- 不要把 token、配对码、私钥等秘密写入配置或 `EnvironmentFile`；配置只接受文档列出的 TOML 键，未知键会拒绝启动。
- **已有终端/主机会话发现（`hostterm.v1`，默认关闭）**：要续接 PC 上已有的 tmux/screen 会话，服务端必须同时满足：① 发布集是 P1（含 `bin/platform-hostterm` 和新 PWA，旧 `0.1.0` 安装需 `install-release.sh --force`）；② 配置启用 `[hostterm] enabled = true`，可运行 `platform setup --force --hostterm --hostterm-sources tmux,screen`，或手工加入下段；③ `tmux` 或 `screen` 在服务端用户 PATH 中且该用户自己的 mux socket 可访问；④ 重启 platformd。PWA 工具栏点击“已有终端”（`终端实例` 面板）即可看到本平台终端实例和主机会话，并为任一已有终端“打开视图/再开视图”。**普通 GNOME Terminal、任意已有 bash/SSH 终端不是 tmux/screen，无法被发现或续接。** 在配置中加入
  ```toml
  [hostterm]
  enabled = true
  sources = ["tmux", "screen"]   # 只允许 tmux / screen
  ```
  重启服务后，`welcome.capabilities` 会包含 `hostterm.v1`（没有任何可用适配器时插件启动失败且不会宣告）。它只能发现当前用户主动运行在 tmux/GNU screen 中的会话；**不能发现普通 GNOME Terminal 或任意已有 bash/SSH 会话**。平台为每个附着创建独立 mux 客户端 PTY，关闭/回退只断开该客户端，不会 kill 主机会话。安全性：启用后所有已配对设备都可看到/附着这些主机会话；普通已配对设备本来就有 shell，但这是额外的信息暴露，按需启用。修改配置中的 `enabled/sources` 后在平台重启时生效。禁用时 PWA“已有终端”面板会明确提示仅列出本平台终端实例，并给出启用方法。

### 插件作者与本地商店（P1.5）

- **作者指南**：[docs/plugin-authoring.md](plugin-authoring.md) 给出 manifest v1、确定性插件包、Ed25519 签名仓库、`[[pluginRepos]]`、CLI 与 PWA 管理页安装/更新/回滚的完整步骤。
- **商店设计**：[design/plugins/marketplace.md](../design/plugins/marketplace.md) 固定 curated signed marketplace foundation 的范围、数据流与边界；**不是公共插件市场**，不自动更新，公网/社区提交仍等待 OS 沙箱/独立 UID。
- **发布工具**：仓库内开发者工具 `platform-plugin`（`go run ./cmd/platform-plugin ...`，不随发布集安装）支持 `keygen --out DIR`、`pack --source DIR --out FILE.tgz`、`index --packages DIR --repo-id ID --key FILE [--out DIR] [--base-url URL]`。生成的 `index.json`/`index.json.sig` 与包文件放在静态 HTTPS 仓库；本地 `[[pluginRepos]]` 只配置 `repoId`/`indexUrl`/`publicKeys`。
- **PWA 管理**：`ManagementCenter` 单入口（owner 模式所有配对设备；managed 模式需 admin+remote）。插件在“插件”分区（已安装/市场/任务）；仓库 URL/公钥仍仅本机配置；安装前请核对权限声明并记住同 UID/无 OS 沙箱。

### 单用户 Owner 模式（Wave 6，推荐新配置）

```toml
[admin]
mode = "owner"    # "managed" | "owner"; 省略 = managed（升级安全）
# remote 仅 managed 有意义；owner 下忽略
```

- `managed`（旧默认）：`operator/admin` + `[admin] remote=false` + local-only 操作；保持原有安全模型。
- `owner`（单用户个人服务器默认推荐；`platform setup` 对新配置显式写 `mode="owner"`）：所有未撤销配对设备有效角色为 `owner`，自动获得 `platform.admin.v1`；**所有配对设备共享服务器端状态**，可在 PWA“管理”中管理插件、工作区（含 root/创建/删除/默认）、配对/撤销设备、grants、实例/状态/任务；不再需要 `admin` 存储角色或 `[admin] remote`。
- owner 模式不改写 `devices.json` 的存储角色；切回 managed 后恢复原角色。仓库 URL/公钥、`[admin] mode`、`[dsh]`/`[code-server]` 本地配置仍为 local-only；`platform console` 保留为 break-glass。
- 安全边界仍是 Tailscale、设备配对/撤销、TLS/WSS 认证、仓库签名、确认/审计；**不是 OS 沙箱**，owner 设备已有同 UID shell，不要把角色分层当作强隔离。当前线上已设置 `mode="owner"`（设备存储角色仍为 operator，但有效角色 owner）。
- 当前 PWA 只有一个“管理”入口：`ManagementCenter` overlay 含概览/设备与访问/工作区/插件/应用/任务/诊断/配置八个分区；插件中心嵌入 plugins tab，不再有独立“插件”按钮。`local console` 仍是本机 break-glass，其 section 导航对齐为后续 S1b。

### 插件中心与服务器本机插件管理（Wave 2）

- **PWA 插件中心**：admin 设备且 `[admin] remote=true`（或 owner 模式任意配对设备）时，PWA 工具栏/首页“管理”打开统一 overlay，其中“插件”分区含“已安装 / 插件市场 / 任务”。插件市场是**本机配置的受信任 curated 仓库**，不是公共市场；公共市场仅保留禁用提示壳。插件安装/更新/启停/回滚/移除成功后会提示“插件变更需重新连接/刷新后对当前 PWA 连接生效”；管理页仅保留状态（只读插件计数）、实例、工作区、grants、设备。
- **本机 console**：服务器上可由 bash 启动临时回环 Web 管理台：

  ```bash
  platform console --plugins   # 初始聚焦插件管理；不新增监听/路由/权限
  platform console             # 本机完整管理台；插件区同样可用
  ```

  它仍只绑定 `127.0.0.1:0`、一次性 URL fragment token、HttpOnly cookie/CSRF/Origin/CSP，经 `admin.sock` → AdminService；`--plugins` 只改变初始 section，不能编辑仓库 URL/公钥，不提供任意 shell。**不得通过 Tailscale Serve/LAN 暴露 console**；远程管理使用 PWA 插件中心。console 退出即释放 listener/会话。
- **权限与边界**：插件中心/远程插件操作仅 admin 设备 + 远程管理开启；operator 当前无插件中心入口（只读发现延期）。`platform plugins` 与 PWA/console 共用同一 AdminService/pluginmgr 语义。P1 同 UID、无 OS 沙箱；仓库信任根只能在本地 config 配置。
- 详见 [插件中心设计](../design/client/plugin-center.md) 与 [管理面 §6.1](../design/server/admin.md)。

## 4. systemd 用户服务

```bash
systemctl --user daemon-reload
systemctl --user enable --now platform.service
loginctl enable-linger "$USER"    # 未登录时也保持用户服务；是否允许按主机策略处理
journalctl --user -u platform.service -f
```

- 单元（`deploy/platform.service`）前台运行 `platformd --config=%h/.config/platform/config.toml`，`Restart=on-failure`、`RestartSec=3`、`LimitNOFILE=65536`、`TasksMax=1024`，`WantedBy=default.target`；插件由内核启动/监管，不是独立服务。可选 `EnvironmentFile=-%h/.config/platform/env`。
- 可选环境变量覆盖：`PLATFORM_STATE_DIR`、`PLATFORM_RUNTIME_DIR`、`PLATFORM_WORKSPACE_ROOT`、`PLATFORM_LISTEN_ADDR`、`PLATFORM_LISTEN_PORT`、`PLATFORM_PWA_ORIGIN`、`PLATFORM_WEB_DIR`、`PLATFORM_LOG_LEVEL`、`PLATFORM_CONFIG`（配置优先级：默认 < 文件 < 环境变量；命令行参数最高）。
- 服务只应监听 `127.0.0.1:<listen.port>`；启动日志应显示默认 Session 就绪、两个插件握手成功、回环监听。单实例锁在 `runtime.dir`；已有实例时不要手工删锁。

## 5. Tailscale HTTPS 入口（Tailscale Serve）

1. 在 tailnet 管理端为节点启用 MagicDNS 与 HTTPS（证书由 Tailscale 管理）。
2. 在主机上以部署用户执行（语法以本机 `tailscale serve --help` 为准）：

   ```bash
   tailscale serve --bg http://127.0.0.1:8787
   tailscale serve status
   ```

   端口与配置的 `listen.port` 一致；目标必须是 `127.0.0.1`。不要使用 Funnel、明文端口转发或自签名证书。Serve 需要 tailnet 管理员启用/授权时，按命令给出的登录/审批链接处理。
3. 用 tailnet 内设备打开 `https://<node>.<tailnet>.ts.net`，确认证书受信任且 PWA 静态资源、`/api/*` 与 `/ws` 同源加载。Tailscale 仅提供传输与 HTTPS；平台自己的配对/设备认证仍然生效。

## 5.1 DSH Web 应用（Wave 3，默认关闭）

> 状态：Wave 4 A1 已实现（2026-12-20）；DSH 已迁移为 **pluginhost 监管的受管内置插件** `platform-dsh`（不是市场插件），通过插件中心可查看/启停。设计见 [server/webapps-plugin.md](../design/server/webapps-plugin.md)、[server/webapps.md](../design/server/webapps.md)、[client/webapp-view.md](../design/client/webapp-view.md)。

Wave 4 A1 中 DSH 是受信任的 **受管内置插件**（`platform-dsh`），由 pluginhost 启动；DSH 使用独立 app origin（与 PWA 不同源）：

```toml
[webapps]
enabled = true
origin = "https://<node>.<tailnet>.ts.net:8443"
listen = "127.0.0.1:8790"

[dsh]
enabled = true
command = "/absolute/path/to/dsh"  # 绝对路径或 PATH 中的命令；systemd 用户服务通常需要绝对路径
home = ""                # 空 = <stateDir>/dsh；必须是与个人 ~/.dsh 隔离的目录
```

- `pwa.origin` 仍为 443/现有入口；`webapps.origin` 必须是 HTTPS、与 PWA 同 hostname 但不同端口、无路径/查询/片段；`webapps.listen` 必须是 loopback 且与主 listener 不同；`webapps.enabled=true` 首切片要求 `dsh.enabled=true`；`dsh.home` 非空必须为绝对路径，不得指向/复制个人 `~/.dsh` profile/凭据。
- plugin 的 launch 模式会创建隔离 `DSH_HOME`，运行 `command --profile web --no-open --host 127.0.0.1 --port 0`；launch token 只存插件内存并在服务端换取 DSH cookie，不写日志/不交给浏览器。DSH 或插件崩溃/启动失败时应用不可用且**不自动重启**（attach 模式初始不可达除外：插件不死、每 5s 重试）；插件中心启用状态持久化在 `<stateDir>/plugin-store/builtin-state.json`（0600），默认启用；禁用 launch 模式会停止插件自有的 DSH 子进程，禁用 attach 模式不停止既有 DSH；re-attach 恢复后重启 platformd 或重新 enable。DSH 启动捕获超时为 60 秒（慢机器/模拟器）；`[dsh] enabled` 是本地部署总闸（false 时不注册受管插件），插件中心的 enable/disable 是运行时状态；修改配置需重启。
- **续接已有任务（Wave 3b attach 模式）**：若本机已运行一个 DSH Web（例如桌面正在用的 `http://127.0.0.1:3080`，其 DSH_HOME 为 `~/.dsh`），不要在隔离 home 新起一个实例，改为：
  ```toml
  [webapps]
  enabled = true
  origin = "https://<node>.<tailnet>.ts.net:8443"
  listen = "127.0.0.1:8790"

  [dsh]
  enabled = true
  attach = "http://127.0.0.1:3080"
  secret_file = "/home/<user>/.dsh/.credentials.yaml"
  ```
  `attach` 只接受 loopback `http://`；`secret_file` 必须是该 DSH_HOME 的 `.credentials.yaml`（0600、regular file）；平台只读取其中 `client-connection/browser-session` 的签名 secret，派生 12h 浏览器 cookie（authority-bound；到期前自动重签），不读取/不转发 API key、不写日志/响应/协议。attach 不启动也不停止 DSH 子进程，因此平板与桌面共享同一个 DSH Web、`DSH_HOME`、已有 sessions/tasks/工作区；每 5s loopback 健康检查（manifest + 带 cookie 的 `/`），连续 3 次失败则 `webapp.v1` 不可用但不撤销已有 view，继续轮询；DSH 恢复后自动 ready，若 cookie 被 DSH 拒绝则重读 `secret_file` 重签；**初始 attach 未就绪**时插件保持存活并每 5s 重试；桌面 DSH 启动后自动注册，无需重启 platformd（端口/secret 文件路径改变仍需重启）。attach 与 `command`/`home` 互斥地使用（忽略后两者）；不支持远程 DSH；DSH 升级改变 cookie/凭据格式需重新验证（按 0.2.1-rc.2 的 `client-connection/browser-session` v1 验证）。原有 launch 模式仍保留给独立 DSH 实例。**这是 DSH 任务续接方案；DSH 的 session/task 不是 Bash shell，平台 pty/Bash 的续接另看 hostterm/tmux。**
- 第二个 Tailscale Serve HTTPS 端口必须由本机管理员配置（语法以 `tailscale serve --help` 为准）：

  ```bash
  tailscale serve --https=8443 --bg http://127.0.0.1:8790
  tailscale serve status
  ```

  `webapps.origin` 的端口与 `--https` 一致；目标必须是 `127.0.0.1:8790`。**不要**暴露 8790 到 LAN/公网、不要使用 Funnel/明文回退。`tailscale serve status` 应同时看到 PWA 443 与本应用 8443 映射。修改后执行 `systemctl --user restart platform.service`。PWA 工具栏/首页出现“应用”，选择 DSH 即可打开；所有已认证配对设备可用（operator 已有同 UID pty shell），每设备/应用首切片只有一个活动 view，新的 open 会替换旧 view。
- **插件中心**：admin + `[admin] remote=true` 时“已安装”显示 `DSH` 为“内置 · 受管”，仅支持启用/禁用（无安装/更新/回滚/移除）；禁用前显示影响说明（launch 停止自有 DSH，attach 不停止桌面 DSH）。CLI：`platform plugins list` 可见 `managed: true`。
- **安全**：DSH 与 platformd 同 UID、无 OS 沙箱，可访问服务用户可访问的文件/shell/网络；`fs`/`pty` 的 workspace scopes 与 webapp 会话都不限制 DSH 自身权限。本切片所有已认证配对设备（operator 与 admin）均可使用；operator 已拥有同用户 `pty` shell。仅在受信任单用户部署启用；不需要时保持 `webapps.enabled=false`。仓库/市场不提供 DSH 安装入口。插件/DSH 启动失败或崩溃时 `webapp.v1` 不宣告，PWA 显示应用不可用；不自动重启。
- **轻量“任务”视图（Wave 5，dshremote.v1）**：DSH 插件代理就绪且 `session/list` 探测成功后，PWA 工具栏/首页出现“任务”。该视图只读列出会话与最新消息窗口（默认 20 条；列表裁剪后通常几 KB，实测 20 条会话 5.5 KB、snapshot 4 KB），不加载 DSH Web bundle、不使用 iframe、不自动轮询；手动刷新/重连刷新一次。无 prompt/审批/附件/更早历史分页。它是低带宽补充，“应用→DSH”完整 Web 仍保留。平台预留 capability `dshremote.v1`，所有已认证配对设备可用（owner 级只读）。
- **code-server（Wave 5 A2，默认关闭）**：`[code-server]` 配置启用；需要独立 app origin（同 PWA hostname、不同端口，例如 `:8444`）、loopback gateway、外部 code-server standalone 二进制（推荐 v4.151.0，自带 Node 24）与 `--auth none --disable-proxy`，由受管内置插件 `platform-code-server` 启动/监管（第 7 个二进制）。示例：
  ```toml
  [code-server]
  enabled = true
  origin = "https://<node>.<tailnet>.ts.net:8444"
  listen = "127.0.0.1:8791"
  command = "/absolute/path/to/code-server"   # 不能含空白；POC 路径含空格时使用无空格符号链接
  workspace = "/home/<user>/workspace"         # 空 = 默认工作区
  # user_data_dir/extensions_dir 留空使用 <stateDir>/code-server/... 隔离目录
  auth = "none"
  ```
  - **Wave 16 桌面 profile 同步（可选，默认关闭）**：`sync_profile=true` + 非空绝对路径 `profile_source`（桌面 VS Code `User` 目录）会在 platformd 启动、code-server 插件启动前，单向复制 `settings.json`/`keybindings.json`/`tasks.json`/`launch.json` 与 `snippets/` 到隔离的 `<stateDir>/code-server/user-data/User`；`sync_extensions=true` + `extensions_source` 额外复制目标中尚不存在的扩展目录（跳过 `.obsolete`/隐藏项/已存在扩展）。不复制 `globalStorage`/`workspaceStorage`/`state.vscdb*`/secrets/History/cache/profiles；源缺失保留目标，失败只 warning 并继续启动，不阻塞平台或 code-server。桌面是模板，code-server 中对 settings 的修改会在下次同步被覆盖；桌面/code-server 版本与扩展许可证兼容性由用户负责，扩展目录可能很大、首次启动会变慢。源目录不得与 code-server 目标目录重叠，`extensions_dir` 必须保持独立。详见 [code-server profile 同步](../design/server/code-server-profile-sync.md) 与 [config.toml.example](../deploy/config.toml.example)。
  需增加第二个 Tailscale Serve 映射：`sudo tailscale serve --bg --https=8444 http://127.0.0.1:8791`；`webapps.origin`（DSH，8443）仍是另一端口。code-server 使用独立 origin 根路径（Service Worker scope `/`）、`--auth none --disable-proxy`、loopback only、平台 `platform_webapp` 会话；不可与 DSH/PWA 共用 origin，不可暴露 raw 端口。`auth=none` 仅适用于受信任单用户+独占网关；code-server 与平台同 UID、无 OS 沙箱，扩展/终端可访问文件网络；首开约 8.6MB/25 请求、进程树约 1.1GB RSS，移动端只做基本加载验证。password/attach/多 workspace 不支持。插件中心（admin+remote）显示 code-server 为“内置·受管”，可启停；`[code-server].enabled` 是本地总闸。**Wave 7 部署状态（已验证）**：standalone 4.151.0 已复制到 `$HOME/ubuntu_go/code-server-4.151.0/`（command `$HOME/ubuntu_go/code-server-4.151.0/bin/code-server`），线上 `[code-server]` 已启用，`platform status` 显示 `code-server` healthy 且 app 已注册；`tailscale serve status` 已配置 `8444 → 127.0.0.1:8791`（`https://<节点>:8444/__platform/bootstrap` 200）。PWA 真实打开 workbench 成功：标题 `workspace - code-server`、`.monaco-workbench` 加载；60s traffic 实测 `webapp_code-server_tx_bytes=7795721`、`rx_bytes=30911`、4 新连接（首次打开的解码响应合计约 30.85MB，实际传输约 7.8MB）；本次工作台加载后进程树约 0.48GB RSS（POC 早期观测约 1.1GB，随扩展/工作台状态变化；均为服务器内存，不是客户端网络流量）。
- E2E 使用第二个 TLS 反代端口（如 `https://localhost:18444` → 网关），并设置隔离 `DSH_HOME` 与真实 `dsh` 命令（launch 模式）；attach 模式用真实既有 DSH Web 在线上验证；生产必须使用上述第二个 Tailscale Serve 映射。

## 6. 状态、诊断与配对

只读诊断命令：

```bash
platform doctor                 # 人读的 [ok]/[warn]/[FAIL] 清单
platform doctor --json          # 结构化输出
platform doctor --strict        # 把警告也视为失败（适合验收/自动化）
```

`platform doctor` 检查本机 `config.toml` 可加载/可校验、发布集 `web/` 是否有 `index.html`、`hostterm` 是否启用/配置的 tmux、screen 是否在 PATH（启用但无可用源会失败，提示 `hostterm.v1` 不会宣告）、`[[pluginRepos]]` 数量与 repoId（不输出 URL/公钥，不联网）、`state.dir`/`runtime.dir` 的所有者与 0700 权限、`plugin-store/catalog.json` 的基本结构（缺失/合法/损坏分别报告；损坏或 packages 存在但无 catalog 会 fail closed 且不会静默重置）、用户 systemd 单元和 `systemctl --user is-active`、`admin.sock` 是否为同 UID 的 0600 socket、admin 可达时的 ready/capabilities/插件健康、Tailscale DNS 与 `pwa.origin` 是否一致、`tailscale serve status` 是否指向配置的回环端口。它不会读 `devices.json` 内容、不会输出 token/设备公钥/配对码、不会写文件、不会启停服务，也不会自动执行 `tailscale serve --bg` 或 `loginctl enable-linger`。`fail` 使进程返回非零；`warn` 默认返回零，`--strict` 时也返回非零；本环境无 systemd 用户总线时会给出警告并提示在有用户会话的实机复核。


```bash
~/.local/bin/platform status       # ready、Session、插件与能力健康
~/.local/bin/platform pair         # 一次性配对码、#pair= 入口 URL、终端二维码
~/.local/bin/platform devices list [--include-revoked]
~/.local/bin/platform devices revoke <deviceId>
```

- CLI 默认经 `$XDG_RUNTIME_DIR/platform/admin.sock` 访问运行中的内核；若配置改了 `runtime.dir`，给 CLI 设置同一绝对路径：`PLATFORM_RUNTIME_DIR=/abs/path ...` 或 `platform --runtime-dir /abs/path ...`。
- 配对码默认 5 分钟、仅一次有效；含码 URL/二维码只显示在管理员控制台，不写入日志。浏览器读取 URL fragment `#pair=<code>` 后立即清除地址栏。
- 服务未运行时 CLI 报错，不直接读写状态文件。

## 7. 升级、回滚与备份

**升级**（版本集整体替换：内核、插件、PWA 同步切换）：

1. 备份 `$state.dir/state.json`、`$state.dir/devices.json` 和 `~/.config/platform/config.toml`；记录当前版本（`ls -l ~/.local/lib/platform/current` 或 `readlink`）。
2. 停止服务：`systemctl --user stop platform.service`。
3. 构建/安装新发布集：`scripts/build-release.sh --version <new>`；`scripts/install-release.sh dist/release-<new>`。`current` 原子切到新版本。
4. 启动并观察：`systemctl --user start platform.service`、`~/.local/bin/platform status`、`journalctl --user -u platform.service -f`。
5. 升级会终止全部 PTY/实例/流并清空内存 token/挑战；Session、工作区与设备记录保留。客户端需要重新认证并重建终端/文件 View。

> 原生 Android 壳 APK 的更新清单不随服务器升级自动变化；需要时按 §9 发布 `web/update.json`。服务器升级只升级服务器/PWA，不会替用户安装新的原生 APK。

**回滚**（保持 `state.json`/`devices.json` 兼容，P0 为 `schemaVersion: 1`）：

1. `systemctl --user stop platform.service`。
2. 优先用之前仍保留的旧版本目录重新安装/切换，例如 `scripts/install-release.sh --force <old-release-dir>`（重新校验旧发布集并把 `current` 切回旧版本），或手工在 `$PREFIX/lib/platform/` 下创建临时链接再 `mv -T` 原子替换 `current -> releases/<old>`。
3. `systemctl --user start platform.service`，用 `platform status`/日志确认。若新版本改过持久格式导致无法回滚，停止服务后从升级前备份恢复 `state.json`/`devices.json`（保持属主与 `0700` 目录权限）。

**备份要点**：必须备份 `state.json`、`devices.json` 与配置（建议停服时一致复制）；工作区由用户自行负责；`plugins/`、运行目录、日志、token/流/PWA 静态包无需备份。`state.json`/`devices.json` 损坏或互相不一致时服务拒绝启动并保留现场，从备份恢复，不要用删除文件绕过。

## 8. 部署 Smoke 清单

- SMOKE-01：服务 active；`platform status` 经 `admin.sock` 返回 ready、两插件 healthy；`ss -ltn` 仅有 `127.0.0.1:<port>`；日志显示插件握手。
- SMOKE-02：`tailscale serve status` 目标正确；tailnet 内浏览器受信任 HTTPS 打开 PWA，静态资源/认证端点/WSS 同源。
- SMOKE-03：`platform pair` 输出码/URL/二维码；浏览器扫码或打开后配对成功，`devices list` 出现设备。
- 本地无 systemd user D-Bus 时可用静态检查验证单元：`systemd-analyze --user verify deploy/platform.service`（若该子命令需要用户总线而失败，可对单元做 `systemd-analyze verify` 或逐行审查，并在有用户总线的实机补跑）。`admin.sock` 应为 `0600`、同 UID；SIGTERM 后应清理 socket、插件子进程与状态锁。

## 9. Android 原生客户端更新（Wave 15）

设计依据见 [design/client/client-update.md](../design/client/client-update.md)。本节只说明**原生 Android 壳**（`com.platform.pwa.shell`）的 APK 更新清单；TWA/Chrome 里的 PWA 随发布集自动更新，不检查原生 APK。服务器自身升级/回滚仍按 §7 手工执行，本节工具不会升级服务器或重启服务。

### 9.1 发布更新清单

建议顺序：构建发布集 → 构建原生 APK → 生成 `web/update.json` → 安装/切换并按 §7 重启。示例（版本按实际替换）：

```bash
scripts/build-release.sh --version 0.2.0
scripts/build-android-native.sh                 # 产物 dist/android/platform-0.2.0-native.apk
scripts/publish-android-update.sh \
  --release dist/release-0.2.0 \
  --apk dist/android/platform-0.2.0-native.apk \
  --notes "Native shell update"
scripts/install-release.sh --force dist/release-0.2.0   # 同名版本已安装时才需要 --force
```

> `build-release.sh --version` 只设置发布集版本；原生 APK 的 versionName/versionCode 来自 `client/package.json` 和 `scripts/build-android-native.sh`（`versionCode = major*10000 + minor*100 + patch`）。要发布 0.2.0 原生壳，先提升 `client/package.json` 的 `version` 并重新构建 PWA/APK，否则 APK 仍是旧版本/旧 versionCode，清单的 `serverVersion` 与 `latestVersionName` 可能不同。

如果 APK 由 GitHub Releases 托管，发布脚本只写清单、不复制 APK：

```bash
scripts/publish-android-update.sh \
  --release dist/release-0.2.0 \
  --apk dist/android/platform-0.2.0-native.apk \
  --apk-url https://github.com/<owner>/<repo>/releases/download/v0.2.0/platform-0.2.0-native.apk
```

`publish-android-update.sh` 的行为：

- 用 `aapt2`（`${PLATFORM_ANDROID_SDK:-<repo>/.cache/android/sdk}/build-tools/36.0.0/aapt2`）读取 APK 的 package/versionName/versionCode 并计算 SHA-256；`serverVersion` 来自发布集 `VERSION` 的 `version=` 行，不是 APK 的 versionName。只接受包名 `com.platform.pwa.shell`；`--min-version-code` 不得高于 APK 的 versionCode。
- 生成的清单必须能通过客户端严格解析：发布集 `VERSION` 的 `version=` 与 APK 的 versionName 必须是数值 semver 形式（如 `0.2.0`、`0.2.0-rc.1`，最多 64 字符），APK versionCode 必须为正；否则脚本拒绝，避免发布客户端整体忽略的清单。`build-release.sh` 的版本号范围更宽，但用于更新的发布集需满足这一形式。
- 不带 `--apk-url` 时把 APK 复制到 `<release>/web/android/<basename>`，清单中的 `apkUrl` 为相对路径 `android/<basename>`。目标路径已有同名文件且 SHA-256 不同会拒绝覆盖；请为每个版本使用不同的版本化文件名，旧 APK 保留。
- `--apk-url` 必须是绝对 `https://` URL（scheme 大小写不敏感、有 host），路径必须以 `.apk` 结尾（大小写不敏感），不能含 userinfo（`user:pass@`）、反斜杠或空白，长度不超过 4096 字符。脚本只原样写入该 URL，不访问它；请自行确认 URL 指向的 APK 与清单中的 SHA-256 一致。
- 以临时文件+原子替换写 `<release>/web/update.json`（0644），并原子更新 `<release>/VERSION`：保留 `version=` 和其他既有条目，追加/替换 `web/update.json` 与（相对模式）`web/android/<apk>` 的 SHA-256 行，条目按路径稳定排序；`bin/` 不被修改。这样 `install-release.sh` 的严格 SHA-256/文件集合校验仍可通过（见 §2）。
- 只写文件：不部署、不重启、不上传 GitHub。清单是公开静态文件，`apkUrl`/`notes` 中不要放 token、密码或带凭据的 URL。
- `--min-version-code` 缺省为 APK versionCode；`--mandatory` 缺省 false；`--notes` 省略时 JSON 不包含 `notes` 字段，提供时最多 4096 UTF-16 code units。`--help` 列出全部参数。

生成的 `web/update.json`（字段固定为以下形状）：

```json
{
  "schema": 1,
  "serverVersion": "0.2.0",
  "androidNative": {
    "package": "com.platform.pwa.shell",
    "latestVersionName": "0.2.0",
    "latestVersionCode": 200,
    "minSupportedVersionCode": 100,
    "mandatory": false,
    "apkUrl": "android/platform-0.2.0-native.apk",
    "sha256": "<64位十六进制>",
    "notes": "可选"
  }
}
```

清单由现有静态 PWA 服务同源提供（`https://<pwa.origin>/update.json`），无需新路由。原生壳启动并连上服务器后读取它；TWA/Chrome 没有原生壳信息对象，不做 APK 更新检查。`serverVersion` 是发布集版本，`latestVersionName`/`latestVersionCode` 来自 APK，二者不要求相等，但发布者应保持可解释、单调递增。

**生效方式**：脚本不会重启服务。把清单包含在发布集后安装到新版本时，按 §7 切换 `current` 并重启 `platform.service`。如果只想刷新**正在服务的已安装版本**的清单/APK，可对实际提供静态服务的发布集目录运行同一脚本（默认 `web.dir` 从运行中的发布集推导，例如 `$HOME/.local/lib/platform/releases/<version>`；若显式配置了 `web.dir`，以实际静态目录所属的发布集为准）；静态文件会在后续请求中生效，仅刷新清单/APK 不需要为此重启，但脚本仍会更新该目录的 `VERSION`。不要手工改 `VERSION`，由脚本维护。

### 9.2 GitHub Releases、版本化资产与 prerelease

- **客户端只信服务器的 `update.json`**：平台不代理 APK，也不调用 GitHub API；客户端不读取 GitHub 的 latest/prerelease 标记。GitHub 上发布新 Release 不会让客户端更新，必须由管理员在平台 `update.json` 写入对应 `apkUrl`/版本/SHA-256。
- **URL 指向具体 tag/asset**：例如 `https://github.com/<owner>/<repo>/releases/download/v<ver>/platform-<ver>-native.apk`。资产和 tag 应保持不变；覆盖同名 asset 会改变文件，若清单未同步更新，客户端会因 SHA-256 不符拒绝。Android 升级安装还要求同包名、同签名和递增 versionCode，APK 必须始终使用同一 release key 签名。
- **版本化资产/旧 APK**：保留每个已发布版本的 APK（不同 basename 或不同 tag/asset），不要删除仍可能被旧清单、回退或手工安装引用的资产；相对模式下脚本拒绝覆盖内容不同的同名 APK。`update.json` 只声明当前 `latestVersionCode`/`minSupportedVersionCode`。
- **私有仓库**：GitHub 私有 Release asset 需要认证；客户端原生下载不带 GitHub token，平台也不保存或代理 GitHub 凭据。请改用可公开读取的资产 URL、自行镜像到平台可访问的 HTTPS 静态地址，或使用发布集内的相对 APK。不要把 GitHub token 写进 URL/清单。
- **prerelease/beta**：GitHub 的 pre-release 标记只供人辨认，平台不读取，也不会因此自动切换。Beta 验证请在测试发布集/测试服务器（或仅测试者可达的静态地址）发布 beta APK 与对应 `update.json`；确认后再把生产清单切到正式版本。Beta 若要覆盖已安装版本，仍需更高的 versionCode 和同一签名；不要让生产清单长期引用会被删除的临时 beta 资产。

### 9.3 兼容判断、服务器更新与客户端确认

- 客户端比较 `versionCode` 与清单：`< minSupportedVersionCode` → **强制更新**（不能只点“稍后”忽略）；`minSupportedVersionCode <= versionCode < latestVersionCode` → 可选更新（可稍后）；`>= latestVersionCode` → 不提示。`mandatory` 是清单中的发布标记，硬性下限由 `minSupportedVersionCode` 表达；提升 min 应是有意的兼容性决策，`latestVersionCode`/`minSupportedVersionCode` 不应回退。
- 用户点击更新后，原生壳用 `apkUrl` 下载 APK、校验 SHA-256，再调起 Android 系统安装确认（未知来源安装权限等由系统处理）。**不能静默安装**；强制更新也不能绕过系统安装确认，用户仍可取消系统安装器。下载/校验/安装失败不会替换旧版本。
- **服务器升级仍是手动的**：安装新服务器发布集、重启和回滚按 §7。若新服务器与旧原生壳不兼容，先部署服务器发布集，再确保其 `update.json` 提升了 `minSupportedVersionCode`（必要时在同一发布窗口完成），让旧壳在下一次检查时看到强制更新提示；`N/N-1` 兼容只是发布建议，不是平台自动保证。
- 浏览器/TWA 不做原生 APK 检查；它们的 PWA 随服务器发布更新。原生壳与 TWA 包名不同、可并存，TWA 的 APK 不能作为原生更新清单的 APK（脚本会拒绝）。

### 9.4 与插件市场的独立性

- **插件市场**：本机 `[[pluginRepos]]` 配置的可信 HTTPS 仓库，索引 `index.json` 由 Ed25519 签名（`index.json.sig`），包为 `.tar.gz`，由 `platform-plugin` 生成；安装/更新/回滚在平台管理面/CLI 中完成，详见 [plugin-authoring.md](plugin-authoring.md)。
- **客户端更新**：平台同源静态 `update.json` + APK SHA-256 + Android 应用签名/包名校验；不使用插件仓库索引/签名，也不读取 `[[pluginRepos]]`。`update.json` 本身不是签名索引；完整性由平台 HTTPS 同源提供、APK SHA-256 与 Android 安装校验承担。
- 两者可以共用同一个 GitHub 项目、Pages 或 Release 地址，但**没有代码或协议依赖**：发布 `update.json` 不会修改插件仓库或信任根；安装插件也不会更新 APK。请分别保管 APK release 签名 key 与插件仓库签名私钥（均不入库）；不要把插件仓库公钥/URL 写进 `update.json`，也不要让插件市场充当 APK 更新通道。
- 不要用生产 `update.json` 发布 debug 签名的 APK；同包名不同签名会被 Android 拒绝安装，debug 构建不应作为生产更新源。

## P1 状态格式、工作区与迁移（2026-12-19）

- P1 启动时 `state.json` 为 schemaVersion 2（只含默认 Session 的 `sessionId`/`createdAtMs`/`schemaVersion`，不再含 `workspaceRoot`）。工作区是独立的 `<stateDir>/workspaces.json`（schemaVersion 1）。
- **从 P0 state v1 升级**（首次启动 P1 release）：在持有 stateDir 排他锁下，先校验旧 `workspaceRoot` 存在，再初始化 registry（`ws-legacy` 保留原根和全套 P0 scopes；若配置了 `[[workspaces]]` 则追加种子），原子写 `workspaces.json`，把旧 `state.json` 逐字节备份为 `state.json.v1.bak.<UTC>`（0600），最后原子写 state v2。Session ID/创建时间保留。
- 迁移是单向格式变更：回滚到 P0 release 前需停服务，按备份恢复 `state.json` 并整体回退发布集；`workspaces.json` 可保留但 P0 程序不读取。
- 全新启动没有 state/devices/registry 时按 `registry → devices.json → state.json` 顺序创建；任一中断后只续做可证明一致的前缀，损坏/不一致组合拒绝启动并保留现场，不静默重置。
- 全新启动的工作区种子：`workspaceRoot`（旧键，仅在没有 `[[workspaces]]` 且无 state v1 时）或 `[[workspaces]]`（字段 `workspaceId`、`label`、`root`、`scopes`；`scopes` 省略为 `["fs.read"]`，只允许 `fs.read`/`fs.write`/`fs.delete`/`pty.exec`）。根必须已存在且可打开。
- **registry 已存在后**：`workspaces.json` 是唯一权威，配置中的 `workspaceRoot`/`[[workspaces]]` 不再合并或比较，也不会迁移已有根。当前 P1d 实现尚未提供工作区增删/授权编辑的管理界面/CLI（P1e pending）；在 P1e 前不要手工改运行中的 `workspaces.json`，需要变更请停服务后按管理员运维流程编辑（保持 0600、schema/唯一 ID/根/default 约束，否则启动拒绝）。多工作区目前通过首次启动种子建立。
- **权限边界**：工作区列表仅返回 `workspaceId`、`label`、`state`（`available|missing|inaccessible`）和 `scopes`，从不返回宿主根路径或 plugin grants。`fs` 按每个被授权工作区一个实例，`scopes` 为有效 `fs.*` 交集，缺失/无权限工作区不出现在 fs 实例列表；`pty.create` 使用顶层 `workspaceId`，省略时回退到默认工作区（仅当插件有 `pty.exec` grant）。`pty.exec` 与 `fs` scope 是**服务端应用层授权**，不是 OS 沙箱：同 UID 插件/终端仍可访问宿主其它路径，不能把它描述为隔离。
- P1 内置 `fs`/`pty` 插件版本为 `1.1.0`，必须与发布集一起升级；P0 1.0.0 插件与 P1 Host API 不兼容。`platformd` 会拒绝版本不符的插件健康声明（该插件不可用，不静默降级）。
- **P1f 插件管理器**：本地配置 `[[pluginRepos]]`（`repoId`、HTTPS `indexUrl`、至少一个 base64 编码的 32 字节 Ed25519 `publicKeys`；索引原文签名文件位于 `<indexUrl>.sig`）。`platformd` 在 `<stateDir>/plugin-store/` 保存 catalog、版本包与 staging；启动时校验 catalog/已安装包，损坏则 fail closed。本地/远程 admin 可 `platform plugins list/available/install/update/enable/disable/remove/rollback`（远程 `platform.admin.v1` 允许；`pluginRepos` URL/公钥不可远程修改），也可用 `platform plugins ... --wait` 轮询操作。插件候选包必须是 `.tar.gz`（manifest v1 + 可执行 `bin/` + 可选 `client/`），签名/哈希/大小/manifest/serverApi/能力冲突全部校验后才入库；安装/更新失败回滚旧状态。**安全边界**：P1 仅受信任插件、与服务端同 UID、无 OS 沙箱；`manifest.permissions` 仅展示，真实控制是 Host API allowlist/能力归属/实例流归属。**P1g**：配对为 admin 的设备（`platform pair --admin`）在 `[admin] remote=true` 时，PWA 工具栏显示“管理”，可查看状态/工作区/grants/设备并一键安装/更新/启停/回滚插件（Android TWA/浏览器同一 PWA 入口）；管理页仅执行远程允许操作，工作区根/默认/创建删除、配对、角色、撤销仍仅本机。插件声明的客户端扩展通过 `platform.v1/extensions.list` 发现，资源由 `/extensions/<id>/<version>/<sha256>/client/...` 静态提供并带独立严格 CSP；`declarative` 仅渲染白名单组件，`web` 以 `sandbox="allow-scripts"`（无 allow-same-origin）iframe 运行自包含 inline HTML，仅通过受限 `postMessage` bridge 使用 `clipboard.write`。未装/禁用/更新插件后旧扩展 View 会显示不可用，不自动切换。
- **P1e 管理面与角色**：`[admin] remote = false` 默认关闭远程管理；`platform pair --admin` 或先 `platform pair` 再 `platform devices role <deviceId> admin|operator` 可授予/撤销 `admin` 角色（旧 `devices.json` 缺失 role 均视为 `operator`，不会自动提升）。设备角色、工作区根/默认增删、插件 grant、配对与撤销等本地管理经 `admin.sock` 的 `platform admin <op> [--params JSON]`（或本地临时回环 `platform console`）执行；`admin` 设备的远程 `platform.admin.v1` 仅在同一 WSS 上、且 `[admin] remote = true` 时出现，远程只能只读状态、改已有工作区 label/scopes/enabled 与 plugin grants、管理插件任务；配置根路径、默认工作区、配对、角色、撤销均为 `admin.local_only`。`platform console` 是临时回环 HTTP（一次性 token/cookie/CSRF/CSP，无持久端口、不经 Tailscale Serve）；本机同 UID 进程/插件仍可访问 admin.sock，不构成沙箱。权限/根/启用状态变更会持久化 registry 并重载 fs/pty；有活跃 fs/pty 实例时必须显式 `force`，请先确认客户端会按工作区重新解析实例/重新附着终端。



### 服务器流量日志（Wave 6.1）

- `platformd` 每 60 秒在 journald 输出 `traffic summary`（有流量/新连接时）：`api`（PWA/WSS）和各 `webapp_<appId>` 的 `rx_bytes`/`tx_bytes`/连接数；WSS 连接关闭时输出 `traffic connection`，含时长、请求数、帧数、流字节。
- 计数位于 Tailscale Serve 后的回环 listener，是应用层 HTTP/WS 字节，不含 Tailscale/TLS 封装；不记录 token、cookie、URL、网页/终端/文件内容。
- 查看：
  ```bash
  journalctl --user -u platform.service -f | grep -E 'traffic (summary|connection|final)'
  ```
- 详细字段/隐私/局限见 [design/server/observability.md](../design/server/observability.md)。首片无分 op 延迟/HTTP 状态聚合/RSS 采样；后续可加。


### WebTask 服务器直连下载（Wave 9）

- capability `webtask.v1`（core service；随 platformd 启动，无额外端口/插件）。文件视图“网页下载”先调用 `probe`：仅 http/https、仅公网地址、无 Cookie；可直连（附件/非 HTML）则后台下载到当前工作区目录（≤2 GiB、不覆盖、临时文件原子提交），否则提示用客户端浏览器下载后上传。
- 登录/JS/验证码站点不会由服务器复用客户端 Cookie；这是刻意边界。下载由 `webtask.download` 后台 job 执行，文件视图轮询 `status`，关闭面板/卸载会 cancel。
