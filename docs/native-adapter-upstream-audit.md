# 原生适配器上游核对

MaiGo 基线为 `D:/CODE/bot/MaiGo` 本地 `main` 的 `8f374b62140a20da7b10d1f2784cd77a188683dc`。Orca 隔离分支从同一提交起步。清单以 `internal/plugin_runtime/native_adapter_register.go` 为准，四个原生适配器是 SnowLuma、QQ 官方、Telegram 和微信 ClawBot。`onebot` 提供共用数据结构和表情目录。`maim_bridge` 接入主程序的 legacy 消息服务器，使用独立的生命周期和路由。

## 源码快照

| 适配器 | 固定源码和关键路径 |
| --- | --- |
| SnowLuma | `Mai-with-u/MaiBot-SnowLuma-Adapter` 的 `bc3e98d1bae330d8e6ef633ad4bf14b3d727b883`，插件 1.3.3，配置 2.8.0。比对 `config.py`、`plugin.py`、`capabilities.py`、`profile.py`、`transport.py`、`filters.py`、`runtime/router.py`、`codecs/`、`services/` 和 `apis/`。[固定快照](https://github.com/Mai-with-u/MaiBot-SnowLuma-Adapter/tree/bc3e98d1bae330d8e6ef633ad4bf14b3d727b883) |
| QQ 官方 | `Mai-with-u/MaiBot` 的 `8bcdd666dc6e490b41cadf0dd31532882bdea623`，内置清单 0.5.0，配置 0.5.5。比对 `src/plugins/built_in/qq_official_adapter/` 下的 `plugin.py`、`settings.py`、`codec.py`、`union_identity.py`、`identity_sync.py`、`quoted_media.py` 和 WebUI。独立仓库 HEAD `db4b32a5de1a9e630f49905a5b08ec11e7b49b28` 的版本为 0.4.6。[内置快照](https://github.com/Mai-with-u/MaiBot/tree/8bcdd666dc6e490b41cadf0dd31532882bdea623/src/plugins/built_in/qq_official_adapter) |
| Telegram | 同一 MaiBot 快照内的插件 0.1.17，配置 0.1.0。比对 `plugin.py`、`settings.py`、`codec.py`、`api.py`、`media.py`、`avatar.py` 和 `storage.py`。这些实现文件与独立仓库 `9724061d7c5bad52f29f159e68721554b1654af8` 一致。[内置快照](https://github.com/Mai-with-u/MaiBot/tree/8bcdd666dc6e490b41cadf0dd31532882bdea623/src/plugins/built_in/telegram_adapter) [独立快照](https://github.com/Mai-with-u/Maibot-telegram-adaptor/tree/9724061d7c5bad52f29f159e68721554b1654af8) |
| 微信 ClawBot | 同一 MaiBot 快照内的插件与配置均为 0.2.0。比对 `plugin.py`、`settings.py`、`client.py`、`codec.py`、`connection.py`、`storage.py` 和 `tests/`。清单指向的独立仓库以公开 Git 访问返回 Repository not found，内置源码完整可读。[内置快照](https://github.com/Mai-with-u/MaiBot/tree/8bcdd666dc6e490b41cadf0dd31532882bdea623/src/plugins/built_in/weixin_clawbot_adapter) |

本地 MaiBot 检出为 `edf42446f123149c57fc79765dd5a8b004b8524c`。其已抓取的 `origin/main` 对象与这次 `git ls-remote` 查询的上游 HEAD 相同。两个提交之间的内置适配器源码增量集中于 QQ 官方配置和被动回复。Telegram 和微信内置目录最近一次修改为 `a18895cbcb7e0a3b80c7dbb14867eae2271f46cf`。

配置与数据迁移另查 `src/plugin_runtime/builtin_adapter_migration.py` 及 MaiGo 的 `internal/plugin_runtime/builtin_adapter_migration.go`。QQ 和 Telegram 的安装备份、内置配置优先及 Telegram 历史 ID 迁移沿用现有入口。微信的旧安装迁移保留在 MaiGo 启动入口。

## 行为矩阵

| 适配器 | 配置、连接与鉴权 | 入站、标识、路由和媒体 | 出站、引用与专属能力 |
| --- | --- | --- | --- |
| SnowLuma | 保留规范 `[client]` 值和旧节迁移，旧节中规范键优先于别名。正向 WS 双写 Bearer 和查询参数，协议 ping 保活，读取在线心跳，断线后重连。按自报画像区分 NapCat、SnowLuma 与标准 OneBot v11。 | 处理 CQ 段和临时私聊，补群名、结构化引用和通知，过滤涉及黑名单用户的通知。按 `ban_qq_bot` 查询群成员并用上报角色兜底。支持图片、SILK 语音、卡片摘要与小程序元数据。合并转发去掉 `1094950020` 占位作者 ID，保留昵称和节点内容。身份查询租约到期恢复收发。 | 标准模式在发送前校验动作和段类型，动作参数使用整数 ID。扩展模式使用各自的文件上传、合并转发字段和 SnowLuma 群消息回执确认。支持无效引用过滤、JSON 卡片、文本表情和群 @。挂载八个 SDK 工具，跨会话转发通过 Host 发送、保存并同步目标上下文。171 个 `adapter.napcat.*` 静态 API 名称与上游一致。 |
| QQ 官方 | 复用扫码配置和映射管理页，`developer_admin_groups` 接入 QQ 群选择控件。网关/WebSocket 与 OpenAPI 鉴权继续使用原生客户端。 | 保留长 ID、群与私聊、附件与引用图片、身份桥接、Union 记录、手工映射和三条指纹匹配。优先使用入站用户头像与已确认 OpenID。 | 群被动回复窗口为 60 分钟，一般群 5 次，配置群 50 次，匹配 OpenID 或已绑定群号。绑定命令与正常回复共享同一群凭证。保留 REFIDX、分段上传、语音、禁言、踢人与撤回。 |
| Telegram | 默认值和代理契约以 `settings.py` 为准，复用 `getMe`、Webhook 冲突检查和长轮询。畸形轮询响应会停在原游标，取消和可重试错误保留更新。 | 保留长 ID、私聊、群与论坛话题、UTF-16 @、表态、转发、相册、贴纸和语音。失败记录与游标原子提交，SQLite 单连接协调收发写入。 | 维持显式引用与原 chat/thread 归属、媒体批量准备和分段错误回执。跨 scope 出站报错，打字 Hook、表态工具与头像 API 沿用宿主入口。 |
| 微信 ClawBot | 16 个槽位各自保持扫码、凭证、断线重试与重登。轮询 API 失败恢复上游的错误码状态。失效槽位拒绝后续发送。 | 私聊文本、图片和语音转写，用户允许列表、会话凭证刷新、持久去重和游标提交沿用 iLink 契约。 | 按槽位账号、平台和作用域校验出站，群聊在编码前报错。图片 AES 分段、文本及已发送段数保留，普通回复跳过平台原生引用。 |

Go 适配器通过宿主的 `OutboundMessageEnvelope` 和 `HostHooks` 运行。SnowLuma 使用 Go 原生 SILK 解码库和 FFmpeg。SILK 依赖固定到 `github.com/rolandhe/silk-go v0.0.1`，对应提交 `c9cdbf130a4aae0d8911d34d1462057a5cafa77f`。平台回放核对 MP3 段及消息属性，FFmpeg 编码字节可以不同。Telegram TGS 的 Linux/Docker 构建依赖 `rlottie` 标签和相应库。长 ID 在宿主中使用字符串，出站按平台字段类型编码。

## 第二轮核验（SnowLuma）

| 核验项 | 源码依据 | 结论 | 测试 | 修复 |
| --- | --- | --- | --- | --- |
| 自然解禁跟踪 | `services/ban_tracker.py`、`services/ban_state_store.py`、`runtime/router.py` 的 `start/stop/handle_transport_disconnected` | `banTracker` 在连接就绪后启动，5 秒轮询：成员记录按 `lift_time` 到期解禁，全体禁言每次轮询都重新查询 `get_group_info`；连接建立时用 `get_group_member_info`/`get_group_info` 校正本地记录。合成通知沿用 `is_natural_lift`、`operator_id=null` 和上游文案。状态文件改到 `<plugins>/data/napcat_adapter/ban_state.json`，与上游 `parents[2]` 一致；加载时 `lift_time` 缺失或非法按 `-1` 处理。 | `TestBanTrackerLoadDefaultsMissingLiftTime`、`TestBanTrackerRecordsAndClearsNotices`、`TestBanTrackerRefreshLiftsExpiredMember`、`TestBanTrackerRefreshUpdatesRemoteLiftTime` | 是 |
| 身份查询运行标记 | `plugin.py::_publish_identity_only_status`、`services/identity_only_lease.py::status_badges` | 租约生效期间通过 `HostHooks.ReportStatusBadges` 上报 `identity_only` 标记，`expires_at` 取实际到期时间；租约释放、到期或断连时清空；值未变化不重复上报。路由开关与标记在同一把锁内同步。 | `TestIdentityOnlyBadgeLifecycle` | 是（补齐上报链路） |
| Python 正则语法 | `filters.py` 使用 `re.compile` / `Pattern.search`；白名单无有效规则时丢弃全部消息 | 改用 `regexp2` 并完整转译 Python `re` 差异语法：`\Z`/`\z` 归一为 `\z`、`(?P<name>` 转为 `(?<name>`、`(?P=name)` 转为 `\k<name>`、`{,n}` 转为 `{0,n}`；占有量词（`++`/`*+`/`?+`/`{m,n}+`）按原子与字符类/转义边界转为 `(?>...)`；内联标志 `(?a)` 展开为 ASCII 字符类与词边界、`(?u)`/`(?L)` 兼容放行；无效规则告警后跳过；白名单零规则时丢弃。单条规则 50 ms 匹配超时防灾难性回溯。 | `TestMessageFiltersPythonRegexSyntax`、`TestMessageFiltersPossessiveQuantifiers`、`TestMessageFiltersPossessiveBoundariesAndCharClasses`、`TestMessageFiltersInlineFlags`、`TestMessageFiltersWhitelistWithoutPatternsDropsAll`、`TestMessageFiltersDisabledRegexAllowsAll` | 是 |
| 完整 WebUI 国际化元数据 | `config.py` 的 `_schema_i18n`、`_notice_field`；清单 1.3.3 | `schema_metadata.json` 覆盖全部 44 个字段，其中 36 个带 `en_US`/`ja_JP` 的 label/hint（含 notice 节 12 项），字段集合与上游一致；插件版本同步为 1.3.3；`ParseSettings` 按上游 Pydantic 模型严格校验布尔/整数/浮点数/枚举/QQ号列表与越界值，并在 Host/WebUI 配置保存与启动路径阻断非法配置。 | `TestConfigSchemaMapCarriesInternationalMetadata`、`TestParseSettingsDeduplicatesFilterLists`、`TestParseSettingsValidatesStrictPydanticTypesAndLegacyMigration`、`TestNativeSnowlumaStrictConfigBlocksApplyAndStart`、`TestHandlePluginConfigUpdateRejectsInvalidSnowlumaConfig` | 是 |
| 特殊客户端错误诊断 | `transport.py::_describe_connection_error`、`_log_connection_attempt`、`_build_missing_token_hint`、`_redact_connection_error` | 握手 401/403/404/其它状态、TLS、超时、DNS、端口拒绝、close code 分别给出原因与操作提示；未配置 token 时连接前告警一次，断连日志追加补全 token 提示；脱敏覆盖原值、URL 编码和 `%20` 形式。 | `TestDescribeConnectionErrorHandshakeStatuses`、`TestDescribeConnectionErrorTransportCauses`、`TestRedactDialErrorCoversEscapedToken` | 是（补缺 token 告警与提示） |
| 多层转发 | `codecs/inbound/message_codec.py::_build_forward_segment`、`_build_forward_nodes`、`_extract_forward_messages`、`_convert_forward_content` | 内联节点优先，其次 `get_forward_msg`；支持 `messages`/`content`/`data.messages`/`data.content`；占位作者 `1094950020` 置空；节点内引用只保留 ID；去掉硬编码 5 层上限，改用递归路径已访问节点/指针集合防环（支持 >5 层合法深层嵌套与兄弟 DAG 复用，环引用降级为 `[forward]`）；既无内联节点也无 ID 的转发段整体丢弃；查询失败或空节点降级为 `[forward]`。 | `TestResolveForwardSegmentsNestedInline`、`TestResolveForwardSegmentsDropsEmptyForwardWithoutID`、`TestResolveForwardSegmentsPlaceholderWithoutQuery`、`TestResolveForwardSegmentsDeepNestingExceedsFiveLayers`、`TestResolveForwardSegmentsSelfReferenceCycleDetection` | 是（去掉 5 层上限改为防环递归） |
| 历史附件重取 | `codecs/inbound/message_codec.py::_load_binary_from_segment_data`、`_load_binary_reference`、`_build_reply_segment` | 图片按 base64 字段 → `base64://`/`data:` → 本地路径 → URL 下载 → `get_image` 兜底；引用通过 `get_msg` 取发送者与预览文本，取不到原消息时丢弃引用段。 | `TestResolveInboundImagesLoadsLocalFileAndBase64URL`、`TestPrivateImageRecoversBytesThroughGetImage`、`TestNapCatPrivateCQImageReachesHostAsPicture` | 否（已对齐），补本地文件与 base64 URL 用例 |
| 目标会话落库 | `plugin.py::tool_forward_messages` 调用 `ctx.chat.open_session` 后 `ctx.send.forward(..., storage_message=True, sync_to_maisaka_history=True)` | `snowlumaForward` 走 `chat.open_session` 建流，再以两个标志调用 `send.forward`；宿主能力层保留两个布尔值，发送端口缺省 `storage_message=True` 并同步 maisaka 历史。 | `TestBuildSendRequestKeepsForwardStorageFlags` | 否（已对齐） |

### 三种画像权限

| 画像 | 动作集合 | 出站内容 | 专属能力 |
| --- | --- | --- | --- |
| `onebot_v11`（标准） | 仅 `capabilities.py::STANDARD_ACTIONS`，扩展动作直接 `NotImplementedError` | 仅 `STANDARD_SEGMENTS`；ID 参数在发送前转为整数 | 无厂商扩展 |
| `napcat` | 不限制扩展动作 | 合并转发参数键 `message`；文件内联 `file` 段；语音按 wav 请求 | 无 QZone |
| `snowluma` | 不限制扩展动作 | 合并转发参数键 `messages`；文件拆成 `upload_*_file`；图片动作返回 silk 时转码 mp3 | 七个 QZone 动作与群消息回执确认 |

画像由 `get_version_info.app_name` 探测，`auto` 在握手完成前使用 `onebot_v11` 占位。三种画像共用同一套 token 鉴权方式（Bearer 头加查询参数）。

### 媒体 URL 可达性边界

- 上游 `download_binary`：接受 http/https（含公网、内网与本机环回地址），15 秒总超时，不限制响应大小，非 http(s) 引用按本地普通文件读取。
- MaiGo：适配器媒体下载（`snowluma` `readInboundMedia` 与 `platformio.SegmentMediaBase64`）改用专用 `AdapterMediaHTTPClient`（15 秒超时，环回/内网/链路本地地址直连跳过环境代理，公网地址仍尊重环境代理），通过 `ReadMediaStream` 固定 256 KiB 分块流式读取且取消 64 MiB 人工上限，非 http(s) 引用仅读取普通文件（无 64 MiB 限制）；各平台协议自身强制上限（QQ 官方入站 20 MiB / 出站 100 MiB 与语音 20 MiB、Telegram `max_download_mb` / 出站 50 MiB、微信 `max_image_mb`）保持不变。

## QQ 官方：`_reply_group_message_privately`

源码依据：该方法只出现在内置快照 `src/plugins/built_in/qq_official_adapter/plugin.py:1515`，没有 `@Tool`、`@API` 或 `@MessageGateway` 装饰器；全仓（含独立仓库快照）检索不到任何调用点。SDK 的 `maibot_sdk/components.py::collect_components` 只收集带 `__maibot_component_info__` 属性的成员，动态 API 只能经 `MaiBotPlugin.register_dynamic_api` 注册，二者都不会触达下划线私有方法。结论：上游未暴露任何工具、API 或网关入口，方法不可达；MaiGo 不需要移植，也不应新增同名能力。被动回复窗口、次数、OpenID 匹配等用户可观察行为不变。

## Telegram TGS 构建环境

本机没有可用于验证的 Linux 环境：Docker daemon 未运行（`npipe:////./pipe/dockerDesktopLinuxEngine` 不存在）；WSL 仅有发行版登记，WSL2 虚拟化未启用，无法启动 Debian；Windows 侧没有 gcc、pkg-config 或 librlottie。未强行安装或构造环境。

已固定、可直接执行的验证命令（与 `.github/workflows/release.yml` 和 `deploy/build-rlottie.sh` 同源）：

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.24-alpine sh -ec '
  apk add --no-cache build-base curl meson ninja
  sh deploy/build-rlottie.sh
  CGO_ENABLED=1 go test -tags=rlottie -run TestNativeAdapterTelegramTGS ./test
'
```

缺项：可用的 Docker daemon 或启用虚拟化的 WSL2；`rlottie` 固定提交 `36ddb42d78d1b13c1b1d7e1699aef8a9f339ab6f` 已由脚本校验 sha512；无 `rlottie` 标签时 `tgs_unavailable.go` 会返回明确错误，不影响普通构建。

## 验证

运行前基线（首轮提交 `1a5fc0a` 已复现）：

- `internal/plugin_runtime/translate`：`methods.go:24` 格式串 vet 错误，构建失败。
- `internal/prompt`：`TestResolveTemplateLocatesMainAndInstructions`、`TestListTemplatesAndMetadataUseCategories`。
- `internal/webui/routers`：`TestConfigPromptsListUsesEmbeddedCategorizedTemplates`。

本轮运行后：

- `go test -count=1 -timeout 180s ./internal/platform_io/... ./internal/plugin_runtime/host/...` 全部通过。
- `go test -count=1 ./internal/platform_io/drivers/snowluma/... ./internal/plugin_runtime/capabilities/...` 通过。
- `go test -count=1 -timeout 180s ./test -run '^(TestNativeAdapter|TestSnowluma|TestPrivateReplySendsStickerBytesOverSnowLuma|TestDecodeExternalPluginMessagePreservesNumericReplyID|TestMaimBridgePreservesImageEmojiTypesAndNumericReply|TestReplyToolSchemaExcludesInternalBridgeFields)'` 通过（7.5 s）。
- `go test -count=1 -timeout 120s ./...`：失败集合与基线完全一致，仍为上述三处，无新增失败；其余包通过。

## 仍需实机账号验收

- SnowLuma：真实禁言到期（成员与全体禁言）、身份查询租约到期后的路由恢复与 WebUI 标记显示、Python 正则含命名组/反向引用/`\Z` 的实际过滤、三种画像的对端权限、真实图片 URL 与 `get_image` 兜底、嵌套合并转发。
- QQ 官方：真实群 5 次 / 50 次被动回复、扫码、媒体上传、禁言/踢人/撤回。
- Telegram：真实代理、TGS 贴纸入站（需 `-tags=rlottie` 构建）、头像 API 与表态。
- 微信：真实扫码、掉线重连、换绑与旧数据迁移。

## 待确认差异

- 原第二轮记录的 4 项行为差异（SnowLuma 正则占有量词与 `(?a)`/`(?u)`/`(?L)`、严格 Pydantic 配置校验、合并转发 5 层上限改防环递归、媒体下载内网/环回与 >64 MiB 流式支持）均已完成与上游对齐，当前无待确认差异。
