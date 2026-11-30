# MaiGo 插件系统（唯一专属介绍文档）

> **文档定位**：本文是 **MaiGo 插件模块**在仓库中的唯一总入口与权威介绍文档，全部内容基于当前本地 `main`（`7e91a42`）真实代码实现核对编写。
>
> **核心结论**：MaiGo 的插件系统由 `internal/plugin_runtime` 独立维护。主启动链已**彻底移除 Python Runner 常驻子进程**（`internal/bootstrap/main.go` 不再调用 `StartRunner` / `StartRunnerGroups`），插件宿主只加载 **Go 可执行产物**（Go 原生插件或 Python 源码静态转译编译的 Go 产物）以及**随宿主编译的进程内内置插件/原生适配器**；同时完整复用 MaiBot 原版 WebUI（`internal/webui/routers/plugin/`）与 `MaiBot SDK 2.23.0` 契约语义。

---

## 1. 与 MaiBot 上游的核心差异

上游 MaiBot 的插件运行时依赖宿主机 Python 解释器、`venv`、`pip`/`uv` 与常驻 Python Runner 子进程（MsgPack RPC）；MaiGo 为实现单二进制与可控运行时，在保留 WebUI、Manifest 与能力语义契约的同时重构了执行架构：

| 维度 | MaiBot 上游（Python） | MaiGo 当前实现 |
| --- | --- | --- |
| **执行载体** | 常驻 Python Runner 子进程直接 `import` 执行 `plugin.py` | **仅加载 Go 产物**（`go_native` 预编译二进制 / `python_static` 静态转译编译出的二进制）及进程内内置 Go 实现；主链不再启动 Python Runner |
| **SDK 与通信协议** | Python `maibot-plugin-sdk` + UDS/NamedPipe/TCP MsgPack 帧 | Go `MaiGo/plugins/sdk`（`ContractVersion = "2.23.0"`, `WireVersion = 1`），通过子进程 `stdin`/`stdout` 行分隔 JSON（单帧上限 `16 MiB`）与宿主 `artifact.Process` 双向 RPC 通信 |
| **Python 插件兼容方式** | 直接运行任意 Python 代码及 PyPI 第三方库 | 由 `internal/plugin_runtime/translate` 使用 `gopapy/v2` 解析 AST，经静态检查、调用图与符号绑定后生成 Go 源码，调用 Go 工具链离线编译为可执行产物；遇到动态行为或未映射包在激活前报错定位（`文件:行:列: 原因`） |
| **依赖管理** | 运行期 `uv pip` / `pip` 补装 `python_package` | 清单中声明 `type: "python_package"` 的依赖在 `artifact.Prepare` 阶段直接拒绝（返回带位置诊断），`ManifestValidator` 对 Go/静态模式启用 `SkipPythonPackageDependencies = true`；仅保留 `plugin_dependencies`（插件间依赖拓扑）检查 |
| **内置插件与适配器** | 以 Python 包随 `src/plugins/built_in` 分发 | 错字与关键词插件（`builtin.chinese-typo`）、管理命令兜底（`builtin.plugin-management`）及四类官方/OneBot 适配器（`snowluma` / `qq_official` / `telegram` / `weixin_clawbot`）已进程内 Go 化，由宿主直接调度 |
| **历史 Runner 遗留代码** | 为唯一运行路径 | `host/runner.go`、`protocol/codec.go`、`transport/*`、`dependency_pipeline.go` 等模块仍保留在源码树中供历史单测与类型契约对齐使用，但主程序启动链已不再调用 |

---

## 2. 整体架构与代码地图

### 2.1 分层架构图

