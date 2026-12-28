# 开发指南

本文面向修改代码、测试、构建和部署的开发者。用户使用见 [quickstart.md](quickstart.md) / [usage.md](usage.md)；架构见 [architecture.md](architecture.md)。

## 环境

项目工具链按需放在仓库内缓存，避免污染系统：

```text
Go:       go.mod 要求出 Go 1.24+；开发机使用 ~/.local/go，测试用 Go 1.27.5
Node:     22.x
pnpm:     11.x
Android:  JDK 17 + Android SDK/build-tools 36 + Gradle 8.11.1（.cache/android）
Browser:  Chromium/Playwright（客户端 E2E 使用）
```

Go 命令统一使用仓库内缓存：

```bash
export GOCACHE="$PWD/.cache/go-build"
export GOMODCACHE="$PWD/.cache/go-mod"
export GOPATH="$PWD/.cache/go"
export GOTOOLCHAIN=local
export PATH="$HOME/.local/bin:$PATH"
```

## 常用检查

```bash
# 完整基线：gofmt、go build/test、插件依赖边界、client typecheck/test/build
scripts/check.sh

# Go
go test ./...
go test ./internal/webtask ./internal/kernel ./internal/codeserver

# Client
cd client
pnpm install --store-dir "$PWD/../.cache/pnpm-store"
pnpm typecheck
pnpm test
pnpm build
pnpm test:e2e       # 本机 Playwright + 测试 TLS 反代/后端
```

单测框架：Go `testing`；client Vitest/jsdom。E2E 使用 Playwright，不应依赖外部网络。

## 目录结构

```text
cmd/platformd/            服务端装配：配置、状态、插件、网关、systemd 运行
cmd/platform/             本机 CLI：pair/devices/status/admin/plugins/console/setup/doctor
cmd/platform-*            内置插件进程（pty/fs/hostterm/dsh/code-server/browser 等）
internal/                 核心：kernel、auth、admin、workspace、webapp、webtask、audit、pluginhost、hostapi、codeserver、browser...
pkg/protocol|rpc|pluginkit 客户端/插件共享协议与 SDK
plugins/                  首方服务端插件（pty/fs/hostterm）
client/                   PWA（TS/Vite/Vitest）
android/                  TWA（app）与原生混合壳（nativeapp）
design/                   权威设计文档
docs/                     用户/开发者文档、部署、实现记录
deploy/                   systemd 单元与 config.toml 示例
scripts/                  检查、release、安装、Android 构建、更新发布
vm/arm64/                 ARM64 Ubuntu QEMU TCG 回归 VM
```

内部实现日志与会话交接不随公开仓库发布；公开架构/开发信息以本文、[architecture.md](architecture.md) 和 [design/](../design/README.md) 为准。

## 服务端开发

- 配置加载：`internal/config`；`platformd` 启动顺序 `config.Load` → 应用插件设置 overlay → `Validate`。
- 内核/能力：新能力需同时考虑 protocol header、kernel 路由、pluginhost/hostapi、客户端 capability 与渲染器。
- 插件协议：`pkg/pluginkit` + `internal/pluginhost` + `internal/hostapi`；详见 [plugin-development.md](plugin-development.md) 与 [host-api.md](host-api.md)。
- 管理面：`internal/kernel/admin.go` 统一策略/审计；本机 `platform admin` 与远程 `platform.admin.v1` 共用 AdminService；不要在 UI 重复实现权限判断。
- 状态文件：`~/.local/state/platform` 放置设备、工作区、插件、WebTask、审计、更新 overlay 等；测试应使用 t.TempDir，不要写真实状态目录。
- 日志：`slog`/journald；不要记录 token、Cookie、配对码、密钥、正文或任意文件内容。

## 客户端开发

- 连接/重连：`client/src/transport`；请求、流、心跳、重连计数和网络指标均有单测，新增协议行为先补 connection 测试。
- Renderer/Shell：Renderer 不应直接 import transport/auth；通过 Host API、RendererContext、请求客户端访问能力。
- 管理面：`client/src/management/management-center.ts`；所有动态文本用 `textContent`，不插入 HTML，不把秘密/宿主绝对路径写入 DOM/URL/日志。
- PWA 静态资源由 `platformd` 从 release `web/` 提供；CSP 测试在 E2E 中。修改 CSP/图片源时同时更新静态安全测试。
- 原生桥：`PlatformNative` 只由原生壳注入，且每个页面 token 保护；PWA 在浏览器/TWA 必须保持原有降级路径。原生壳代码在 `android/nativeapp`。

## Android 构建

```bash
scripts/build-android-native.sh --debug      # 原生混合壳 debug
scripts/build-android-native.sh              # release（使用 android/keystore）
scripts/build-android.sh                     # TWA（可选）
```

需要 `.cache/android` 中的 JDK/SDK/Gradle（见 [docs/android-twa.md](android-twa.md)）。模拟器与 VM：

- Android 模拟器操作见 [android-emulator.md](android-emulator.md)；AOSP/Google APIs x86_64 镜像需要 KVM。
- ARM64 Ubuntu VM：`vm/arm64/test-in-vm.sh`（TCG 模拟，较慢；运行 Go 全量 + client 检查）。VM 镜像/密钥/运行盘均 gitignored。

## Release 与部署

```bash
scripts/build-release.sh
scripts/install-release.sh --force dist/release-0.1.0
platform setup
platform doctor
```

服务运行在用户级 systemd；只允许回环监听，外部入口由 Tailscale Serve 提供。完整步骤见 [deploy.md](deploy.md)。

## 测试/提交约定

- 行为变化先写/调整测试；协议/能力字段变化同步设计文档与客户端 parser。
- 文档：架构/接口语义放 `design/`；操作说明放 `docs/`；实现记录追加 `docs/impl/README.md` 和 `docs/handoff.md`。
- 不要提交 `.cache/`、`dist/`、`client/node_modules`、`android/keystore`、VM 镜像/密钥、个人配置或真实 token。
- 新代码遵循现有包边界（`scripts/check.sh` 会检查 Go 插件/client 分层）。
- 贡献流程、安全报告和发布前检查见 [CONTRIBUTING.md](../CONTRIBUTING.md)、[SECURITY.md](../SECURITY.md)、[publishing.md](publishing.md)。
