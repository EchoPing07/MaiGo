# AGENTS

本目录是 MaiGo 独立维护的插件系统。宿主负责发现、安装、注册、配置、授权、调度、升级和卸载。插件源码与资源放在仓库根目录的 `plugins/`，业务服务通过宿主能力端口接入。

## 原版 WebUI 契约

- 以 MaiBot 的 `src/webui/routers/plugin/` 和原版 Dashboard 调用为准，保持路由、请求和响应字段、鉴权、HTTP 状态、WebSocket 进度、取消及错误语义完整对齐。继续复用原版 Dashboard。
- MaiGo 的入口在 `internal/webui/routers/plugin/`。路由通过统一的宿主接口管理三种执行形态，覆盖市场和 ZIP 安装、启停、重载、升级、卸载、配置表单、原始配置、组件、命令、首页卡片、Hook、声明式插件页面与用量。
- 列表、版本、配置和运行状态从宿主的注册记录及实际加载结果读取。执行形态与运行诊断由宿主处理，通过上游已有状态和错误字段反馈。

## 三种执行形态

1. **进程内原生插件**。随主程序编译，通过同一套 `Host` 组件、Hook、能力接口注册。内置插件与三类进程内适配器的行为对齐原版 Python 实现。
2. **Go 原生插件（`go_native`）**。提供与 MaiBot SDK 对应的 Go 编程接口（`MaiGo/plugins/sdk`）。对齐 `_manifest.json`、插件 ID 和版本、生命周期及配置热更新、组件声明、权限和能力调用的语义。入口为 `bin/<GOOS>-<GOARCH>/plugin`（Windows 为 `plugin.exe`），通过 `stdin`/`stdout` 行分隔 JSON-RPC 通信；`WireVersion = 1`、单帧上限 16 MiB。宿主与插件协商后可分帧传输大消息。
3. **Python 插件（`python_bridge`）**。输入为遵循 `maibot-plugin-sdk 2.23.0` 契约的 `plugin.py` 与 `_manifest.json`。宿主不解析或转译 Python 源码，也不在宿主侧安装依赖；插件由独立 `python_bridge` 进程通过长度前缀 JSON 双向帧连接（UDS / TCP+TLS）加载并注册。支持本地按需托管（`managed`）与独立进程/容器主动拨号（`remote`）两种模式。

同一插件目录同时存在当前平台 Go 产物与 `plugin.py` 时，宿主选用 `go_native`。`bash`/Python 依赖由 `python_bridge` 管理，宿主只做 Manifest 声明与冲突校验。

## 注册、安装与升级

- 三种形态共用清单校验、配置与数据目录、能力授权、组件注册及生命周期。每个 Bot 实例内同一插件 ID 同时只有一个生效实现。
- `go_native` 安装与升级由 `artifact.Prepare` 校验目标平台，并可先启动候选实例再排空旧实例；失败时恢复旧实例。
- Python 插件安装、升级与启停通过 `Host.EnsurePythonBridgePlugin` 等待 `python_bridge` 完成注册；升级保留已有配置与数据目录。
- 帧协议契约见 `internal/plugin_runtime/grpcbridge/wire.go` 与 `python_bridge/maigo_bridge/client.py`：单条全双工连接复用多个插件，控制字段强类型，动态业务负载使用 UTF-8 JSON 保持大整数精度。
- 桌宠、首页卡片、LLM Provider、消息网关与声明式 WebUI 的契约对三种形态一致。

## 验收

- 分别用实际产物验证新装、升级、启停、重载、卸载和 WebUI 管理链路。核对实际加载的版本、依赖、配置、数据及组件行为，并检查同一插件 ID 的重复注册。
- `go_native` 覆盖 `plugin.describe`、能力授权、网关回调与配置热更新。
- Python 插件用 `python_bridge` 的托管与远程两种模式验证注册、工具/命令/Hook 调用、断线重连与热更新；`cd python_bridge && uv run pytest` 覆盖 SDK 兼容层。
- 局部测试放在仓库根目录的 `test/`，运行方式见 [PLUGINS.md](../PLUGINS.md)。