```mermaid
flowchart TB
    subgraph Bootstrap["主程序装配 (internal/bootstrap/main.go)"]
        Host["pluginruntime.Host (internal/plugin_runtime/host)"]
        Market["pluginmarket.Service (internal/plugin_market)"]
        WebUI["WebUI 插件路由 (internal/webui/routers/plugin)"]
        Agent["Maisaka Agent / EventBus / ToolRegistry"]
    end

    subgraph Modes["三类插件执行形态"]
        InProc["进程内内置实现<br/>builtin.chinese-typo<br/>builtin.plugin-management<br/>四类原生适配器 (NativeRuntime)"]
        GoNative["Go 原生插件 (go_native)<br/>bin/&lt;GOOS&gt;-&lt;GOARCH&gt;/plugin(.exe)<br/>基于 MaiGo/plugins/sdk"]
        PyStatic["Python 静态转译插件 (python_static)<br/>plugin.py -&gt; translate.Build -&gt; Go 产物<br/>嵌入 sdk.Sources + translate/runtime"]
    end

    subgraph Isolation["宿主机隔离与通信"]
        Prepare["artifact.Prepare<br/>校验清单/架构并复制到不可变缓存<br/>&lt;instance&gt;/data/plugin_runtime/go"]
        Proc["artifact.Process &lt;-&gt; sdk.Peer<br/>stdin/stdout JSON-RPC (16 MiB)"]
        Auth["CapabilityAuthorization<br/>105 项宿主能力 + p.calls 门闩"]
    end

    WebUI <--> Market
    Market -->|"PrepareGoPlugin / ReloadPlugins"| Host
    Agent <-->|"EmitHook / DispatchEvent / ExecuteTool / ExecuteCommand"| Host

    Host --> InProc
    Host -->|"ApplyPluginConfig / StartGoPlugins"| Prepare
    GoNative --> Prepare
    PyStatic --> Prepare
    Prepare --> Proc
    Proc -->|"cap.call"| Auth
    Auth -->|"hostports"| Agent
```

### 2.2 核心包与职责映射

| 路径 / 包 | 核心类型 / 入口 | 职责说明 |
| --- | --- | --- |
| `plugins/sdk` | `sdk.Plugin`、`sdk.Metadata`、`sdk.Context`、`sdk.Peer`、`sdk.Serve`、`sdk.Sources` | Go 原生插件（及转译产物）进程端 SDK；维护并发调用计数、优雅排空、`stdin`/`stdout` JSON-RPC 编解码与 `ctx.Call("cap.call", ...)` |
| `internal/plugin_runtime` | `NewHost`、`ManifestValidator`、`PluginManifest`、`manifestConflictScanner`、`PluginSourceWatcher`、`PluginConfigWatcher` | 集成层（对齐上游 `integration.py`）：向 `host.Host` 注入 `GoPluginValidator`、依赖流水线端口与冲突扫描器，提供路径解析与配置/源码监听 |
| `internal/plugin_runtime/artifact` | `artifact.Mode`（`ModeNative` / `ModeStatic`）、`artifact.Prepare`、`artifact.Open`、`artifact.Process` | 识别包形态、校验 `_manifest.json` 与 `buildinfo` 目标架构、将可执行文件复制到不可变缓存并拉起托管子进程 |
| `internal/plugin_runtime/translate` | `translate.Build`、`translate.Diagnostic`、`compiler`、`lowerer`、`translate/runtime` | 使用 `gopapy/v2/parser2` 解析 Python 包，执行静态语义检查与 Go 代码生成，调用本地 Go 工具链构建缓存产物 |
| `internal/plugin_runtime/host` | `Host`、`goPlugin`、`ComponentRegistry`、`CapabilityAuthorization`、`APIRegistry`、`LLMProviderRegistry` | 宿主核心：插件发现、热替换（`replaceGoPlugin`）、8 类组件与 API/Provider/WebUI 扩展管理、Hook/Event/Tool/Command 分发 |
| `internal/plugin_runtime/capabilities` | `CapabilitySpec`（105 项）、`RegisterHostCapabilities`、`UploadStore`、`UploadBudget`、`PluginUsageTracker` | 全表宿主能力实现与域边界定义，含上传额度控制与插件使用时长统计 |
| `internal/plugin_runtime/hooks` | `SpecRegistry`、`Registry`、`Subscription`、`DispatchResult`、`builtin_specs*.go` | 命名 Hook 规格与分发引擎（`blocking` / `observe` 优先级排序、`kwargs` 修改链、超时与熔断集成） |
| `internal/plugin_runtime/hostports` | `Sender`、`Gateway`、`Sessions`、`LLM`、`Render`、`Web`、`EmojiAdmin` | 将 `HostCapabilityDeps` 端口桥接到主程序真实服务（`SendService`、`PlatformIOManager`、`LLMRouter` 等） |
| `internal/plugin_runtime/circuitbreaker` | `circuitbreaker.Default()` | 插件/组件异常熔断器，状态通过 `/plugins/installed` 暴露给 WebUI |
| `internal/plugin_market` | `Service`、`runtimeHostAdapter`、`InstallRelease`、`Update` | 市场目录、Git/Release/ZIP 安装与升级、回滚协调（安装前后调用 `PrepareGoPlugin` / `ActivateInstalledPlugin`） |
| `internal/webui/routers/plugin` | `MountMarket`（`routes_plugins.go`） | WebUI HTTP/WebSocket 插件管理契约入口（安装、配置、启停、组件、声明式页面、图标与用量） |

