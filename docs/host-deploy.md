# MaiGo 宿主部署（systemd + 静态二进制）

不依赖 Docker 的生产部署：push `main` 后 GitHub Actions 构建静态二进制并创建独立的
`rolling-<短提交>` 预发布，随即用受限 SSH 密钥通知服务器；服务器按提交号定位对应 Release，
走镜像加速下载、按 API digest 校验、切换并重启，健康检查失败自动回滚。Release 与下载 URL
每次构建都不同，镜像无法返回旧包。仓库内不含任何服务器地址（地址与密钥都在 Secrets），
该密钥被 `command=` 锁成只能触发部署，拿不到 shell。

## 目录布局

```
/opt/maigo/
├── app/         实例目录（config data host bots logs plugins media stickers depends-data）
├── releases/    每次发布的产物，保留最近 3 个；滚动构建记为 dev-<短提交>
├── current -> releases/<id>/
├── deploy/      install.sh / deploy.sh / update.sh / ci-trigger.sh / migrate-from-docker.sh / sync_bundled_plugins.sh
├── incoming/    下载或手工投放的发布包
└── maigo.env    环境变量（640 root:maibot，含密钥）
```

`current` 包含 `maigo`、静态插件编译用的 `go`、`dashboard/dist`、`desktop_pet/presets`、可选 `bundled-plugins` 与 `host-scripts`。`deploy.sh` 把 `host-scripts` 写回 `deploy/`，再把随包插件同步到实例 `app/plugins/`，并保留插件配置与数据。

表达向量聚类在 Go 进程内执行。从使用 Python 兼容侧车的版本升级时，可以从
`maigo.env` 移除旧的 `MAIBOT_COMPAT_*` 设置，以及指向 `current/pycompat-src` 的
`MAIBOT_SOURCE_ROOT`。已有表达向量索引可继续使用。

Go 的表达向量精确检索通过只读文件映射按需访问向量行。JSON 清单和 NPZ 文件仍是权威数据，
Python 可以直接读取 Go 生成的文件。Go 载入已有压缩 NPZ 时，将归一化后的向量写入临时映射，
新提交的未压缩 NPZ 直接映射。临时映射可从原索引重建，回滚只需要保留 JSON 和它引用的 NPZ。
这一 Go 实现保留现有浮点运算、排序和分簇，避免在进程内长期保留全部 float32 数据。

## 首次安装

托管 Python 插件需要 Python 3.11 或更新版本及 `uv`。将 `uv` 安装到 `maigo.service` 可执行的路径（如 `/usr/local/bin`）。安装脚本创建 `/opt/maigo/.cache/uv`，各次发布共用此缓存。
可以在 `maigo.env` 中设置 `UV_PROJECT_ENVIRONMENT=/opt/maigo/bridge-venv`，让托管 Bridge 在各次发布间复用 Python 环境。该目录需由 `maibot` 用户写入。

```bash
sudo bash deploy/host/install.sh /opt/maigo
sudo vi /opt/maigo/maigo.env          # 填 MAIBOT_SECRET_KEY
sudo systemctl enable --now maigo
```

已有 Docker 部署时用 `migrate-from-docker.sh` 把命名卷数据搬进 `app/`（卷与镜像保留）：

```bash
sudo bash deploy/host/migrate-from-docker.sh /opt/maigo
```

## 发布

| 通道 | 触发 | Release tag | 用途 |
| --- | --- | --- | --- |
| 滚动 | push `main` | `rolling-<短提交>`（prerelease，每次新 Release） | 日常迭代，自动部署 |
| 版本 | push `v*` tag | `v1.4.5` | 归档、指定版本部署 |

push `main` 的流程：CI 构建 → 创建 `rolling-<短提交>` → SSH 调 `ci-trigger.sh <提交号>` →
服务器 `update.sh --expect-commit` 定位 `rolling-<提交前7位>`，确认 Release 里的提交匹配后，从
`MAIGO_GH_MIRRORS`（默认 `gh-proxy.com`、`ghfast.top`）下载 44MB 包，
用 GitHub API 的 sha256 digest 校验，再交给 `deploy.sh`。部署完成后 CI 只保留最新
10 个 `rolling-*` Release，其余连同 tag 删除。

手动触发（无参数时自动取最新的 `rolling-*`）：

```bash
sudo /opt/maigo/deploy/update.sh --dry-run   # 只看是否可更新
sudo /opt/maigo/deploy/update.sh             # 立即拉取最新滚动构建并部署
sudo MAIGO_RELEASE=rolling-abc1234 /opt/maigo/deploy/update.sh   # 指定某次滚动构建
sudo MAIGO_RELEASE=latest /opt/maigo/deploy/update.sh            # 改跟正式版本 Release
```

也支持离线包：把 `maigo-<ver>-linux-amd64.tar.gz` 放进 `incoming/` 后

```bash
/opt/maigo/deploy/deploy.sh /opt/maigo/incoming/maigo-1.4.5-linux-amd64.tar.gz
```

回滚：`deploy.sh --rollback` 切回上一个 release。重复发布按包指纹
（`.package.sha256`）判定，内容变了才会重新部署。

## 回退到 Docker

命名卷在迁移时不删除：

```bash
cd /opt/maigo && docker compose up -d
```
