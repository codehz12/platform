# 文档索引

| 文档 | 用途 |
|---|---|
| [../README.md](../README.md) | 当前总览、快速开始、目录地图、最近验证与限制 |
| [../design/README.md](../design/README.md) | 顶层架构与设计树入口（权威） |
| [../design/decisions/README.md](../design/decisions/README.md) | 已确认的架构决策 |
| [architecture.md](architecture.md) | 系统定位、组件、能力、数据流、安全边界与当前限制 |
| [development.md](development.md) | 开发环境、目录结构、构建/测试/Android/VM/发布与调试 |
| [plugin-development.md](plugin-development.md) | 插件模型、manifest/仓库/生命周期、扩展与测试入口 |
| [host-api.md](host-api.md) | 插件 Host API 完整方法参考（核心 + webapp） |
| [publishing.md](publishing.md) | 发布到 GitHub 前的许可证/脱敏/秘密/CI 检查清单 |
| [quickstart.md](quickstart.md) | 第一次使用：服务器准备 → 配对 → 终端/文件 → Android 客户端 → 常见问题 |
| [usage.md](usage.md) | 日常使用：终端、文件/WebTask、管理页、浏览器、应用、原生壳、排查 |
| [deploy.md](deploy.md) | 用户级构建/安装、`platform setup` / `doctor`、systemd、Tailscale、配对、升级/回滚、Android 原生 APK 更新清单（§9） |
| [android-twa.md](android-twa.md) | TWA 启动器、签名、assetlinks、原生壳使用 |
| [android-emulator.md](android-emulator.md) | 主目录自包含 Android 模拟器（KVM/API36）与操作说明 |
| [plugin-authoring.md](plugin-authoring.md) | 插件包/manifest/签名仓库/安装详细步骤 |
| [background/research-report.md](background/research-report.md) | 早期调研背景，仅作参考 |

## 说明

内部实现日志（`docs/impl/`）、会话交接（`docs/handoff.md`）和内部环境审计（`docs/recon/`）不随公开仓库发布；公开仓库保留的是架构、用户、开发和插件文档。

## 默认插件仓库

- 主体：<https://github.com/codehz12/platform>
- 插件市场：<https://github.com/codehz12/platform-plugins>
- 默认签名索引：<https://raw.githubusercontent.com/codehz12/platform-plugins/main/index.json>

## 仓库贡献与安全

- [LICENSE](../LICENSE) — MITNC-1.1（MIT + No Capture，`LicenseRef-MITNC-1.1`，source-available；非 OSI 开源）

- [CONTRIBUTING.md](../CONTRIBUTING.md) — 贡献流程、文档位置、许可证现状
- [SECURITY.md](../SECURITY.md) — 漏洞报告渠道与安全边界

## 设计树子目录

- [server/README.md](../design/server/README.md)：内核、会话、流、管理面（admin/owner）、WebTask、浏览器、DSH/code-server 适配
- [client/README.md](../design/client/README.md)：Shell、连接、Renderer、管理页、浏览器视图、WebTask、Android 原生壳
- [capabilities/README.md](../design/capabilities/README.md)：能力契约
- [protocol/README.md](../design/protocol/README.md)：协议信封/帧/流/错误
- [plugins/README.md](../design/plugins/README.md)：插件包、市场、模式、管理
- [security/README.md](../design/security/README.md)：配对、传输、权限、沙箱、审计
- [plan/README.md](../design/plan/README.md)：实现/测试/部署计划与 P1 骨架
- [client/web-transfer.md](../design/client/web-transfer.md)：后续“网页取送”方案定稿（本地 WebView + 服务器工作区文件桥）

## 约定

- 设计以 `design/` 为准；`docs/impl/` 记录实际实现与偏差；`docs/handoff.md` 保留历史上下文。
- 不把 token、Cookie、配对码、仓库私钥、完整宿主路径或文件内容写入文档/日志/URL。
- 大体积构建、Android 签名、模拟器镜像和 VM 资产均不提交；位置见 `.gitignore` 与各 Android 文档。
- 模拟器与 ARM64 VM 是不同东西：模拟器在 `$HOME/android-emulator`（Android x86_64/KVM），`vm/arm64` 是 Ubuntu ARM64 QEMU TCG 回归 VM。
