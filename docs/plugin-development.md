# 插件开发指南

本文是插件开发入口；完整打包/仓库步骤见 [plugin-authoring.md](plugin-authoring.md)，Host API 细节见 [host-api.md](host-api.md)，设计与信任边界见 [design/plugins/README.md](../design/plugins/README.md)、[design/server/plugins/README.md](../design/server/plugins/README.md)。

## 插件能做什么

```text
Plugin Package（分发单位）
  ├─ Server Plugin（独立进程）：实现 Capability 或扩展
  ├─ 可选 Client Extension（declarative / web）
  └─ manifest / 资源 / 版本约束
```

服务端插件通过本地 RPC 与平台通信：内核转发客户端请求，插件通过 Host API 注册实例、创建/写流、注册 Web 应用等。首方内置示例：

- 独立进程插件：`plugins/pty`、`plugins/fs`、`plugins/hostterm`
- 受管内置应用插件：`cmd/platform-dsh`、`cmd/platform-code-server`、`cmd/platform-browser`

## 最小开发流程

```bash
# 参考示例（示例插件在 examples/plugins/echo）
go run ./cmd/platform-plugin keygen --out dist/plugin-keys
go run ./cmd/platform-plugin pack --source examples/plugins/echo --out dist/echo-1.0.0.tgz
go run ./cmd/platform-plugin index --packages dist --repo-id local \
  --key dist/plugin-keys/ed25519.key --out dist/repo
# 配置 [[pluginRepos]] 指向 HTTPS 索引，再：
platform plugins available --repo local
platform plugins install dev.example.echo --repo local --version 1.0.0 --wait
platform plugins enable dev.example.echo
```

完整 manifest v1、包布局、签名仓库、安装/更新/回滚/移除见 [plugin-authoring.md](plugin-authoring.md)。本地调试可先运行独立插件二进制并让内核握手；插件通过 `--socket`/`--data-dir` 由 `pluginhost` 启动。

## Manifest 与 Host API 权限

manifest 声明插件 ID、版本、提供的能力/扩展、需要的 HostAPI 方法。服务端内核执行：

```text
manifest.hostAPI: ["host.workspace.list","host.workspace.get","host.instance.register","host.stream.open","host.stream.write"]
```

- 只有声明且被调用的 `host.*` 才允许；`webapp` 分组展开为 `host.webapp.register`/`unregister`；
- Web 应用插件还必须具备 `webapp.runtime.v1` 能力；
- `host.workspace.get` 返回的 `root` 只用于插件内部文件操作，不得写入日志、客户端结果或错误；
- 插件错误使用共享错误对象，不能返回宿主机绝对路径/堆栈/秘密。

Host API 完整方法表与参数见 [host-api.md](host-api.md)。当前方法：

```text
host.session.get
host.workspace.list / get
host.instance.register / unregister
host.stream.open / write
host.webapp.register / unregister
```

## 插件边界与版本

- 插件是独立子进程；插件崩溃不应拖垮平台，受管内置插件可由插件管理器控制启停/回滚。
- 目前插件与平台同 UID，**没有 OS 沙箱**；只接受受信任/签名仓库插件，公共市场未开放。
- 握手包含插件版本/能力；内置 `pty`/`fs` Host API 版本与内核匹配，不匹配时插件被禁用并报告，不做静默降级。
- 平台所有者保留 capability 名称（如 `platform.*`、`webapp.*`）和平台级服务；普通插件通过声明获得自己的 capability。
- 客户端 Renderer 由平台提供；插件可附带 declarative/web 客户端扩展（见 [design/client/extensions.md](../design/client/extensions.md)），不能自带不受控的原生桥。

## 测试插件

```bash
go test ./plugins/... ./internal/pluginhost ./internal/hostapi ./pkg/pluginkit
go test ./internal/pluginmgr ./cmd/platform-plugin
```

手写测试主机/假 HostClient 可用 `pkg/pluginkit`；平台集成测试参考 `internal/kernel/e2e_test.go` 与 `examples/plugins/echo`。

## 安全与发布

- 不记录 token、Cookie、配对码、密钥、文件内容或终端输入输出；只使用 Host API 的标准字段。
- 插件安装等价于授予服务用户代码执行权限；签名索引只证明来源，不等同沙箱。
- 第三方插件发布前确认依赖许可证；不要复制 GPL/AGPL 代码到平台或插件包。
- 当前不开放公共市场；新外部插件应先在本地受信任仓库验证。
