# MaiGo 适配器与 Platform I/O 系统（唯一专属介绍文档）

> **文档定位**：本文是 **MaiGo 适配器模块**在仓库中的唯一总入口与权威介绍文档，全部内容基于当前本地 `main`（`7e91a42`）真实代码实现核对编写。
>
> **核心结论**：MaiGo 的外部平台接入以 `internal/platform_io` 作为统一路由与策略中枢，承载 **四类进程内 Go 原生适配器**（`snowluma`、`qq_official`、`telegram`、`weixin_clawbot`）、**`maim_message` WS 汇聚驱动**（`maim_bridge`）、**插件消息网关驱动**（`PluginPlatformDriver`）与**旧链广播兜底驱动**（`LegacyPlatformDriver`）。四类官方/OneBot 适配器在运行期不再依赖 Python 插件进程，但继续通过 `Host` 注册组件、配置表单、LocalAPI 与 WebUI 扩展，实现与原版 WebUI 的无缝对齐。

---

## 1. 与 MaiBot 上游的核心差异

| 维度 | MaiBot 上游（Python） | MaiGo 当前实现 |
| --- | --- | --- |
| **四大主流适配器运行态** | 以 Python 插件形式运行在插件 Runner 子进程中，经 MsgPack RPC 与宿主 `PlatformIOManager` 通信 | **进程内原生 Go 化**（`internal/platform_io/drivers/{snowluma,qq_official,telegram,weixin_clawbot}`），由 `NativeRuntime` 管理生命周期并直接注入 `PlatformIOManager` |
| **出站执行路径** | 所有插件网关出站统一经过 `PluginPlatformDriver` -> RPC 调用 Python `MESSAGE_GATEWAY` 组件 | 进程内原生适配器通过 `NativeGatewaySpec` 注册为 `nativeGatewayDriver`，出站直接调用各驱动独立的 `Adapter.Send`，不走子进程 RPC；同时强制 `Kind = "plugin"` 与 `Metadata["plugin_type"] = "adapter"` 以对齐 WebUI |
| **入站路径** | 插件网关调用 `host.route_message` RPC 注入宿主 | 原生适配器直接调用注入的 `InboundSink`（`hostports.Gateway.ReceiveGatewayMessage`）完成策略评估、去重并进入聊天主链；`maim_bridge` 与 `PluginPlatformDriver` 则走 `Manager.RouteInbound` 的异步后台分发队列 |
| **配置与启停门闩** | 依赖 Runner 加载插件后检查 `plugin.enabled` | `Host.StartNativeRuntimeIfEnabled` 与 WebUI 配置保存路径均先调用 `validateNativePluginConfig`（如 SnowLuma 通过 `ParseSettings` / `schema.go` 对齐上游 Pydantic 严格类型、枚举与范围校验，非法配置直接报错阻断，不再静默回退）；**`enabled = false` 时绝不构造 Adapter、绝不拨号/轮询**；未启用时仍由 `EnsureNativeMessageGateways` 与 `EnsureSnowlumaLocalAPIs` 提前占位 |
| **协议与媒体编解码** | Python `aiohttp`/`Pillow`/`rlottie-python` | 纯 Go HTTP/WS 客户端 + `go-webp` / FFmpeg 媒体转换；`internal/platform_io/media.go` 与 `snowluma/inbound_image.go` 通过 `AdapterMediaHTTPClient`（对本地/环回/私网主机直连绕过环境代理）与 256 KiB 分块流式 `ReadMediaStream` 拉取媒体（取消仅公网与 64 MiB 硬限，保留 QQ 官方/Telegram/微信各自官方协议上限）；Linux/Docker 发行版通过 CGO 静态链接 `rlottie`（`-tags=rlottie`）渲染 Telegram `.tgs` 贴纸 |
| **配置整数与协议字段边界** | Python 任意精度整数与动态字典 | 通用 JSON 整数存为 `int64`（超限保留 `json.Number`）；Telegram Chat/Message ID 与 UTF-16 偏移按协议发整数；QQ 文件/分片大小按协议发字符串；消息 ID 在宿主模型中统一为字符串 |

---

## 2. 整体架构与代码地图

