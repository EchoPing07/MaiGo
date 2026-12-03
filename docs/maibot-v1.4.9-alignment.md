# MaiBot v1.4.9 对齐审查矩阵

本次对照 MaiGo 基线 `cda74f462bf8f01284e77ef36a777e1636053932`（MaiGo v1.4.8）与官方 MaiBot v1.4.9 tag `8bcdd666dc6e490b41cadf0dd31532882bdea623`。任务接单时 `origin/main` 为上述 MaiGo 基线，工作执行期间远端前进到 `8cb38bc` 并只涉及 Python bridge 插件配置模型覆盖；本分支仍保持独立在接单基线上，没有合并线上正在进行的主线工作。官方发布包依赖 `maibot-dashboard==1.10.9`、`maibot-plugin-sdk==2.23.0`，配置版本为 bot `8.16.42`、model `1.17.30`，数据库目标版本为 63。桌宠 Tauri 包维持上游 `1.0.1`，Windows 增加 DPAPI 凭据存储所需的加密 API feature。上游 tag 没有 Git submodule gitlink。

## 行为对照

| 范围 | MaiBot v1.4.9 契约 | MaiGo 对齐 | 验证和边界 |
| --- | --- | --- | --- |
| 模型请求与计费 | Anthropic Messages、非流与 SSE、图片与工具、结构化输出、缓存 token | 新增原生 Anthropic client，使用 Provider 鉴权配置、`/v1/messages`、请求快照、cache read/write token 与既有价格计算 | 本机假 HTTP 服务验证请求路径、鉴权头、工具定义、输入/输出及 cache usage；修正了 SSE `message_delta` 仅包含部分 usage 时覆盖 `message_start` 用量的问题。未访问第三方模型，无在线凭据或对话。服务错误响应与请求超时未做独立注入验证 |
| Planner 工具与调度 | `load_all_tools` 暴露会话可用的可见及延迟工具；群聊查看概率按有效频率平方计算 | 默认值、普通与 Focus 工具清单、延迟工具提示及平方概率已接入 | `go build ./...` 已通过。未运行真实聊天及模型工具循环，概率采样未做线上流量验收 |
| 长期记忆默认值 | A_Memorix 默认启用，启发式记忆拉起默认启用；群聊近期上下文新增 TopicGraphRetriever | 内存总开关与启发式默认已改为启用；群聊启发式检索现以最近窗口构造受限查询，并显式传入共享会话范围和群 ID。旧库迁移目标已推进至 MaiBot v1.4.9 数据库 v63 | 隔离 SQLite v58 升至 v63，`PRAGMA quick_check` 返回 `ok`。MaiGo 仍用现有双路检索，不含 TopicGraphRetriever 的图/语义融合算法和专用 `retrieve_recent_chat_context`，群聊近期召回结果不等价 |
| 人物资料与事实 | 官方 tag 在 A_Memorix 中保留近期人物资料、事实证据和投递链路变更 | 复用基线已有的人物资料、事实抽取去重、上下文写回与投递实现，没有重做已有记忆移植 | 本次未对真实模型或聊天做事实抽取/人物资料回写验收。旧人物库没有在本次隔离实例中单独构造对照夹具 |
| 黑话状态与作用域 | 判定待定状态、全局/群/聊天释义版本、证据关联、组成员变更继承与退组快照 | 数据库迁移新增 v61/v62/v63，接入版本、证据、作用域列表、证据和 move/merge/split API。v63 迁移支持相通组显式成员与规则匹配、重叠成员排除、人工释义优先和证据链接继承 | 隔离迁移验证了规则匹配、人工释义优先、证据合并及重叠组保持聊天本地释义。运行中相通组成员变更的继承/退组冻结、负 ID 快照读取和物化仍未移植，`split` 还没有等价的 ID 区间语义。工作区现有 scope API 不是完整验收 |
| 表情管理与媒体 | 表情锁定、批量覆盖、识别入口和统一媒体目录；插件可读表情媒体 | 增加 `images.is_locked`、表情管理路由和 `data/emoji` 迁移；新增插件 `emoji.*` 与 `image.*` 能力 | 隔离旧文件从 `stickers/` 移入 `data/emoji/` 并回读成功。上传、重复 409、覆盖、锁定筛选及解锁 API 均实测。模型识别入口返回可用列表为空，未调用外部模型 |
| 插件 SDK 与能力 | Python SDK 2.23.0，插件能力读取统一媒体，管理契约共享原版 Dashboard | Python bridge 锁定 SDK 2.23.0，新增插件媒体能力；保持既有 gRPC 管理实现 | 临时实例实际加载官方 v1.4.9 `hello_world_plugin`，状态 `success`，发现 `time` 命令和 `compare_numbers` 工具；临时插件声明 `emoji.list`/`emoji.get_by_hash` 权限并实际读取迁移后的表情图像字节。也加载当前平台 `go_native` SnowLuma 插件，使用回环未监听端口且禁用真实连接。未覆盖插件升级/卸载、进度 WebSocket、远程 Bridge 或生产依赖安装 |
| WebUI 与桌宠协议 | Dashboard 1.10.9；桌宠全局快捷键、纯文本图片超时、远端皮肤按需取图及认证会话协议 | 发布工作流、Docker 和 README 固定 Dashboard 1.10.9；配置模型含快捷键及超时，远端皮肤资产路由已挂载，Tauri transport 与 skin cache 已更新 | 一次性宿主实测官方 Dashboard 静态页、认证、候选供应商列表和远端 API。桌宠 Tauri GUI、真实 WebView2 快捷键、皮肤切换/缓存未运行验收。当前系统未提供 `cargo`/`rustc`，Linux 桌面构建无法执行 |

