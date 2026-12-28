# 客户端可编辑的部分插件配置（Wave 17）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 17 已实现并线上/模拟器/ARM64 VM 验证（2026-12-28） |
| 范围 | owner/local 可在 PWA 管理→配置编辑有限插件配置，写入 stateDir 覆盖文件，重启 platformd 生效；不编辑秘密/命令/仓库信任根/TLS/监听 |
| 相关 | [admin.md](admin.md)、[code-server.md](code-server.md)、[management-actions.md](../client/management-actions.md) |

## 1. 允许编辑的白名单

仅以下非秘密字段：

```text
hostterm.enabled        bool
hostterm.sources        string[] subset ["tmux","screen"]
codeServer.workspace    string (空=使用默认工作区；非空必须是存在绝对目录)
codeServer.syncProfile  bool
codeServer.syncExtensions bool
codeServer.profileSource string (syncProfile=true 时必须存在绝对目录)
codeServer.extensionsSource string (syncExtensions=true 时必须存在绝对目录)
```

不允许：命令、监听/TLS、repo URL/公钥、admin mode/remote、DSH attach/secret、code-server auth/user_data_dir/extensions_dir、hostRoot 任意文件路径、任意未知键。所有 path 仍受既有配置校验（不得指向个人 code-server 数据目录、不得与目标重叠）。

## 2. 存储与生效

- 覆盖文件 `<stateDir>/plugin-settings.json`（0600，原子写，目录0700）；不修改 `~/.config/platform/config.toml`（保留用户注释/秘密）。
- 启动时：`config.Load` → `pluginsettings.Open(path, cfg)` 应用覆盖并保存 base snapshot → `cfg.Validate` → 正常装配；覆盖文件损坏/非法启动失败。
- 覆盖字段为可选；get 返回有效值（base + overlay）。update 校验通过后写 overlay，返回 `{restartRequired:true, settings}`；变更在下次 platformd 重启后生效；reset 删除 overlay 恢复 config.toml 值（也需重启）。不改插件 enable/disable 热状态（仍走插件中心）。
- 文件权限/原子写同 state；不记录配置值（尤其路径）到日志/审计，只记录 op/ok/code。

## 3. AdminService ops

只读/写、`platform.admin.v1`，**local + owner 远程允许；managed 远程拒绝 `admin.local_only`**（路径/主机配置仍属于本机管理员面）：

```text
pluginSettings.get    {} -> {settings:{hostterm:{enabled,sources}, codeServer:{workspace,syncProfile,syncExtensions,profileSource,extensionsSource}}, restartRequired:true}
pluginSettings.update {settings:{<完整白名单对象>}} -> {settings, restartRequired:true}
pluginSettings.reset  {} -> {settings, restartRequired:true}
```

- 严格参数：未知字段/错误类型/非法 sources/非法路径/未满足条件返回 `admin.invalid_request`；未知 op 不产生审计。
- update 的 `settings` 必须包含完整白名单对象（`hostterm.enabled/sources` 与 `codeServer` 全部 5 个字段），缺字段、`null`、未知键都返回 `admin.invalid_request`；建议 UI 每次提交全量对象；reset 删除 overlay。
- `pluginSettings.get` 同样只允许 local 与 owner 远程；managed 远程返回 `admin.local_only`。get 只读不产生审计事件。
- 策略/审计：owner 远程与 local 可调用；managed 远程返回 admin.local_only；变更 op 进入审计（不记录值）；get 只读不产生事件。owner 远程仍受 audit/确认 UI。
- 有效设置校验复用 `config.Config.Validate`/既有函数，确保合并后配置合法。

## 4. PWA 配置 tab

- 管理→配置 owner 模式显示结构化表单（非 owner/受管只读锁定说明）：
  - Hostterm 启用开关 + tmux/screen 复选；
  - code-server 工作区、syncProfile/syncExtensions 开关、profileSource/extensionsSource 输入；
  - 保存按钮 `data-action="config-save"`、恢复 config.toml `config-reset`、刷新 `config-refresh`；
  - 说明“保存到 stateDir 覆盖文件；重启 platform.service 后生效；不显示/修改秘密和仓库信任根”；
  - 保存成功显示重启命令文本（可复制，不自动执行）；校验/保存错误显示原因；表单加载失败不影响其他 tab；保存中禁用防重复。
