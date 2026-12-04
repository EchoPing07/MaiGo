# MaiGo 插件系统

> 本文是 MaiGo 插件模块的权威介绍，内容与当前 `main` 的实现保持一致。
>
> 插件运行时由 `internal/plugin_runtime` 独立维护：宿主只负责发现、安装、注册、配置、授权、调度与生命周期；插件执行分为**进程内原生实现**、**`go_native` 子进程**与**独立 `python_bridge`（gRPC）**三种形态。WebUI 继续复用 MaiBot 原版 Dashboard，HTTP/WebSocket 契约由 `internal/webui/routers/plugin/` 实现。

---

## 1. 执行形态

| 形态 | 载体 | 通信 | 代码入口 |
| --- | --- | --- | --- |
| 进程内原生 | 随主程序编译 | 直接 Go 调用 | `plugins/built_in/`、`internal/platform_io/drivers/` |
| `go_native` | `bin/<GOOS>-<GOARCH>/plugin(.exe)` 子进程 | `stdin`/`stdout` 行分隔 JSON-RPC（单帧 16 MiB，支持分帧） | `plugins/sdk` + `internal/plugin_runtime/host/go_plugins.go` |
| `python_bridge` | 独立 Python 进程或容器 | gRPC 双向流，JSON 负载保真大整数 | `python_bridge/maigo_bridge/` |

- **进程内原生**：
  - `builtin.chinese-typo`（`plugins/built_in/chinese_typo/`）：注册 `maisaka.reply.after_split` 与 `maisaka.replyer.before_request` Hook。
  - `builtin.plugin-management`：在 `NewHost()` 注册 `/pm`（`/插件管理`）命令兜底。
  - 三类进程内适配器：`qq_official`、`telegram`、`weixin_clawbot`，详见 [ADAPTERS.md](./ADAPTERS.md)。
- **`go_native`**：遵循 `MaiGo/plugins/sdk` 的 `ContractVersion = "2.23.0"` 与 `WireVersion = 1`；宿主通过 `artifact.Prepare` 校验目标平台并缓存可执行文件，再由 `artifact.Process` 拉起。
- **`python_bridge`**：直接运行遵循 `maibot-plugin-sdk 2.23.0` 契约的 `plugin.py` 及其 PyPI 依赖；宿主不再解析或转译 Python 源码，也不再调用宿主侧 `pip`/`uv`。

---

## 2. 目录结构

```text
plugins/
├── sdk/                     # Go 原生插件 SDK（plugin.go / peer.go）
├── snowluma_adapter/        # 独立 OneBot 消息网关
└── built_in/
    └── chinese_typo/        # 进程内错字插件

python_bridge/
├── pyproject.toml / uv.lock
├── Dockerfile
├── maigo_bridge/
│   ├── client.py            # 长度前缀 JSON 双向帧客户端、心跳、重连
│   ├── manager.py           # 插件发现、依赖排序、注册与生命周期
│   ├── sdk_compat/          # maibot_sdk 兼容层
│   ├── env_manager.py       # 插件依赖安装（uv pip）
│   └── manifest.py / log_bridge.py
└── tests/

internal/plugin_runtime/
├── host/                    # Host、注册表、能力授权、组件与网关
├── grpcbridge/              # Python Bridge 服务端、帧协议、会话与托管进程
├── capabilities/            # 105 项宿主能力与上传额度
├── hooks/                   # Hook 规格与分发
├── hostports/               # 主程序端口桥接
├── artifact/                # go_native 产物校验与进程托管
├── circuitbreaker/ provider_formats/
├── manifest_*.go            # Manifest 解析、校验、冲突与版本匹配
├── plugin_paths.go host_wiring.go
└── ...
```

---

## 3. 发现与形态判定

`Host.InstalledPluginDirs()`/`Host.PluginDirs()` 汇总插件根目录：

1. `MAIBOT_PLUGIN_DIRS`（平台路径分隔符分隔）。
2. 未设置时使用 `plugins/built_in`（项目根）与实例 `<instance>/plugins`。
3. 再回退到当前工作目录下的 `data/plugins` 与 `plugins`。

`artifact.PackageMode(dir)`：

1. 存在当前平台 `bin/<GOOS>-<GOARCH>/plugin`（Windows 为 `plugin.exe`）→ `go_native`，优先于 `plugin.py`。
2. 存在 `plugin.py` → `python_bridge`。
3. 其余目录不按可执行插件加载。