---

## 3. 核心机制与运行生命周期

### 3.1 插件形态与入口判定

`artifact.PackageMode(dir)` 按固定优先级识别插件目录形态：

1. **Go 原生插件（`go_native`）**：存在常规文件 `bin/<GOOS>-<GOARCH>/plugin`（Windows 为 `plugin.exe`）。宿主启动时通过 `debug/buildinfo.ReadFile` 校验目标 `GOOS`/`GOARCH` 与当前宿主一致，且产物大小小于 `300 MiB`。**若同一插件目录同时存在 `bin/<GOOS>-<GOARCH>/plugin` 与 `plugin.py`，优先选用 Go 原生模式。**
2. **Python 静态转译插件（`python_static`）**：无当前平台原生二进制但存在常规文件 `plugin.py`。由 `translate.Build` 编译后缓存至 `<instance>/data/plugin_runtime/go/static/<digest>-plugin(.exe)`。摘要由 `GOOS`、`GOARCH`、Go 工具链版本、协议标记 `"python-static-v1"`、所有 `.py`/`_manifest.json` 源码以及内嵌 `plugins/sdk` 和 `translate/runtime` 源码共同计算。
3. **进程内内置插件**：不走子进程，随主程序直接编译并在 `Host` 中登记：
   - `builtin.chinese-typo`（源码位于 `plugins/built_in/chinese_typo/`）：注册 `maisaka.reply.after_split` 与 `maisaka.replyer.before_request` 两个 Hook，通过 `atomic.Pointer[chinesetypo.Runtime]` 热切换配置。
   - `builtin.plugin-management`：在 `NewHost()` 中注册本地 `/pm`（别名 `/插件管理`）命令兜底，提供插件与组件管理、别名和 `/pm cmd pic` 目录图生成。
   - 四大进程内原生适配器：见 [ADAPTERS.md](./ADAPTERS.md)。

### 3.2 目录发现、Manifest 校验与冲突隔离

- **目录扫描顺序**：`Host.InstalledPluginDirs()` 将实例插件目录 `<instance>/plugins` 置于最前，随后拼接 `Host.PluginDirs()`（依次来自 `MAIBOT_PLUGIN_DIRS` 或 `DefaultRunnerPluginDirs`，涵盖内置目录 `<MAIBOT_PLUGIN_PROJECT_ROOT>/plugins/built_in` 与第三方目录 `<instance>/plugins`）。
- **配置文件分离**：`ResolvePluginConfigPath` 规定内置插件配置落在 `<instance>/config/builtin_plugins/<dir>/config.toml`，第三方插件配置留在插件目录自身的 `config.toml` 中。
- **清单与校验**：每个插件根目录必须包含不超过 `1 MiB` 的 `_manifest.json`（`manifest_version: 2`，`id` 匹配 `^[A-Za-z0-9_]+(?:[.-][A-Za-z0-9_]+)+$`）。`NewHost()` 注入的 `GoPluginValidator` 会复用 `ManifestValidator` 检查版本范围（`HostVersion` 与 `sdk.ContractVersion`）与 `plugin_dependencies`；开启 `debug.force_plugin_compatibility`（或环境变量 `MAIBOT_FORCE_PLUGIN_COMPATIBILITY=1`）时跳过版本范围拒绝。
- **隔离规则**（`manifestConflictScanner`）：
  - 重复插件 ID：只保留优先级最高的实现并阻断其余目录。
  - LLM Provider 冲突：同一 `client_type` 不可与内置客户端（`openai`、`openai_responses`、`gemini`）或其他插件冲突。
  - 已并入主程序的旧插件：`sengokucola.desktop-pet` 被明确阻断加载，提示改用主程序配置 `desktop_pet.enabled`。

### 3.3 启动、热加载与优雅替换（Drain & Rollback）

