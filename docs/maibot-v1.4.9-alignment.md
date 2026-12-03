# MaiBot v1.4.9 对齐审查矩阵

对照上游官方 MaiBot v1.4.9 tag `8bcdd666dc6e490b41cadf0dd31532882bdea623`。本分支从 `origin/main` `8cb38bc10b42dbaaeb298f720f5d898b2aa49af6` 起，七个本地提交后合并同一提交；合并只带入 `python_bridge/maigo_bridge/manager.py` 与 `sdk_compat` 三处上游改动，`git diff 8cb38bc..HEAD -- python_bridge` 为空，没有覆盖并发修改或冲突残留。官方发布包依赖 `maibot-dashboard==1.10.9`、`maibot-plugin-sdk==2.23.0`，配置目标为 bot `8.16.42`、model `1.17.30`，数据库目标版本 63。桌宠 Tauri 包维持上游 `1.0.1`。

## 行为对照

| 范围 | MaiBot v1.4.9 契约 | MaiGo 对齐 | 验证和边界 |
| --- | --- | --- | --- |
| 模型请求与计费 | Anthropic Messages、非流与 SSE、图片与工具、结构化输出、缓存 token | 原生 Anthropic client、Provider 鉴权、`/v1/messages`、请求快照、cache read/write token 与已有价格计算 | 本机假 HTTP 服务验证请求路径、鉴权头、工具定义、输入输出与 cache usage；修正 SSE `message_delta` 部分 usage 覆盖 `message_start` 的问题。未访问第三方模型，无在线凭据或对话；服务错误与超时未单独注入 |
| Planner 工具与调度 | `load_all_tools` 暴露可见及延迟工具；群聊查看概率按有效频率平方计算 | 默认值、普通/Focus 工具清单、延迟工具提示及平方概率已接入 | `go build ./...` 通过；未运行真实模型工具循环 |
| 长期记忆默认值 | A_Memorix 默认启用，启发式记忆拉起默认启用；群聊近期上下文新增 TopicGraphRetriever | 默认值与 `retrieve_recent_chat_context` 已接入 Host/Kernel/Service/Native 全链路；逐消息独立检索后按显著性、低分压制与时间平局融合，并显式传递共享会话范围与群 ID | 隔离导出/服务层夹具验证了请求合法性、窗口语义和返回过滤。算法仍是 DualPath 双路融合，未移植上游 2955 行 `TopicGraphRetriever` 的离线话题重要性求解（软球面 K-Means、PPR、EVT 探针草图）与话题门控图扩散，群聊召回分数不等价 |
| 人物资料与事实 | 近期人物资料、事实证据和投递链路 | 复用基线实现 | 未对真实模型或聊天做事实抽取/回写验收 |
| 黑话状态与作用域 | 判定待定状态、全局/群/聊天释义版本、证据关联、组成员变更继承与退组快照、负 ID 继承版本、导入复核 | 数据库 v61–v63；运行时支持继承版本列表/详情/物化/编辑/删除/状态；相通组加入合并贡献来源、退组冻结、全局收缩继承、停用/删除归档；暂存线索按聊天重放并沿用正常推断门槛，推断完成清理队列；WebUI 增加总览、逐词统计、共享计数、导出 v2、导入预览与 replace/merge/reviewed_skip、重叠组拒绝与 `jargon_conflicts` | 临时 v63 库夹具实际验证：继承负 ID 列表/详情、物化编辑、暂存线索重放与推断清理、通用词条关联、入组 `contributing_chats`、退组快照、停用归档、重叠拒绝、导入预览/覆盖/新词证据、共享组与冻结快照参与上下文匹配。未运行官方 Dashboard 的真实导入交互 |
| 表情管理与媒体 | 表情锁定、批量覆盖、识别入口和统一媒体目录；插件可读表情媒体 | `images.is_locked`、管理路由、`data/emoji` 迁移、插件 `emoji.*`/`image.*` 能力 | 隔离旧文件迁移、上传、重复 409、覆盖、锁定筛选与解锁均实测；模型识别入口返回空列表 |
| 插件 SDK 与能力 | Python SDK 2.23.0，插件能力读取统一媒体，管理契约共享原版 Dashboard | Bridge 锁 SDK 2.23.0，新增媒体能力，保持 gRPC 管理实现 | 临时实例实际加载官方 v1.4.9 `hello_world_plugin` 与 `go_native` SnowLuma；未覆盖插件升级/卸载、进度 WebSocket、远程 Bridge |
| WebUI 与桌宠协议 | Dashboard 1.10.9；桌宠快捷键、纯文本图片超时、远端皮肤按需取图及认证会话 | Dashboard 版本固定、桌宠配置字段、远端皮肤路由、Tauri transport 与 skin cache 已更新 | 上一轮验证官方 Dashboard 静态页、认证、候选供应商与远端 API。本轮新增接口通过服务层夹具验证；Tauri GUI/WebView2 快捷键/皮肤缓存未运行 |

