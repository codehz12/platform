# code-server profile 同步（Wave 16）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 16 已实现（2026-12-28）；默认关闭，线上未启用 |
| 范围 | 从桌面 VS Code user profile 安全同步常用配置到 code-server 独立 profile；可选同步扩展目录；不共享 globalStorage/登录态/整个 `~/.config/Code`；不绑定 VS Code 版本 |
| 相关 | [code-server.md](code-server.md)、[deploy.md](../../docs/deploy.md) |

## 1. 配置

`[code-server]` 新增（默认关闭，显式启用；仅本机配置）：

```toml
sync_profile = true
profile_source = "/home/<user>/.config/Code/User"   # 桌面 VS Code User 目录
sync_extensions = false                            # 可选；默认关闭，防止大目录/许可证问题
extensions_source = "/home/<user>/.vscode/extensions"
```

- `sync_profile=true` 要求 `profile_source` 为非空绝对目录；可执行/存在检查；禁止与 `user_data_dir`/目标相同？
- `sync_extensions=true` 要求 `extensions_source` 为非空绝对目录；`extensions_dir` 保持独立（不得直接指向桌面目录）。
- 仍禁止个人 code-server 数据目录（既有 `isPersonalCodeServerDir`）；不自动修改配置或写 secrets。
- 同步在 platformd 启动、code-server 插件启动前执行；失败只 warning 并继续启动（不阻塞主服务/插件），写日志不含桌面路径之外的敏感内容（路径本身可日志？只写计数/状态；不写文件内容）。`sync_profile` 关闭时完全不变。

## 2. 同步内容（安全子集）

从 `profile_source` 复制到 code-server `user_data_dir/User`：

- `settings.json`、`keybindings.json`、`tasks.json`、`launch.json`（若存在）；
- `snippets/` 目录（若存在，递归复制）；
- 不复制：`globalStorage/`、`workspaceStorage/`、`state.vscdb*`、secrets、`History`、缓存、`profiles`（除非以后单独设计）。
- 源文件不存在时保留目标现有文件；不删除目标中其他文件；覆盖写入用临时文件+fsync/rename，目标权限 0600/目录 0700；保留源文件内容。
- 桌面作为配置模板；code-server 里对 settings 的修改在下次同步会被覆盖（文档明确，双向同步不在本切片）。
- `sync_extensions=true` 时：扫描 `extensions_source` 的一级目录，排除 `.obsolete`/隐藏文件/非目录；把目标 `extensions_dir` 中不存在的扩展目录复制过去（先 `.partial` 临时目录再 rename；失败清理，保留目标既有）；已存在同名目录默认跳过，不删除/不覆盖 code-server 自己安装的扩展；扩展目录权限保留（不扩大 0700 根目录）。同步可能很大/慢；首次启动可能延迟；包内容只在同机复制。
- 扩展兼容性/许可证由用户负责：桌面 VS Code 与 code-server 版本可能不同，Microsoft 专有扩展可能不允许/decode；文档提示优先 Open VSX/确认许可证，失败不会破坏已有扩展。

## 3. 测试

- 配置：字段解析/默认/绝对路径/必填/冲突/非法目录/个人 code-server 目录拒绝；现有配置不变。
- 同步：只复制白名单文件+snippets；忽略 globalStorage/secrets/state.vscdb；源缺失保留目标；原子覆盖/权限；不删除目标其他配置；扩展 copying/跳过已存在/.obsolete/隐藏/失败清理/空目录；大目录不加载到内存；关闭时 no-op；警告不阻断。
- 集成：platformd 在 code-server 启动前调用；enable=false/sync=false no-op；安全日志。

## 4. 实现记录（2026-12-28）

- 配置：`internal/config/config.go` 新增 `CodeServerSyncProfile/CodeServerProfileSource/CodeServerSyncExtensions/CodeServerExtensionsSource`；`load.go` 解析 `sync_profile/profile_source/sync_extensions/extensions_source`（默认 false/空）；`validate.go` 校验非空、绝对、存在目录、拒绝个人 code-server 目录、NUL、源与目标 `user_data_dir/extensions_dir` 重叠（默认目标按 `<state.dir>/code-server/...` 推导）。`platform setup` 不新增交互项，但编码/继承时保留这四个字段，避免重写配置丢失。
- 同步：`internal/codeserver/sync.go` 提供 `SyncProfile(ctx, SyncOptions) (SyncResult, error)`。profile 仅白名单四个文件和 `snippets/` 递归；不跟随源符号链接/特殊文件；原子写入 = 同目录临时文件、`fsync`、`rename`、目录 `fsync`，文件 0600/目录 0700；不删除目标其他文件，源文件缺失保留目标。扩展扫描一级目录，跳过隐藏/`.obsolete`/非目录/符号链接；缺失扩展复制到扩展根 `.partial-*` 后 rename，保留源权限/可执行位；已存在目标扩展跳过；失败清理临时树并继续其他扩展，错误详情有界（8 条）并返回聚合计数。
- 接线：`cmd/platformd/webapp.go` 的 `configureCodeServerPlugin` 在目标目录解析后、pluginhost 启动前调用同步并传入 logger；失败 warning（含计数）后继续以原 spec args 启动；双开关关闭时严格 no-op，不创建目录。
- 测试：`internal/config/codeserver_test.go`（解析/默认/必填/相对/缺失/文件/个人目录/重叠/NUL）、`internal/codeserver/sync_test.go`（白名单+忽略 secrets+保留目标+权限+临时文件、符号链接跳过、缺失源文件/源目录、no-op、扩展复制/跳过/权限/.obsolete/部分失败清理/继续）、`cmd/platformd/webapp_bindings_test.go`（接线成功、失败 warning 不阻断、关闭 no-op）、`cmd/platform/setup_test.go`（字段保留）。
