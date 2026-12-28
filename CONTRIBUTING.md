# 贡献指南

感谢参与 Platform。提交前请先阅读 [README.md](README.md)、[docs/architecture.md](docs/architecture.md) 和 [docs/development.md](docs/development.md)。

## 工作方式

1. 先说明问题/使用场景；涉及架构、协议、权限、安全边界的变化先在设计文档 `design/` 中记录。
2. 先补齐调用链/接口和测试，再实现具体逻辑；保持客户端/服务端字段一致。
3. 运行 `scripts/check.sh`（或至少 Go 全量测试 + client typecheck/test/build）；涉及 Android 时按 [docs/development.md](docs/development.md) 构建。
4. 提交信息说明行为变化；不要把生成的 `.cache/`、`dist/`、`client/node_modules`、密钥/keystore、VM 资产加入提交。
5. 不要在日志、测试快照、文档或提交中写入真实 token、Cookie、配对码、私钥、个人主机名或真实设备 ID。

## 文档位置

- 架构/协议/能力/安全语义：`design/`
- 用户使用：`docs/quickstart.md`、`docs/usage.md`
- 部署：`docs/deploy.md`
- 开发者：`docs/development.md`、`docs/plugin-development.md`、`docs/host-api.md`
- 实现历史：`docs/impl/README.md`、`docs/handoff.md`（内部工程记录，公开范围见 [docs/publishing.md](docs/publishing.md)）

## 许可证

项目采用根目录 [LICENSE](LICENSE) 中的 **MITNC-1.1**（MIT + No Capture，`LicenseRef-MITNC-1.1`）。它是 source-available，不是 OSI 开源；商业使用/fork/转售对未排除主体允许。贡献前请确认你同意以该许可证发布贡献。

## 安全

发现安全问题时不要公开提交 issue；按 [SECURITY.md](SECURITY.md) 私下报告。项目目前没有 OS 级插件沙箱，插件与平台同 UID；请特别关注秘密、配对、管理面和插件供应链边界。