1. **冷启动（`Host.StartGoPlugins`）**：收集所有 `go_native` 与 `python_static` 插件 ID，按拓扑重试循环调用 `applyGoPlugin(ctx, id, false)`。若插件声明的 `plugin_dependencies` 尚未就绪（返回 `errGoPluginDependency`），自动推迟到下一轮加载，直到全部收敛或稳定失败。
2. **激活握手与配置检验（`openGoPlugin` -> `inspect` -> `activate`）**：
   - `artifact.Prepare` 校验并准备缓存可执行文件（防止运行中二进制被锁死而无法热升级）。
   - `artifact.Open` 启动子进程（环境变量仅透传 `SystemRoot`、`WINDIR`、`TEMP`、`TMP`、`TMPDIR`、`TZ`；`stderr` 继承宿主用于日志输出），立即调用 `plugin.describe` 校验 `wire_version == 1`、`plugin_id` 与 `plugin_version` 与 `_manifest.json` 完全一致。
   - `Host.describeGoPlugin` 预校验组件声明、Hook/Event 订阅、LLM Provider 冲突和 WebUI 扩展（`webui.json`）。
   - `inspect` 读取并合并默认配置与本地 `config.toml`，调用 `plugin.validate_config` 规范化配置；静态插件首次加载会自动写出初始 `config.toml`。若 `plugin.enabled == false`，停止该实例并保持 `inactive` 状态。
   - `activate` 打开 `p.calls` 门闩并传入 `config_data`、`source_dir`、`data_dir`（`<instance>/data/plugins/<plugin_id>`）和 `runtime_dir`（`<instance>/temp/plugins/<plugin_id>`），触发插件 `OnLoad`（静态插件依次执行 `__init__` 与 `on_load`）。
3. **热重载与配置热更新**：
   - **纯配置变更**：`StartPluginConfigWatcher` 监听 `config.toml` 变化后触发 `ApplyPluginConfig`，若插件已运行且无需重启进程，直接通过 `plugin.config_updated`（`config_scope: "self"`）推送规范化配置并调用 `OnConfigUpdate`。
   - **代码/版本替换（`replaceGoPlugin`）**：先启动并校验好 `candidate` 进程；随后对 `old` 实例调用 `drain(ctx)` 等待在途请求归零，发送 `plugin.deactivate`（触发 `OnUnload`）并关闭 `calls` 门闩；激活并注册 `candidate`；**若激活或注册失败，`restoreGoPlugin` 会重新激活并恢复 `old` 实例**，保证升级/重载失败不丢可用版本。
   - **安装/升级前预检（`PrepareGoPlugin`）**：`internal/plugin_market` 在下载 ZIP 或 Git Release 替换正式目录前，会在临时目录先行调用 `Host.PrepareGoPlugin` 完成编译与配置校验，失败直接中止发布并保留旧版。

### 3.4 组件模型、API、LLM Provider 与声明式 WebUI

一个插件可在 `sdk.Metadata.Components` 中声明以下组件（与 `ComponentRegistry` 八类组件对应）：

| 组件类型（`component_type`） | 宿主调用方式 / 调度路径 | 说明 |
| --- | --- | --- |
| `TOOL` | `Host.ExecuteTool` -> `plugin.invoke_tool` | 暴露给 Maisaka LLM 作为工具；受 `enabled`、`platforms`、`visibility` 控制；支持延迟工具发现（`tool_search`） |
| `ACTION` | `Host.ExecuteTool` -> `plugin.invoke_action` | 兼容旧版 Action（自动转为 legacy `TOOL` 接入，调用时额外携带 `action_data`） |
| `COMMAND` | `Host.ExecuteCommand` -> `plugin.invoke_command` | 匹配 `command_pattern` 正则与命令别名；支持 `permission=operator` 与会话级禁用检查，执行前后触发 `chat.command.before_execute` / `after_execute` |
| `HOOK_HANDLER` | `Host.EmitHook` -> `plugin.invoke_hook` | 订阅宿主命名 Hook；支持 `blocking`（按 `early`/`normal`/`late` 与 `SourceRank` 串行执行，可返回 `action: "abort"` 或 `modified_kwargs`）与 `observe`（异步只读）；受熔断器与超时控制 |
| `EVENT_HANDLER` | `Host.DispatchEvent` -> `plugin.emit_event` | 经 `internal/core/eventbus` 调度（`on_message` 等）；支持按权重降序拦截链、`local` 会话级启停开关 |
| `MESSAGE_GATEWAY` | `Host.InvokeMessageGateway` / `Host.RouteMessage` | 插件自建平台网关，详见 [ADAPTERS.md](./ADAPTERS.md) |
| `HOME_CARD` | `Host.HomeCards` | 向 WebUI 首页贡献状态卡片 |
| `REPLY_EXTENSION` | `plugin.invoke_reply_extension` | 回复扩展组件 |