### 2.1 分层模型与驱动拓扑

```mermaid
flowchart TB
    subgraph Core["核心聊天与服务层"]
        Agent["Maisaka Agent / chatPipeline"]
        SendSvc["services.SendService"]
        HostPorts["internal/plugin_runtime/hostports<br/>(Gateway / Sender / Sessions / AvatarProvider)"]
    end

    subgraph PlatformIO["Platform I/O 路由与策略中枢 (internal/platform_io)"]
        Mgr["platformio.Manager<br/>sendRouteTable / receiveRouteTable"]
        Policy["AdapterPolicyManager<br/>(config/adapter_policy.toml)"]
        Dedupe["MessageDeduplicator<br/>(300s / 10000 条单调时钟)"]
        Tracker["OutboundTracker<br/>(30m TTL 回执追踪)"]
        NativeRT["NativeRuntime<br/>(DefaultNativeRuntime)"]
    end

    subgraph Drivers["底层驱动实现 (internal/platform_io/drivers)"]
        Snow["snowluma (OneBot/NapCat WS)<br/>platform=qq"]
        QQ["qq_official (QQ 官方 WS+OpenAPI)<br/>platform=qq"]
        TG["telegram (Bot API 长轮询)<br/>platform=telegram"]
        WX["weixin_clawbot (iLink 16 槽位)<br/>platform=weixin_clawbot"]
        Maim["maim_bridge (legacy.maimmsg)<br/>多平台 WS 汇聚"]
        PluginDrv["PluginPlatformDriver<br/>(gateway:&lt;plugin_id&gt;:&lt;gw&gt;)"]
        LegacyDrv["LegacyPlatformDriver<br/>(legacy.send.webui / internal)"]
    end

    Agent -->|"Send"| SendSvc
    SendSvc -->|"SendMessage"| Mgr
    HostPorts -->|"SendMessageToExternal / ReceiveGatewayMessage"| Mgr
    Mgr --- Policy
    Mgr --- Dedupe
    Mgr --- Tracker

    NativeRT --> Snow & QQ & TG & WX
    Mgr --> Snow & QQ & TG & WX & Maim & PluginDrv & LegacyDrv
    Snow & QQ & TG & WX -->|"HostHooks.Inbound"| HostPorts
    HostPorts -->|"chatPipeline.HandlePluginMessage"| Agent
    Maim & PluginDrv -->|"AcceptInbound -> RouteInbound"| Agent
```

### 2.2 核心包与文件地图

| 包 / 路径 | 核心类型 / 接口 | 职责说明 |
| --- | --- | --- |
| `internal/platform_io` | `Adapter`、`BaseAdapter`、`Manager`、`RouteKey`、`RouteTable`、`DriverDescriptor` | 平台 I/O 核心抽象：驱动注册表、收发双路由表（精确路由到平台回退）、出站策略拦截与回执批处理 |
| `internal/platform_io`（支撑能力） | `MessageDeduplicator`、`OutboundTracker`、`AdapterPolicyManager`、`AvatarService`、`FileURLResolverAdapter` | TTL 入站去重、30 分钟出站追踪、黑白名单策略（`config/adapter_policy.toml`）、磁盘头像缓存与附件 URL 解析 |
| `internal/platform_io/native_runtime.go` & `native_gateway.go` | `NativeRuntime`、`NativeRegistration`、`RegisterNativeGatewayDriver` | 进程内原生适配器工厂注册表与运行态管理；将原生适配器以 `DriverKindPlugin` 身份接入 `Manager` |
| `internal/platform_io/plugin_driver.go` & `plugin_gateway_broker.go` | `PluginPlatformDriver`、`PluginGatewaySpec` | 承载可独立安装的 `MESSAGE_GATEWAY` 插件；负责出站 `file_ref` 解析、`Segment` 转 `raw_message` 字典与回执解包 |
| `internal/platform_io/legacy_driver.go` | `LegacyPlatformDriver`、`SyncLegacySendDrivers` | 维护 `webui`、`internal` 等内部/旧链平台广播兜底驱动（`legacy.send.<platform>`） |
| `internal/platform_io/drivers/maim_bridge` | `maimbridge.Adapter`、`Hub`、`RouteHub` | 对接 `internal/common/message_server/server` 的 `maim_message` WS 汇聚连接，支持按 `RouteKey` 精确路由或回退平台广播 |
| `internal/platform_io/drivers/onebot` | `ConversationMessage`、QFace/媒体/身份模型 | 平台无关的会话消息结构与 QQ 表情/媒体辅助模型（不直接持网络传输） |
| `internal/platform_io/drivers/snowluma` | `Adapter`、`ActionService`、`QueryService`、`Router` | OneBot v11 / NapCat / Lagrange / LLOneBot 正向 WebSocket 原生驱动 |
| `internal/platform_io/drivers/qq_official` | `Adapter`、`Client`、`Transport`、`IdentityBridge`、`QRLogin` | QQ 开放平台官方机器人 WebSocket + OpenAPI 原生驱动 |
| `internal/platform_io/drivers/telegram` | `Adapter`、`Client`、`Poller`、`Store` | Telegram Bot API 长轮询原生驱动（SQLite 状态库 `telegram.sqlite3`） |
| `internal/platform_io/drivers/weixin_clawbot` | `Orchestrator`、`SlotAdapter`、`AccountConnection`、`Store` | 微信 ClawBot / iLink 多账号（最多 16 槽）原生驱动 |
| `internal/plugin_runtime/host/host_native*.go` | `StartNativeRuntimeIfEnabled`、`NativeTeardown`、`TakeAdaptersOffline` / `BringAdaptersOnline` | 将原生适配器接入 `Host` 的配置校验、生命周期启停、`LocalAPI`/工具/Hook 注册与配置页 `config_widgets` |

