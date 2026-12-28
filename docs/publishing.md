# 发布到 GitHub 前检查清单

当前仓库已做公开文档/开发者文档整理，但**发布前仍需维护者做以下决定和检查**。

## 1. 许可证

当前已添加 [LICENSE](../LICENSE)：**MITNC-1.1**（MIT + No Capture，`LicenseRef-MITNC-1.1`，来源 https://github.com/the-shop/mitnc）。它是 source-available，不是 OSI 开源；对未排除主体允许商业使用、fork、转售，排除条件见 Section 2(a)。发布前请确认并做必要法律审查。

## 2. 个人/内部信息

- 工作树和当前 Git 历史已经做过路径/主机名/设备 ID/提交邮箱清理（2026-12-28 重写历史；作者邮箱改为 `bit_hz@users.noreply.github.com`）。本地保留的清理前历史备份 bundle 只作私人备份，**不要推送/上传**。
- 发布前仍请再扫描一次：
  - `/home/<user>` 路径、真实 tailnet 主机名、真实设备 ID；
  - `.vscode`、`docs/impl`、`docs/handoff`、`docs/recon` 中的私有部署日志/绝对路径；
  - 不要发布 `android/keystore`、`vm/arm64/keys`、`vm/arm64/assets`、`.cache`、`dist`。
- `docs/impl/`、`docs/handoff.md`、`docs/recon/` 的详细内部工程记录已按公开性建议移出仓库（本地私有副本保存在仓库外），公开仓库仅保留说明性 stub；若要重新公开，请先脱敏。`docs/quickstart.md`、`docs/usage.md`、`docs/architecture.md`、`docs/development.md`、`docs/plugin-development.md`、`docs/host-api.md` 是公开文档。

## 3. 秘密/签名材料

```bash
git grep -n -E 'BEGIN .*PRIVATE|password|secret|token|api[_-]?key' -- ':!*.md'
```

重点确认：

- `android/keystore/`、`*.jks/keystore`、`vm/arm64/keys/` 未跟踪；
- `.config/platform/config.toml`、`~/.dsh` 凭据、DSH `secret_file` 不在仓库；
- `client/public/.well-known/assetlinks.json` 只含公开证书指纹；如不想公开当前包名/指纹，可在发布前更换；
- GitHub Actions 不打印 token/secret；CI 无 Android 签名密钥。

## 4. 测试与 CI

- `.github/workflows/ci.yml` 运行 Go 全量测试 + client typecheck/test/build；不依赖真实设备/密钥。
- 发布前运行 `scripts/check.sh`；Android 构建/模拟器验证见 [development.md](development.md)。
- 当前进程边界/无 OS 沙箱、owner 模式等安全限制应在 README/SECURITY 明确保留。

## 5. GitHub 仓库设置建议

- 开启 Private vulnerability reporting；确认 [SECURITY.md](../SECURITY.md) 渠道可用；
- 保护默认分支，要求 CI 通过；不要公开 `platformd` 的 state 目录或签名密钥；
- 创建 GitHub Release 时：APK/服务端包使用版本化文件名和 SHA-256；如用 `--apk-url`，按 [deploy.md](deploy.md) 发布更新清单；
- 插件仓库与更新清单分离：插件仓库是签名 HTTPS 索引，不直接信任 GitHub raw 文件；更新清单由平台服务器提供。