此外，插件还支持以下扩展面：
- **跨插件 `API`（`APIRegistry`）**：可通过 `api.call` / `api.get` / `api.list` 互相调用；进程内模块（如内置适配器）可通过 `SetAPILocalHandler` 注册本地短路处理器，绕过进程 RPC 直达 Go 函数。
- **模型提供方 `LLMProvider`**：在 `_manifest.json` 的 `llm_providers` 与 `sdk.Metadata.LLMProviders` 声明后，同步注册至 `internal/llm_models` 路由器，支持自定义 ASR、TTS 与联网（`web_search` / `web_fetch`）能力，协议详情见 [插件语音与联网协议](docs/plugin-provider-formats.md)。
- **声明式 WebUI（`webui.json`）**：支持插件贡献自定义页面（`mode: "custom"` 指向包内 HTML 入口，最大 `2 MiB`，可通过 `WebUIDocuments` 热重载）、配置页控件动作（`ConfigWidgets`）以及结构化配置渲染（含目标选择器 `x-widget: target`，见 [插件配置目标选择](docs/plugin-target-selector.md)）。
- **桌宠按钮（`DesktopPetButton`）**：通过 `Host` 向桌宠菜单贡献扩展按钮与内嵌面板（见 [内置桌宠与插件 SDK](docs/desktop-pet.md)）。

### 3.5 运行时能力体系（Capabilities）与权限控制

`RegisterHostCapabilities` 在宿主侧注册共 **105 项** 能力（含外部注入的 `files.*` 5 项与 `desktop_pet.*` 12 项），涵盖 `send.*`、`llm.*`、`config.*`、`database.*`、`chat.*`、`message.*`、`maisaka.*`、`person.*`、`emoji.*`、`frequency.*`、`tool.get_definitions`、`api.*`、`runtime.set_status_badges`、`component.*`、`knowledge.search`、`market.*`、`web.*`、`statistics.local.*`、`render.html2png`、`webui.claim_upload`、`internal_chat.*`、`personality.*`。完整分组与端口接线见 [Host 能力表](internal/plugin_runtime/CAPABILITIES.md)。

安全与隔离约束：
1. **声明即授权（`CapabilityAuthorization`）**：仅 `_manifest.json` 的 `capabilities` 数组中声明过的能力允许通过 `cap.call` 调用；唯独 `api.replace_dynamic` 永远放行（`IsAlwaysAllowed`）。
2. **生命周期门闩（`p.calls`）**：插件必须在激活期间（`OnLoad` 至 `deactivate` 之前）才允许发起 `cap.call`。
3. **文件作用域隔离（`FileScopeIssuer`）**：执行插件 `TOOL` 且会话非空时，`Host` 为当前 `session_id` 签发 1 小时临时 `file_scope` 并在调用结束时 `Revoke`，确保 `files.*` 能力严格隔离在当前聊天流内。
4. **最小环境变量与沙箱目录**：子进程仅保留有限系统环境变量；静态运行时中 `self.ctx.paths.data_dir` 与 `self.ctx.paths.runtime_dir` 通过 `os.OpenRoot` 严格限制在授予目录内（禁止路径穿越与符号链接逃逸），`SourceDir` 只读。

### 3.6 静态转译（`python_static`）支持边界与当前限制

`internal/plugin_runtime/translate` 面向「无 Python 运行时的纯 Go 执行」，当前真实代码支持的子集与硬限制如下：