---

## 3. 驱动类型与内置适配器矩阵

### 3.1 四类进程内原生适配器（`KnownNativeAdapterIDs`）

`internal/plugin_runtime/native_adapter_register.go` 在启动时向 `DefaultNativeRuntime()` 登记以下四个原生适配器：

| 插件 ID（`PluginID`） | 网关名（`GatewayName`） | 平台 / 协议 | 配置目录与默认版本 | 专属组件 / LocalAPI / 核心能力 |
| --- | --- | --- | --- | --- |
| `maibot-team.snowluma-adapter` | `snowluma_gateway` | `qq` / 动态识别（NapCat 等） | `<instance>/plugins/maibot-team_snowluma-adapter/config.toml`（`2.8.0`） | 注册 `identity_observations`、`identity_only_lease`、`adapter.avatar.get`、`adapter.files.resolve` 及全量 `adapter.napcat.*`（含 `adapter.snowluma.*` / `adapter.onebot.*` 别名）；支持合并转发（`visitedIDs`/`visitedPtrs` 递归防环，无 5 层截断）、消息正则过滤（`filters.go` 将 Python 占有量词 `++`/`*+`/`?+`/`{m,n}+` 与内联标志 `(?a)`/`(?u)`/`(?L)` 等转译为 `regexp2` 等价语法）、戳一戳、表情贴纸、精华/禁言/撤回与群查询 |
| `Mai-with-u.qq-adapter` | `qq_official_gateway` | `qq` / `qq_official` | `<instance>/config/builtin_plugins/qq_official_adapter/config.toml`（`0.5.4`） | 长 ID 映射（`id_map`）、三条指纹身份匹配（桥接 `snowluma` LocalAPI）、`REFIDX` 与被动回复窗口序号；注册 `/assign_id`、`/assign_group_id` 命令，禁言/踢人/撤回工具与 `adapter.qq_official.*` API，扫码登录 widget 与自定义映射页 `webui/mappings.html` |
| `maibot-team.telegram-adapter` | `telegram_gateway` | `telegram` / `telegram_bot_api` | `<instance>/config/builtin_plugins/telegram_adapter/config.toml`（`0.1.0`） | 长 ID 与论坛话题（`thread_id`）、UTF-16 `@` 偏移、相册与转发、显式引用、`rlottie` TGS 入站与 APNG/WebP 转 GIF 出站；注册 `telegram_set_reaction` 工具、`telegram_reply_typing` Hook（`maisaka.replyer.before_request`）、`adapter.avatar.get` API 与 `reconnect` widget |
| `maibot-team.weixin-clawbot-adapter` | `weixin_clawbot_gateway` 及 `_1`..`_15` | `weixin_clawbot` / `weixin_ilink` | `<instance>/config/builtin_plugins/weixin_clawbot_adapter/config.toml`（`0.2.0`） | 由单 `Orchestrator` 管理 **16 个账号槽位**（每个槽位独立 `SlotAdapter`、持久化去重游标与 iLink 图片 AES 加解密）；注册 `accounts` / `add_account` / `rename_account` / `login_account` / `remove_account` LocalAPI 与账号管理页 `web/accounts.html` |

