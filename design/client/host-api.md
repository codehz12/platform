# 客户端 Host API

客户端 Host API 是 Shell 向 Renderer（以及未来受控的客户端扩展）提供的宿主能力集合。P0 只有内置 Renderer 使用它；它不是网络协议的一部分，也不直接访问服务端。

能力请求和流由 Renderer Context 里的**能力客户端**处理（见 [renderers/README.md](renderers/README.md)）；本页只列宿主服务。

## P0 服务

| 服务 | 方法（概念） | 用途 | PWA 实现与限制 |
|---|---|---|---|
| 视图信息 | `view.setTitle(viewId, title)` | 设置标签页标题（终端可来自 OSC 标题、文件可来自当前路径） | 纯本地；不向服务端发请求 |
| 剪贴板 | `clipboard.readText()` / `clipboard.writeText(text)` | 终端复制/粘贴、文件路径复制 | `navigator.clipboard`；通常需要用户手势与权限，拒绝时返回错误 |
| 文件选择 | `files.pick({multiple?, accept?})` | 上传时选择本地文件 | `<input type="file">` / File API；得到 File 对象供 Renderer 分块读取 |
| 文件保存 | `files.save({name, blob})` | 下载完成后交给浏览器保存 | Blob + 临时链接触发下载；大文件会占用页面内存，P0 接受此限制 |
| 本地存储 | `store.get/set/remove(namespace, key, value)` | 视图的本地偏好（例如文件视图排序、终端字体大小） | 浏览器本地存储；只存 UI 偏好，不存业务权威状态或设备私钥 |
| 通知（可选） | `notify({title, body})` | 后台任务完成/终端 bell 等提示 | 浏览器 Notification API + 权限；不可用或被拒绝时不阻塞主流程 |
| 连接状态 | 由 Shell 提供只读状态/事件 | Renderer 展示“连接中/已断开”等界面 | 不提供底层 socket |

P0 **不提供**：任意本地命令执行、任意文件系统浏览、键盘事件注入、原生窗口/菜单、系统托盘、NFC/USB 等。键盘和 IME 由 Renderer 通过浏览器输入事件处理（终端 Renderer 用 xterm.js 转成字节流），不是 Host API 的注入接口。

## 作用域与权限

- Host API 按 View 注入：Renderer 只能操作自己的视图/存储命名空间；`viewId` 由 Shell 保证。
- `view.setTitle` 只能改当前视图的标题；不能创建/关闭其他视图或改全局布局。
- 剪贴板、文件选择、通知等受浏览器权限策略约束；方法返回明确错误（如 `host.permission_denied`、`host.unavailable`），Renderer 必须展示失败而不是假装成功。
- Renderer 不能拿到设备私钥、认证 token 或原始 WebSocket；凭据只在连接层内部使用。
- 未来客户端扩展（插件母）若接入，Host API 需要按声明权限裁剪并可能要求用户授权；P0 只服务内置 Renderer，不实现扩展权限系统。

## 与 PWA 页面的关系

- Host API 的实现位于 [pwa.md](pwa.md) 描述的浏览器适配层；接口不依赖具体 UI 框架。
- 本地保存的 UI 偏好与 Shell 的布局/视图定义是**客户端本地数据**，不进入服务端 Session，也不通过协议同步。
- 断网时 Host API 仍可用（剪贴板、文件选择、本地偏好），但涉及服务端的能力操作会失败并显示连接状态；Host API 不代做离线队列。
- 页面刷新后 Renderer 的临时状态丢失；Host API 的本地偏好按命名空间保留。
