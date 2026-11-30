# 原生适配器上游核对

MaiGo 基线为 `D:/CODE/bot/MaiGo` 本地 `main` 的 `8f374b62140a20da7b10d1f2784cd77a188683dc`。Orca 隔离分支从同一提交起步。清单以 `internal/plugin_runtime/native_adapter_register.go` 为准，四个原生适配器是 SnowLuma、QQ 官方、Telegram 和微信 ClawBot。`onebot` 提供共用数据结构和表情目录。`maim_bridge` 接入主程序的 legacy 消息服务器，使用独立的生命周期和路由。

## 源码快照

| 适配器 | 固定源码和关键路径 |
| --- | --- |
| SnowLuma | `Mai-with-u/MaiBot-SnowLuma-Adapter` 的 `bc3e98d1bae330d8e6ef633ad4bf14b3d727b883`，插件 1.3.3，配置 2.8.0。比对 `config.py`、`plugin.py`、`capabilities.py`、`profile.py`、`transport.py`、`runtime/router.py`、`codecs/`、`services/` 和 `apis/`。[固定快照](https://github.com/Mai-with-u/MaiBot-SnowLuma-Adapter/tree/bc3e98d1bae330d8e6ef633ad4bf14b3d727b883) |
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

## 待核验与剩余差异

- SnowLuma 的自然解禁跟踪、身份查询运行标记、Python 正则特有语法、完整 WebUI 国际化元数据和特殊客户端错误诊断仍需逐分支对照。多层转发、历史附件重取和目标会话落库需要带宿主端口的数据夹具。三种画像的真实对端权限和媒体 URL 可达性也需要独立验收。
- QQ 上游新增的 `_reply_group_message_privately` 目前仅存在于私有方法定义，源码中暂无工具、API 或网关入口调用。真实 QQ 群需分别验证 5 次和 50 次权限、扫码、媒体上传及群管理。MaiGo 基线中的 QQ ASR 原音保留行为继续沿用。
- Windows 回放覆盖 Telegram 本地 Bot API 与微信本地 iLink/CDN。实际 Telegram 代理、Linux 的 rlottie TGS 构建、真实微信扫码、掉线和换绑仍待实机复核。旧微信账号数据迁移以 MaiGo 已有映射为依据。

## 验证

- `go test -count=1 -timeout 90s ./internal/platform_io/... ./internal/plugin_runtime/host ./internal/plugin_runtime/hostports ./internal/plugin_runtime/capabilities ./internal/bootstrap ./internal/chat/wiring` 通过。
- `go test -count=1 -timeout 90s ./test -run '^(TestNativeAdapter|TestSnowluma|TestQQOfficial|TestPrivateReplySendsStickerBytesOverSnowLuma)'` 通过。最终整仓复跑中的 `MaiGo/test` 通过，包含 QQ 被动回复和用户头像、OneBot 标准与 SnowLuma 画像、合并转发、通知、SILK 转码和小程序回放。
- `go test -count=1 -timeout 120s ./...`。`internal/plugin_runtime/translate` 的 `methods.go:24` 触发 Go 1.27.3 格式串 vet 错误。`internal/prompt` 的两项目录测试和 `internal/webui/routers` 的模板列表测试失败。以同一基线提交独立归档重跑这三个包，复现相同失败。

协议测试使用本地 WebSocket、HTTPS 和 Bot API/iLink 夹具。工作保留在隔离分支。整仓测试存在基线失败，主工作区同时保有已暂存的文档移动和未暂存编辑。
