# MaiGo —— Maibot On Golang

[![License](https://img.shields.io/badge/license-GPLv3-blue.svg)](https://github.com/huntersxy/maigo/blob/main/LICENSE)
[![GitHub stars](https://img.shields.io/github/stars/huntersxy/maigo.svg)](https://github.com/huntersxy/maigo/stargazers)
[![GitHub issues](https://img.shields.io/github/issues/huntersxy/maigo.svg)](https://github.com/huntersxy/maigo/issues)
[![GitHub pull requests](https://img.shields.io/github/issues-pr/huntersxy/maigo.svg)](https://github.com/huntersxy/maigo/pulls)

## 描述

MaiGo 是 MaiBot 的 Golang 移植版本，致力于在保持原版逻辑与行为的同时实现更低的内存占用和可选的 Go 平台专属优化。

MaiBot 拥有丰富的功能模块，支持 QQ 群聊/私聊智能对话、多平台适配器接入（OneBot/NapCat/SnowLuma 通过插件）、LLM 多模型路由与任务分配、Maisaka 规划器、Focus 共享组多会话协同、消息去抖与心流调度、主动发言与退避、回复生成、长期记忆 A_Memorix、人物画像、黑话/表达方式/表情包学习、工具系统、插件运行时、MCP 客户端、WebUI 管理后台、文件传输与媒体处理、桌面宠物、ACP 外接 Agent、统计遥测、配置热重载、日志系统、自动更新等。

## 模块文档

以下两份文档分别作为 MaiGo 与 MaiBot 上游差异最大的两个模块的唯一专属介绍文档（基于当前 Go 原生架构编写）：

- [插件系统（PLUGINS.md）](./PLUGINS.md)：进程内原生插件、`go_native`（`MaiGo/plugins/sdk`）与独立 gRPC `python_bridge` 双模式、`Host` 生命周期与 105 项宿主能力。
- [适配器与 Platform I/O 系统（ADAPTERS.md）](./ADAPTERS.md)：`Platform I/O` 路由与策略中枢、独立 Go OneBot 插件及三类进程内适配器（QQ 官方、Telegram、微信 ClawBot）、`maim_bridge` 与入/出站全链路。


## 部署

### Docker

```bash
docker compose up -d --build
docker compose logs maigo | grep "WebUI 临时登录密码"
```

WebUI 在 `http://<host>:7468`。容器内以宿主模式运行，Bot 在 `bots/<id>/` 下由宿主拉起，
运行状态用 `docker compose exec maigo /app/maigo host status` 查询。

compose 默认使用清华 APK/PyPI 与 `goproxy.cn` 构建，可在 `.env` 中覆盖：

```bash
MAIGO_APK_MIRROR=mirrors.tuna.tsinghua.edu.cn
MAIGO_PIP_INDEX_URL=https://pypi.tuna.tsinghua.edu.cn/simple
MAIGO_GOPROXY=https://goproxy.cn,direct
MAIGO_GOSUMDB=sum.golang.google.cn
```

Docker Hub 拉取基础镜像失败时，把 `deploy/daemon.json.example` 的
`registry-mirrors` 合并进 Docker 的 `daemon.json` 并重启引擎。

端口冲突时：

```bash
MAIBOT_WEB_PORT=8080 docker compose up -d
```

首次启动自动生成配置与 `MAIBOT_SECRET_KEY`，密钥保存在 data 卷的 `.secret_key`。
模型 `api_key` 在 WebUI 填写，内置适配器在 WebUI「适配器设置」启用并配置。

### 非 Docker

从源码构建的 Linux 环境需 cgo 与 `libwebp`。装好 `maibot-dashboard==1.10.8` 后把 `MAIBOT_DASHBOARD_DIR` 指向其 `dist`。
发行包和 Docker 镜像使用内置 SQLite amalgamation。源码构建可用 `CGO_ENABLED=1` 和
`-tags "sqlite_fts5 sqlite_stat4 sqlite_math_functions sqlite_dbstat"` 选用同一后端。
无 C 工具链的开发和交叉构建可继续使用 Go 后端，启动日志会记录实际驱动。
Python 插件由独立 `python_bridge` 运行：默认 `MAIGO_GRPC_BRIDGE_MODE=managed`，存在启用中的 Python 插件时按需拉起 `python_bridge/`（需 `uv`）；也可设为 `remote` 由外部容器拨号接入，详见 [python_bridge/README.md](python_bridge/README.md)。
非 Docker 首次启动需设置 `MAIBOT_SECRET_KEY`（`openssl rand -base64 32`）。

systemd 宿主部署（静态二进制 + 自动部署）见 [docs/host-deploy.md](docs/host-deploy.md)：
CI 在 push `main` 时构建并创建 `rolling-<短提交>` Release，再经受限密钥通知服务器；
服务器从镜像加速源拉包、校验、切换，失败自动回滚。手动执行 `update.sh` 会取最新的滚动构建。

## 适配器生命周期

Platform IO 中的插件网关驱动负责路由与投递，插件宿主管理适配器连接。网关重连只更新路由绑定，禁用、重载和关停时停止连接。

## 贡献

A_Memorix 的 SQLite 事务在 Go 中独占一条池连接。事务内调用其他存储方法时显式传递 `tx.Conn()`，嵌套事务在原连接上使用保存点；普通调用仍从池中取连接。这对应 Python 按线程复用事务连接的行为。

欢迎任何形式的贡献！请遵循以下步骤：

1. **Fork** 本仓库。
2. **创建分支**：`git checkout -b feature/your-feature`。
3. **提交代码**：遵循代码规范，保持代码清晰。
4. **编写测试**：确保新功能通过单元测试。
5. **提交 PR**：在 `main` 分支上发起 Pull Request，描述所做更改。
6. **代码审查**：项目维护者将进行审查，可能会提出修改建议。

提交 PR 前请确保 `go build ./...` 与 `go test ./...` 通过。

## 许可证

本项目采用 **GPL v3** 许可证。详情请参见 [LICENSE](LICENSE)。

---