## 发布与配置

- 上游 MaiGo `pyproject.toml` 已将 Dashboard 锁到 `1.10.9`，MaiGo 的 Go 发布入口为 Dockerfile 和 GitHub release workflow，二者现已同步固定该版本。
- Python bridge 新安装锁文件与版本声明为 SDK `2.23.0`，本机一次性 Python 3.13 环境实际导入到该 SDK 版本。
- MaiGo bot/model 配置目标分别为 `8.16.42` 和 `1.17.30`。默认 bot 配置包含上游新增工具全量加载、桌宠快捷键与屏幕超时字段。
- 配置生成写入路径和默认值补全在 `internal/config/maibot/config_generation.go` 与 `bot_defaults.go`。生成的 Go 类型和 WebUI schema 是仓库内已提交产物，但这份 checkout 未包含 `scripts/gen_maibot_config_types.py` 所标注的生成器脚本，本次按官方字段与当前数据结构更新已有产物。
- 显式 `a_memorix.plugin.enabled=false` 与 `heuristic_memory_recall_enabled=false` 在升级写回路径必须保留。工作区保留这两个值的 `false`，隔离实例从 bot v8.16.37、model v1.17.30 升级后分别回读 `false`、`false` 与用户设置的 planner temperature `0.4321`，配置版本更新为 bot `8.16.42`、model `1.17.30`。
- `config_schema.json` 的 Provider 类型描述已加入 Anthropic；配置文件仍采用单行紧凑 JSON。

## 未完成验收

- TopicGraphRetriever 群聊近期记忆行为尚未实现。
- 相通组日常编辑、成员变更和退组快照的黑话数据迁移尚未实现，故不能宣称黑话作用域完整对齐。
- Windows 发布采用的静态 CGO+libwebp 构建、Docker/Alpine 发行链路未能在当前环境运行；已通过 Windows 普通构建、`go build ./...` 和 Linux amd64 `CGO_ENABLED=0` 二进制构建。
- 桌宠 GUI 与 Tauri 平台构建未执行。之前 `npm run test:smoke` 的源码脚本已更新，但本机没有 Rust 工具链和可运行的候选 Tauri 二进制。
- 没有进行同夹具内存占用/延迟对照，原有 whole-service memory optimization 保留。
- 所有运行和数据库夹具均位于系统临时目录。没有推送、PR、合并、线上调用或部署。