## 发布与构建

- 版本：`internal/common/version/version.go` 为 `1.4.9` / `1.10.9`；`internal/config/maibot/loader.go` 为 bot `8.16.42`、model `1.17.30`；插件契约与 Python bridge 为 SDK `2.23.0`。
- 普通构建：`go build ./...` 通过；受影响包 `go vet` 通过。
- CGO 构建（Windows + MSYS2 mingw，release 标签去掉本机不可得的 rlottie）：
  `CGO_ENABLED=1 CC=gcc CXX=g++ CGO_CFLAGS=-I.../mingw64/include CGO_LDFLAGS="-L.../mingw64/lib -lwebp -lsharpyuv -lm" go build -tags "sqlite_fts5 sqlite_stat4 sqlite_math_functions sqlite_dbstat"` 生成 `1.4.9` 二进制。临时实例启动并达到“麦麦已上线”，Worker 日志确认 `{"driver": "mattn/go-sqlite3"}`，新建库为 schema v63。
- Linux 静态 CGO / Docker 发布构建未执行：本机 Docker daemon 未运行（`docker info` 连接 `dockerDesktopLinuxEngine` 失败），`docker desktop start` 超时，WSL2 Debian 启动返回 `HCS_E_HYPERV_NOT_INSTALLED`，宿主未启用虚拟化。无法在本机运行 release workflow 的 Alpine 静态链接与 `rlottie` 构建。
- rlottie：Windows CGO 验证未包含 `rlottie` 标签，本机没有 meson/ninja 与 rlottie 静态库；发布用 Alpine 镜像会按 `deploy/build-rlottie.sh` 构建。
- 桌宠 Tauri：本机没有 `cargo`/`rustc` 与 MSVC 构建工具，`node_modules` 未安装，无法运行 `npm run test:smoke` 或真实 WebView2 GUI。已对 `renderer/*.js` 与 `scripts/*.cjs` 执行 `node --check`，`package.json`、`Cargo.toml`、`Cargo.lock` 版本均为 `1.0.1`，Windows 依赖包含 DPAPI 所需加密 API。

## 同夹具内存对照

- 夹具：同一份由基线二进制创建的 bot v8.16.37 / schema v58 SQLite 库与配置副本；每个样本从该副本重新复制，关闭终端输入，顺序运行。当前分支在启动时执行 v58→v63 与配置升级，基线不升级。
- 测量：Windows 进程 WorkingSet64 / PrivateMemorySize64 之和（Host + Worker），启动后 10 秒与 20 秒各取一次，共 3 次运行 × 2 个采样点；`/health` 20 次 p50。
- WorkingSet 均值：基线 107,074,901 B（约 102.11 MiB），当前 108,143,957 B（约 103.13 MiB），差 +1.02 MiB（+1.0%），落在运行间波动范围内。
- Private 均值：基线 153,584,981 B（约 146.47 MiB），当前 154,401,451 B（约 147.25 MiB），差 +0.78 MiB（+0.53%）。
- 就绪时间：当前 834/871/905 ms，基线 471/482/842 ms；当前包含每次启动的 v58→v63 与配置升级。
- `/health` p50：两边均约 2.010 s，差异小于 2 ms；该数值包含宿主转发/调度开销，不作为应用内延迟结论。
- 数据只来自隔离临时目录，不接触线上或上游运行数据。

## 未完成验收

- TopicGraphRetriever 的离线话题重要性求解、EVT 零分布门控、话题路由与 1–2 跳图扩散未移植；当前为 DualPath 双路逐消息融合，群聊近期召回不等价。
- 官方 Dashboard 的新黑话接口（总览、导入预览、导出 v2、共享统计）未在真实 1.10.9 页面完成点击级联调，仅验证服务层契约与路由注册。
- Linux 静态 CGO/Docker/Alpine 发布链路、rlottie 构建未在本机执行；Tauri 平台构建与 GUI 冒烟未执行。
- 所有运行、数据库与二进制夹具位于系统临时目录，未新增持久测试文件，未启动或写入 `D:\CODE\bot\MaiBot` 的运行入口、数据和配置。