### 3.2 汇聚驱动、插件网关驱动与内部聊天通道

- **`legacy.maimmsg`（`maim_bridge.Adapter`）**：在主配置文件启用 `maim_message` WS 服务时注册，设置 `allow_any_platform = true`。不绑定固定 `platform`，支持通过 `RouteHub` 按 `(platform, account_id, scope)` 精确投递，精确连接不存在时回退至平台级广播；入站经 `maim_bridge.InboundFromMessageBase` 进入 `Manager.RouteInbound`。
- **`PluginPlatformDriver`（`gateway:<plugin_id>:<gateway_name>`）**：供插件通过 `MESSAGE_GATEWAY` 组件接入新平台。网关声明就绪后由 `Host.UpdateMessageGatewayStateContext` 注册驱动并绑定路由，出站通过 `Host.InvokeMessageGateway` 调用插件组件，入站通过 `Host.RouteMessage` 注入 `hostports.Gateway`。注意：当前 `go_native` / `python_static` 子进程通道（`host/go_plugins.go`）仅放行 `cap.call`，`host.route_message` 与 `host.update_message_gateway_state` RPC 入口当前实现在 `host/rpc_dispatch.go`，尚未在 `openGoPlugin` 回调中转发。
- **`LegacyPlatformDriver`（`legacy.send.<platform>`）**：`Manager.Start` / `EnsureSendPipelineReady` 调用 `SyncLegacySendDrivers` 自动为 `webui`、`internal` 等平台补齐广播兜底驱动。其中 `internal` 平台（桌面宠物与网页主人私聊共享的 `internal / owner` 会话，见 [docs/desktop-pet.md](docs/desktop-pet.md)）在 `SendService.Send` 中直接走 `WebChatBroadcast` 广播，不经过外部平台驱动。

---

## 4. 核心机制与消息全链路

### 4.1 路由键与匹配优先级（`RouteKey`）

`RouteKey` 由 `{Platform, AccountID, Scope}` 三元组构成（`Platform` 统一归一化为小写）。`RouteTable.ResolveBindings` 按从最具体到最宽泛的顺序依次解析匹配并去重，同级按 `Priority` 降序排列：

1. `{Platform, AccountID, Scope}`（完整匹配）
2. `{Platform, AccountID, ""}`（仅账号匹配）
3. `{Platform, "", Scope}`（仅作用域匹配）
4. `{Platform, "", ""}`（平台默认匹配）

出站时若 `sendRouteTable` 未命中任何显式绑定，则回退至 `legacySendDrivers[Platform]`，再无则匹配声明了 `allow_any_platform: true` 的汇聚驱动（如 `legacy.maimmsg`）。

### 4.2 入站消息链路

存在两条入站接入路径，最终汇入同一套会话与 Agent 管道：

1. **原生适配器 & 插件网关路径**：
   `外部协议收包` -> 驱动构造标准消息字典并调用 `HostHooks.Inbound`（或 RPC `host.route_message`）-> `hostports.Gateway.ReceiveGatewayMessage` -> `AdapterPolicyManager.Evaluate`（命中拒绝规则时静默拦截并记录策略结果）-> `Manager.Dedupe().MarkSeen("<driver_id>:<raw_key>")` -> `chatPipeline.HandlePluginMessage` -> `chatwiring` / `Agent.HandleMessage`。