- **允许的包与导入**：
  - 入口为 `plugin.py`，须包含唯一直接继承 `maibot_sdk.MaiBotPlugin` 的类与 `create_plugin()` 工厂函数（无参直接返回该类实例）。
  - 同级相对导入（`from .settings import ...`）仅可导入静态常量和 `PluginConfigBase` 子类；最多 `64` 个模块、单文件 `<= 1 MiB`、源码总量 `<= 16 MiB`。
  - 仅允许白名单标准库/SDK 导入：`maibot_sdk`（`API`、`Command`、`Tool`、`EventHandler`、`HookHandler`、`HomeCard`、`Action`、`ReplyExtension`、`MessageGateway`、`MaiBotPlugin`、`Field`、`PluginConfigBase`）、`maibot_sdk.types`（`EventType`、`ToolParameterInfo`、`ToolParamType`、`HookMode`、`HookOrder`、`ErrorPolicy`）、`typing` 常用注解、`pathlib.Path`、`__future__.annotations`。
- **允许的语言子集与运行时能力**：
  - 支持基础控制流（`if`/`elif`/`else`、`for` 无 `else`、`while` 无 `else`、`break`/`continue`）、基础字面量与容器（`dict`/`list`/`tuple`/`set`）、f-string（不含自定义 format spec）、内置异常抛出（`ValueError`/`TypeError`/`RuntimeError`/`KeyError`/`Exception`）、有限内置函数（`str`/`len`/`bool`/`int`/`float`/`range`/`list`/`dict`/`reversed`）及常用字符串/字典/`Path` 方法（`read_text`/`write_text`/`exists`，仅 UTF-8，单文件 `<= 8 MiB`）。
  - 支持的 SDK 直接快捷能力签名目前包含 `send.text`、`render.html2png`、`llm.generate`、`config.get`、`config.get_all`，其余声明过的能力需通过 `await self.ctx.call_capability("<name>", ...)` 显式调用（暂不支持覆盖 `timeout_ms`）。
- **明确拒绝的行为（构建前即报错）**：
  - `_manifest.json` 中存在任何 `type: "python_package"` 依赖（例如 `plugins/bilibili` 中的 `aiohttp`/`bilibili-api-python`）。
  - `__init__.py` 含除 docstring 与 `pass` 外的可执行语句。
  - 模块顶层执行语句、自定义模块级辅助函数（辅助函数须写成插件类方法）、动态导入、第三方 Python 包、`eval`、普通装饰器、多继承/元类、字典展开/关键字展开、列表/字典推导式、`try`/`except`/`with` 语句、`asyncio` 自由任务调度。

---

## 4. 开发、接入与调试指南

### 4.1 关键目录、配置路径与环境变量

- **插件存放位置**：`<instance>/plugins/<plugin_dir>/`（第三方/用户安装）；内置源码位于仓库 `plugins/built_in/`，SDK 位于 `plugins/sdk/`。
- **配置路径**：
  - 第三方插件：`<instance>/plugins/<plugin_dir>/config.toml`
  - 内置插件：`<instance>/config/builtin_plugins/<dir>/config.toml`
- **构建产物缓存**：`<instance>/data/plugin_runtime/go/`（静态编译产物的 toolchain 缓存与可执行文件均在此目录下）。
- **核心环境变量**：
  - `MAIGO_PLUGIN_GO`：指定用于静态转译编译的 `go` 二进制路径（默认优先使用随宿主分发的 `<exe_dir>/go/bin/go(.exe)`，否则回退 `PATH` 中的 `go`；Docker 镜像内已预置于 `/app/go`）。
  - `MAIBOT_INSTANCE_DIR`：实例根目录（默认当前工作目录）。
  - `MAIBOT_PLUGIN_DIRS`：额外插件扫描根目录列表（按平台路径分隔符分隔）。
  - `MAIBOT_PLUGIN_PROJECT_ROOT`：项目根目录，用于定位 `plugins/built_in`（或 `src/plugins/built_in`）。
  - `MAIBOT_FORCE_PLUGIN_COMPATIBILITY`：设为 `1`/`true` 时忽略 Manifest 版本范围限制（也可通过主配置 `debug.force_plugin_compatibility` 控制）。

### 4.2 最小插件开发骨架

#### A. Go 原生插件（`go_native`）

目录结构：
```text
my-native-plugin/
├── _manifest.json
├── bin/
│   └── linux-amd64/plugin        # 或 windows-amd64/plugin.exe
└── main.go                       # 构建产物源码（引入 MaiGo/plugins/sdk）
```