`python_bridge` 的候选插件由 `Host.PythonBridgePlugins()` 扫描：跳过 `go_native`、进程内原生适配器、已阻断插件与已禁用插件。

---

## 4. Manifest 与校验

- `_manifest.json`（`manifest_version: 2`，不超过 1 MiB）声明 `id`、`version`、`host_application`、`sdk`、`capabilities`、`plugin_dependencies`、`python_package_dependencies`、`llm_providers` 等字段。
- `ManifestValidator` 校验结构与 Host/SDK 版本范围；`debug.force_plugin_compatibility`（或 `MAIBOT_FORCE_PLUGIN_COMPATIBILITY=1`）跳过版本范围拒绝。
- 宿主只校验 `python_package_dependencies` 的声明格式，实际安装由 `python_bridge/maigo_bridge/env_manager.py` 在插件加载时完成。
- `manifestConflictScanner` 隔离重复插件 ID、同 `client_type` 的 LLM Provider 冲突，并阻断已并入主程序的 `sengokucola.desktop-pet`。
- 配置路径：内置插件 `<instance>/config/builtin_plugins/<dir>/config.toml`；第三方插件保留在插件目录的 `config.toml`。

---

## 5. Host 生命周期

### 5.1 go_native

1. `Host.StartGoPlugins` 收集全部 `go_native` 插件，按 `plugin_dependencies` 拓扑重试激活。
2. `applyGoPlugin` → `artifact.Prepare` → `openGoPlugin`：立即 `plugin.describe` 校验 `wire_version`、插件 ID 与版本。
3. `describeGoPlugin` 预校验组件、Hook/Event 订阅、LLM Provider 与 `webui.json`；`plugin.validate_config` 规范化配置。
4. `plugin.activate` 打开调用门闩并传入 `config_data`、`source_dir`、`data_dir`、`runtime_dir`。
5. 配置热更新通过 `plugin.config_updated`；替换流程先启动候选实例，再排空旧实例，失败时回滚到旧实例。

宿主反向回调通过 `cap.call`、`host.route_message`、`host.update_message_gateway_state` 进入 Host；`plugins/sdk` 的 `Context` 提供对应方法。

### 5.2 python_bridge

1. `Host.PythonBridgeController` 由 `grpcbridge.Server` 实现。
2. 托管模式（`managed`）：仅当存在启用中的 Python 插件时拉起 `python_bridge` 子进程；无启用插件时关闭。
3. 远程模式（`remote`）：主核监听固定地址，外部 `python_bridge` 主动拨号并注册插件。
4. `plugin_market` 在安装、升级与启停时调用 `Host.EnsurePythonBridgePlugin`，等待目标插件注册完成。

帧协议契约见 `internal/plugin_runtime/grpcbridge/wire.go` 与 `python_bridge/maigo_bridge/client.py`：单条双向帧连接（UDS / TCP+TLS）复用多个插件，控制字段强类型，`args`/`result`/`config_data` 等动态负载使用 UTF-8 JSON，避免大整数丢失精度。

---

## 6. 组件、能力与 WebUI

组件（`ComponentRegistry`）：

| 类型 | 宿主调度 |
| --- | --- |
| `TOOL` | `Host.ExecuteTool` → `plugin.invoke_tool` |
| `ACTION` | `Host.ExecuteTool` → `plugin.invoke_action`（legacy `TOOL`） |
| `COMMAND` | `Host.ExecuteCommand` → `plugin.invoke_command` |
| `HOOK_HANDLER` | `Host.EmitHook` → `plugin.invoke_hook` |
| `EVENT_HANDLER` | `Host.DispatchEvent` → `plugin.emit_event` |
| `MESSAGE_GATEWAY` | `host.route_message` / `host.update_message_gateway_state` |
| `HOME_CARD` | `Host.HomeCards` |
| `REPLY_EXTENSION` | `plugin.invoke_reply_extension` |

- 权限：`CapabilityAuthorization` 只允许 Manifest 声明过的能力；`cap.call` 还要求插件处于激活期。
- 105 项能力全表与端口接线见 [docs/plugin-capabilities.md](docs/plugin-capabilities.md)。
- WebUI 路由在 `internal/webui/routers/plugin/`，覆盖市场、ZIP 安装、启停、重载、配置表单、组件、命令、卡片、声明式页面与用量。
- 声明式页面使用 `webui.json`；配置表单支持 `x-widget: target`（[docs/plugin-target-selector.md](docs/plugin-target-selector.md)）。
- 桌宠按钮通过 `DesktopPetButton` 贡献（[docs/desktop-pet.md](docs/desktop-pet.md)）。