2. **`maim_bridge` & `PluginPlatformDriver` Broker 路径**：
   `Adapter.EmitInbound` -> `Manager.acceptInbound` / `RouteInbound` -> 校验 `receiveRouteTable.HasBindingForDriver` -> `MessageDeduplicator.MarkSeen("<driver_id>:<platform>:<account>:<scope>:<raw_key>")`（300 秒 TTL、10000 条 LRU 容量、单调时钟防 NTP 漂移）-> `scheduleInboundDispatch`（带 panic 恢复与 `Stop` 取消等待的后台 goroutine）-> `InboundDispatcher`（`maimbridge.ConversationMessageFromInbound` -> `chatPipeline.Handle`）。

### 4.3 出站消息链路

1. 业务层（Agent 回复或插件 `send.*` 能力）调用 `services.SendService.Send`（或插件网关直调 `hostports.Gateway.SendMessageToExternal`）。
2. `SendService.Send` 校验消息、在私聊时解析传输目标身份（`ResolvePrivateTransportUser`）、构造 `ReplyPreview` 与引用段、按需执行模拟打字延迟，组装 `OutboundMessageEnvelope` 并分配 `InternalMessageID`（缺失时自动生成 `send_api_<ms>`）。
3. 调用 `Manager.SendMessage(ctx, envelope, routeKey)`：
   - 解析命中驱动（`ResolveSendAdapters`）；
   - 逐一执行 `AdapterPolicyManager.Evaluate`（内置平台 `internal`、`webui` 及本地控制台免检；未放行目标返回 `DeliveryStatusDropped`）；
   - 调用 `OutboundTracker.BeginTracking` 登记在途投递（防同消息同驱动重复并发）；
   - 调用 `Adapter.Send` 获取 `DeliveryReceipt` 并调用 `FinishTracking` 缓存外部消息 ID 映射（TTL 30 分钟）；
   - 若发送成功（`batch.HasSuccess()`），`SendService` 完成消息落库、`MaisakaHistory` 同步与记忆自动化钩子通知。

### 4.4 适配器生命周期、策略与配置监听

- **旧版目录自动迁移**：`bootstrap` 启动早期自动运行 `MigrateQQOfficialAdapter`、`MigrateTelegramAdapter` 与 `MigrateWeixinClawbotAdapter`，将历史放在第三方 `plugins/` 目录中的旧安装数据与配置安全迁移至 `<instance>/config/builtin_plugins/<dir>/` 和 `data/plugins/<plugin_id>/` 并做备份；单个迁移失败仅隔离该适配器，不阻塞宿主启动。
- **零拨号占位与冷启动**：`RegisterOfficialNativeAdapterPlaceholders` 登记四类适配器 -> `EnsureNativeMessageGateways` 登记网关组件占位 -> `EnsureSnowlumaLocalAPIs` 提前注册 OneBot LocalAPI -> `StartNativeRuntimeIfEnabled` 仅对 `enabled = true` 的适配器构造实例并拨号/启动长轮询。
- **配置热更新**：`StartNativePluginConfigWatcher` 独立监听四类原生适配器（及 `chinese_typo`）的 `config.toml`，变更后串行进入 `Host.ApplyPluginConfig`；根据配置切换启停或重建连接。
- **一键上下线（`/offline` / `/online`）**：`Host.TakeAdaptersOffline` 通过 `NativeTeardown`（停止传输 -> 注销网关驱动 -> 清理 API/组件/Hook -> `StopRuntime`）下线所有适配器并关闭策略阻塞的聊天流；`Host.BringAdaptersOnline` 按原记录恢复启用。
- **统一黑白名单策略**：由 `AdapterPolicyManager` 读取 `<instance>/config/adapter_policy.toml`，按 `AdapterIdentity`（支持精确实例、插件、网关、平台多级覆盖）判定 `group` 与 `private` 的允许/拒绝名单，同时在入站与出站两道关口强制执行。

### 4.5 能力对齐现状与类型边界

根据 [原生适配器对齐记录](docs/adapter-parity.md)、[原生适配器上游对齐核查](docs/native-adapter-upstream-audit.md) 与源码核查：