- 所有文本 textContent；路径仅 owner 显示；不把配置值写 localStorage/URL/日志；卸载/切换 tab 防止晚到响应写 DOM。
- **管理→诊断** 仍保留配置只读/锁定说明；不改变仓库/DSH secret/TLS/监听本地-only边界。

## 5. 测试

- Server：overlay load/apply/validate/atomic permissions；get/update/reset 严格参数、非法字段/path/sources、secret 不返回、restartRequired；managed remote local_only、owner remote/local 权限、审计不泄值；config base 不被修改；损坏 overlay 启动失败；重启后生效；reset 恢复。
- Client：AdminClient 严格解析/调用；配置表单 owner 显示/非 owner 隐藏、加载/保存/重置/错误/禁用重复/卸载晚到响应；不显示 secrets；现有测试回归。
- 线上/模拟器：owner 客户端保存一项非敏感设置（如 hostterm.enabled），确认 overlay 文件、重启后生效、恢复 config.toml；E2E 14 回退。

## 6. 实现记录（2026-12-28）

- 包：`internal/pluginsettings`，`Store` 持有 `base` 快照（深拷贝配置，不随调用方 cfg 或后续写操作变化）与当前 overlay；`Open(path, cfg)` 读取/校验/应用；`Get()/Update(Settings)/Reset()`。`Update` 每次基于 base 合并 candidate，调用 `config.ApplyOptionalPlugins` 派生 hostterm/code-server 插件声明后执行 `config.Config.Validate`；校验失败不写文件、不改 overlay。`Reset` 幂等删除 overlay。
- 文件：`<stateDir>/plugin-settings.json` 顶层只含 `hostterm`/`codeServer`，值仍为白名单字段。Update 写入完整对象；Open 也接受只写部分字段的手写 overlay（未出现的字段沿用 base）。读文件不创建 stateDir；首次写入时以 0700 创建/收紧目录，临时文件 0600 + fsync + rename + fsync 目录。拒绝符号链接/非普通文件 overlay。读取错误映射 `ErrUnavailable`；损坏/未知键/类型错误/合并后校验失败映射 `ErrInvalid`，错误文本不回显路径或配置值。
- 启动顺序：`cmd/platformd` 的 `loadConfigWithPluginSettings` 执行 `config.Load` →（state.dir 为绝对路径时）`pluginsettings.Open` 应用 overlay → `cfg.Validate`。损坏或非法 overlay 直接使启动失败并保留原 cfg。store 通过 `kernel.Deps.PluginSettings` 接口注入；该接口为 `Get/Update/Reset`，nil 时三个 op 返回 `unavailable`。
- admin：`adminKnownOps` 增加 get/update/reset；get 只读，update/reset 进入 `adminMutatingOps` 审计；三个 op 都列入 `adminLocalOnlyOps`，managed 远程返回 `admin.local_only`，owner 远程与 local 允许。`admin.invalid_request` 用于严格参数与 `ErrInvalid`，其余 store 失败和 nil store 返回 `unavailable`。审计/slog 仅记录 op/角色/ok/code，不包含 settings 值、路径或 overlay 内容。
- 辅助：`config.ApplyOptionalPlugins`（导出的幂等封装）供 overlay 应用后重建派生内置插件声明（尤其 hostterm enabled/sources）。`config.Load` 的行为与 config.toml 均未改变；overlay 仅修改白名单字段。
- 测试：`internal/pluginsettings` 覆盖路径、应用/部分 overlay、校验失败、原子写/权限、损坏/未知/非法 overlay、symlink、base 快照不变、重启续用与 reset；`internal/kernel/admin_plugin_settings_test.go` 覆盖 get/update/reset 形状、严格参数、nil store、local/owner 远程/managed 远程策略、审计与日志不泄值；`cmd/platformd/pluginsettings_test.go` 覆盖启动顺序接线与损坏 overlay 启动失败。
- 未改 `docs/`、`deploy/`、客户端/Android；部署与用户文档集成由父任务处理。