---

## 7. 环境变量

| 变量 | 作用 |
| --- | --- |
| `MAIGO_GRPC_BRIDGE_MODE` | `managed`（默认）/ `remote` / `disabled` |
| `MAIGO_GRPC_BRIDGE_LISTEN` | 监听地址；managed 留空自动选择实例套接字或回环端口 |
| `MAIGO_GRPC_BRIDGE_TOKEN` | 远程模式共享令牌；managed 自动生成 |
| `MAIGO_GRPC_TLS_CERT` / `MAIGO_GRPC_TLS_KEY` / `MAIGO_GRPC_TLS_CA` | 可选 TLS |
| `MAIGO_PYTHON_BRIDGE_BIN` / `MAIGO_PYTHON_BRIDGE_DIR` | 托管模式入口覆盖 |
| `MAIBOT_PLUGIN_DIRS` | 额外插件扫描根目录 |
| `MAIBOT_PLUGIN_PROJECT_ROOT` | 定位 `plugins/built_in` 与 `python_bridge` |
| `MAIBOT_FORCE_PLUGIN_COMPATIBILITY` | 跳过 Manifest 版本范围限制 |
| `MAIBOT_INSTANCE_DIR` | 实例根目录 |

`python_bridge` 自身使用 `MAIGO_BRIDGE_MODE`、`MAIGO_GRPC_BRIDGE_TARGET`、`MAIGO_GRPC_BRIDGE_TOKEN`、`MAIBOT_PLUGIN_DIRS`、`MAIGO_BRIDGE_DATA_DIR`，详见 [python_bridge/README.md](python_bridge/README.md)。

---

## 8. 开发与验收

### 8.1 Go 原生插件

```text
my-plugin/
├── _manifest.json
├── bin/linux-amd64/plugin
└── main.go
```

```go
package main

import "MaiGo/plugins/sdk"

func main() {
	_ = sdk.Serve(sdk.Plugin{
		Metadata: sdk.Metadata{
			ID:      "author.my-plugin",
			Version: "1.0.0",
			Components: []sdk.Component{{
				Type:     "COMMAND",
				Name:     "ping",
				Metadata: map[string]any{"pattern": "^/ping$"},
				Invoke: func(ctx *sdk.Context, args map[string]any) (any, error) {
					return []any{true, "pong", 1}, nil
				},
			}},
		},
	})
}
```

`Metadata.ID`/`Version` 必须与 `_manifest.json` 一致；`stdout` 专用于宿主 JSON-RPC，日志写 `stderr`。构建 `go build -o bin/<GOOS>-<GOARCH>/plugin .`。

### 8.2 Python 插件

按 `maibot-plugin-sdk` 契约编写 `_manifest.json` 与 `plugin.py`，放入实例 `plugins/` 或通过 WebUI 安装。`python_bridge` 会解析依赖、安装缺失包、注册组件并转发调用。

### 8.3 验证命令

```sh
cd python_bridge && uv run pytest

go build ./...
go vet ./...
go test ./internal/plugin_runtime/... ./plugins/sdk/... ./internal/plugin_market/... ./internal/host/... ./internal/bootstrap/... ./internal/webui/routers/plugin/...
go test ./test -run "TestPythonBridge|TestNativeGoPluginWebUILifecycle|TestHTMLRenderPluginCapability|TestNativeChineseTypo|TestNativeGoPluginGatewayCallbacks"
```

---

## 9. 相关文档

| 文档 | 内容 |
| --- | --- |
| [docs/plugin-runtime-agents.md](docs/plugin-runtime-agents.md) | 插件模块的维护约束与验收口径 |
| [docs/plugin-capabilities.md](docs/plugin-capabilities.md) | 105 项宿主能力与端口接线 |
| [docs/plugin-provider-formats.md](docs/plugin-provider-formats.md) | LLM Provider 语音与联网格式 |
| [docs/plugin-target-selector.md](docs/plugin-target-selector.md) | 配置表单目标选择器 |
| [docs/desktop-pet.md](docs/desktop-pet.md) | 桌宠按钮与插件控制 |
| [ADAPTERS.md](./ADAPTERS.md) | 原生适配器与消息网关 |