| 适配器 | 对齐基线 | 已实现覆盖 | 已知差异 / 待补事项 |
| --- | --- | --- | --- |
| **QQ 官方** | Python `0.4.7`（源码清单标注 `0.5.0`） | 长 ID、@与正文顺序、表情/引用图片/语音/文件入站、手工 ID 绑定与 WebUI、分段出站及上传、`REFIDX`、被动窗口与序号、群名/头像查询、三条指纹身份匹配、禁言/撤回/踢人 | 上游 `edf42446` 中 `0.5.0` 的 UnionID 自动绑定与配置升级链路尚未完整迁移；需真实账号验证网关与管理权限 |
| **Telegram** | Python `0.1.17` | 长 ID、论坛话题、表态收发、UTF-16 `@`、图片/贴纸/语音收发、转发与相册、显式引用、头像 API、打字 Hook、`rlottie` TGS 入站、APNG/WebP 转 GIF 出站 | 需真实账号验证媒体与工具表现；自定义编译需启用 `-tags=rlottie` |
| **微信 ClawBot** | Python `0.2.0` | 扫码流程、16 槽多账号操作及空二维码类型、iLink 图片加解密与分段发送、出入站用户过滤、持久化去重与游标提交 | 需真机扫码、媒体收发和掉线恢复线上验收 |
| **SnowLuma (OneBot)** | `2.8.0` 配置契约 | 正向 WS 双向收发、自动探测对端实现（NapCat/Lagrange/LLOneBot）、CQ 码/媒体转换（`AdapterMediaHTTPClient` 本地/私网直连绕过代理 + 256 KiB 分块流式 `ReadMediaStream`，取消公网与 64 MiB 硬限）、`ParseSettings` / `schema.go` 严格类型/枚举/范围校验（Host/WebUI 报错阻断）、合并转发递归环检测（`visitedIDs`/`visitedPtrs`，取消 5 层截断）、`filters.go` Python 正则占有量词与内联标志转译、全量 `adapter.napcat.*` / `snowluma.*` / `onebot.*` LocalAPI、`identity_only` 租约 | `docs/adapter-parity.md` 暂未单列该条目；已在 `snowluma/` 与 `platform_io/` 完成上游 `bc3e98d` 四项行为差异对齐（详见 [docs/native-adapter-upstream-audit.md](docs/native-adapter-upstream-audit.md)） |

---

## 5. 开发、接入与调试指南

### 5.1 配置文件与策略文件位置

- **SnowLuma**：`<instance>/plugins/maibot-team_snowluma-adapter/config.toml`（需启用 `[plugin] enabled = true` 并填写 `[client]` 的 `server`、`port`、`token`、`client_type`）。
- **QQ 官方**：`<instance>/config/builtin_plugins/qq_official_adapter/config.toml`（填写 `[qq_official]` 的 `app_id`、`app_secret`）。
- **Telegram**：`<instance>/config/builtin_plugins/telegram_adapter/config.toml`（填写 `[telegram]` 的 `bot_token`，可选 `proxy_url`、`api_base_url`）。
- **微信 ClawBot**：`<instance>/config/builtin_plugins/weixin_clawbot_adapter/config.toml`（启用后在 WebUI 账号页扫码绑定各槽位）。
- **黑白名单策略**：`<instance>/config/adapter_policy.toml`（支持通过 WebUI 或 `/offline`、政策编辑器修改）。

### 5.2 新增平台驱动的两种接入方式

1. **通过 `MESSAGE_GATEWAY` 组件协议扩展新平台**
   - `internal/platform_io/plugin_gateway_broker.go` 与 `internal/plugin_runtime/host/host_gateway_driver.go` 已提供完整的 `PluginPlatformDriver` 驱动注册与收发路由机制（开发规范见 [PLUGINS.md](./PLUGINS.md)）；若由 `go_native` / `python_static` 子进程插件承载，需先在 `host/go_plugins.go` 的宿主回调中放行 `host.update_message_gateway_state` 与 `host.route_message`。