最小 `main.go` 骨架（经 `test/go_plugin_test.go` 实测验证）：
```go
package main

import "MaiGo/plugins/sdk"

func main() {
	err := sdk.Serve(sdk.Plugin{
		Metadata: sdk.Metadata{
			ID:      "author.my-native-plugin",
			Version: "1.0.0",
			DefaultConfig: map[string]any{
				"sample": map[string]any{"message": "hello"},
			},
			Components: []sdk.Component{
				{
					Type:     "COMMAND",
					Name:     "ping",
					Metadata: map[string]any{"pattern": "^/ping$"},
					Invoke: func(ctx *sdk.Context, args map[string]any) (any, error) {
						return []any{true, "pong", 1}, nil
					},
				},
			},
		},
		OnLoad: func(ctx *sdk.Context) error {
			// 只读资源用 ctx.SourceDir，持久化状态用 ctx.DataDir
			return nil
		},
	})
	if err != nil {
		panic(err)
	}
}
```
> **关键约定**：插件的 `Metadata.ID` 与 `Metadata.Version` 必须与 `_manifest.json` 完全一致；进程 `stdout` 专用于宿主 JSON-RPC 通信，业务日志必须写入 `os.Stderr`。构建命令示例（在可解析 `MaiGo/plugins/sdk` 的工作区下）：
> ```sh
> go build -o bin/linux-amd64/plugin .
> ```

#### B. Python 静态转译插件（`python_static`）

直接按 MaiBot SDK 契约编写 `_manifest.json`（`dependencies` 为空数组 `[]`，显式声明 `capabilities`）与 `plugin.py`：
```python
from maibot_sdk import Command, MaiBotPlugin, PluginConfigBase, Field

class MyConfig(PluginConfigBase):
    greeting: str = Field("hello", description="问候语")

class MyPlugin(MaiBotPlugin):
    config_model = MyConfig

    @Command("hello", pattern=r"^/hello$")
    async def on_hello(self, **kwargs):
        msg = self.config.get("greeting", "hello")
        return [True, msg, 1]

def create_plugin():
    return MyPlugin()
```
打包为 ZIP 后通过 WebUI（`POST /api/webui/plugins/install-zip`）上传或放入 `<instance>/plugins/`，宿主将在加载前自动完成静态检查、Go 转译编译与配置生成。

### 4.3 局部验证与调试命令

```sh
# 验证 Go 原生插件完整 WebUI 生命周期（ZIP 安装、API/能力授权、配置热更新、启停、Git 更新）
go test ./test -run TestNativeGoPluginWebUILifecycle

# 验证 Python 静态转译插件编译、报错定位、调用、事件拦截与升级回滚
go test ./test -run TestStaticPythonPluginWebUILifecycle

# 运行静态转译与宿主集成单元测试
go test ./internal/plugin_runtime/...
```

---

## 5. 相关文档索引与演进说明

| 文档 | 定位与分工 |
| --- | --- |
| **本文（`PLUGINS.md`）** | MaiGo 插件模块的**唯一专属介绍文档与总入口** |
| [internal/plugin_runtime/AGENTS.md](internal/plugin_runtime/AGENTS.md) | 面向 AI 协作与代码维护者的模块规则约束（两种执行模式与验收口径），建议保留 |
| [internal/plugin_runtime/CAPABILITIES.md](internal/plugin_runtime/CAPABILITIES.md) | 105 项宿主 `cap.call` 能力全表及 `hostports` 接线明细参考，建议保留（其中 Legacy Action 入口实为 `Host.ExecuteTool`） |
| [internal/plugin_runtime/STATIC_COMPATIBILITY.md](internal/plugin_runtime/STATIC_COMPATIBILITY.md) | Python 静态转译方案的前期设计评估记录（历史基线 `03b0ed2`），实际支持范围已由本文第 3.6 节覆盖，可考虑归档或清理 |
| [docs/plugin-provider-formats.md](docs/plugin-provider-formats.md) | `@LLMProvider` 语音（ASR/TTS）与联网（`web_search`/`web_fetch`）`formats` 协议专项参考，建议保留 |
| [docs/plugin-target-selector.md](docs/plugin-target-selector.md) | 插件配置表单 `x-widget: target` 目标选择器专项参考，建议保留 |
| [docs/desktop-pet.md](docs/desktop-pet.md) | 内置桌宠的插件控制能力、按钮、内嵌面板与 Hook 专项参考，建议保留 |
| [ADAPTERS.md](./ADAPTERS.md) | MaiGo 适配器模块唯一专属介绍文档（原生适配器与 `MESSAGE_GATEWAY` 路由） |