2. **新增进程内原生 Go 驱动（用于高频或深耦合核心平台）**
   - 在 `internal/platform_io/drivers/<driver>/` 实现 `platformio.Adapter` 接口（可嵌入 `platformio.BaseAdapter`），使用 `platformio.BuildNativeAdapterDescriptor` 构造 `Kind = DriverKindPlugin` 且 `Metadata["plugin_type"] = "adapter"` 的描述符。
   - 在 `internal/plugin_runtime/native_adapter_register.go` 登记 `NativeRegistration`，并在 `internal/plugin_runtime/host/` 添加 `KnownNativeAdapterIDs`、配置校验与 `StartNativeRuntimeIfEnabled` 分支。

最小驱动实现骨架：
```go
package mydriver

import (
	"context"
	"MaiGo/internal/platform_io"
)

type Adapter struct {
	platformio.BaseAdapter
}

func NewAdapter() *Adapter {
	desc := platformio.BuildNativeAdapterDescriptor(
		"author.my-adapter", "my_gateway", "myplatform", "", "",
		map[string]any{"route_type": "duplex", "protocol": "custom"},
	)
	return &Adapter{BaseAdapter: platformio.NewBaseAdapter(desc)}
}

func (a *Adapter) Start(ctx context.Context) error { return nil }
func (a *Adapter) Stop(ctx context.Context) error  { return nil }
func (a *Adapter) Send(ctx context.Context, out platformio.OutboundMessageEnvelope, rk platformio.RouteKey) (platformio.DeliveryReceipt, error) {
	return platformio.DeliveryReceipt{
		InternalMessageID: out.InternalMessageID,
		RouteKey:          rk,
		Status:            platformio.DeliveryStatusSent,
		DriverID:          a.Descriptor().DriverID,
		DriverKind:        platformio.DriverKindPlugin,
	}, nil
}
```

### 5.3 构建标签与局部验证命令

- **Telegram TGS 动图渲染构建**：Linux / Docker 发布版使用 `CGO_ENABLED=1 go build -tags=rlottie ...` 静态链接 `rlottie`；未带 `rlottie` 标签构建时会走 `tgs_unavailable.go` 回退路径。
- **局部单元测试与协议回放（均不拨号外网）**：
```sh
# 测试 Platform IO 核心路由、策略、去重、回执跟踪与流式媒体/环回代理绕过
go test ./internal/platform_io

# 测试各原生适配器协议编解码（含 SnowLuma 正则转译、严格配置、深层转发与 >64 MiB 环回媒体）与无拨号/无轮询生命周期
go test ./internal/platform_io/drivers/snowluma
go test ./internal/platform_io/drivers/qq_official
go test ./internal/platform_io/drivers/telegram
go test ./internal/platform_io/drivers/weixin_clawbot
go test ./internal/platform_io/drivers/maim_bridge

# 测试宿主与 WebUI 配置严格校验阻断链路
go test ./internal/plugin_runtime/host ./internal/webui/routers/plugin
```

---

## 6. 相关文档索引与演进说明

| 文档 | 定位与分工 |
| --- | --- |
| **本文（`ADAPTERS.md`）** | MaiGo 适配器与 Platform I/O 模块的**唯一专属介绍文档与总入口** |
| [docs/adapter-parity.md](docs/adapter-parity.md) | 面向维护者的 Go/Python 类型边界与实机验收清单明细，建议保留（后续可补充 `snowluma` 条目） |
| [docs/native-adapter-upstream-audit.md](docs/native-adapter-upstream-audit.md) | 原生适配器与上游行为差异核查及各轮对齐验证记录 |
| [PLUGINS.md](./PLUGINS.md) | MaiGo 插件系统唯一专属介绍文档（覆盖 `MESSAGE_GATEWAY` 插件宿主生命周期） |
| [docs/desktop-pet.md](docs/desktop-pet.md) | 独立桌面端/安卓端及 `internal / owner` 内部聊天通道说明，建议保留 |
| [docs/plugin-target-selector.md](docs/plugin-target-selector.md) | QQ 官方适配器禁言/撤回/踢人配置项使用的 `x-widget: target` 规范，建议保留 |
| `plugins/built_in/*_adapter/README.md` | 上游 Python 原版单插件的用户向说明（`qq_official_adapter`、`telegram_adapter`、`weixin_clawbot_adapter`），保留作原始配置字段与协议背景参考（其 `CHANGELOG.md` 若无需逐提交对照可考虑归档） |
