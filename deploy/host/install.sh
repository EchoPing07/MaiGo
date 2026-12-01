#!/usr/bin/env bash
# 首次安装建立用户和目录，并安装 systemd 单元与推送入口。
# 只在服务器上跑一次；后续发布由 CI 推送或 update.sh 拉取。
set -euo pipefail

ROOT="${1:-/opt/maigo}"
SERVICE_USER=maibot
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

log() { printf '[install] %s\n' "$*"; }

if [ "$(id -u)" -ne 0 ]; then
    echo "需要 root 运行" >&2
    exit 1
fi

if ! id "$SERVICE_USER" >/dev/null 2>&1; then
    log "创建系统用户 $SERVICE_USER"
    useradd --system --home-dir "$ROOT" --shell /usr/sbin/nologin "$SERVICE_USER"
fi

log "创建目录 $ROOT"
mkdir -p "$ROOT"/{app,releases,deploy,incoming}
install -d -m 755 -o "$SERVICE_USER" -g "$SERVICE_USER" "$ROOT/.cache/uv"
for script in deploy.sh update.sh ci-trigger.sh migrate-from-docker.sh sync_bundled_plugins.sh; do
    install -m 755 "$SCRIPT_DIR/$script" "$ROOT/deploy/$script"
done

if [ ! -f "$ROOT/maigo.env" ]; then
    log "生成 maigo.env"
    install -m 600 "$SCRIPT_DIR/maigo.env.example" "$ROOT/maigo.env"
fi

install -m 644 "$SCRIPT_DIR/maigo.service" /etc/systemd/system/maigo.service
systemctl daemon-reload

chown -R "$SERVICE_USER:$SERVICE_USER" "$ROOT/app" "$ROOT/releases" "$ROOT/incoming"
chown root:"$SERVICE_USER" "$ROOT/maigo.env"
chmod 640 "$ROOT/maigo.env"

log "安装完成"
log "下一步：在 $ROOT/maigo.env 填 MAIBOT_SECRET_KEY，然后 systemctl enable --now maigo"
log "已有 Docker 数据时先跑 $ROOT/deploy/migrate-from-docker.sh $ROOT"
log "发布：CI 用受限密钥调 $ROOT/deploy/ci-trigger.sh 传提交号，服务器自行从镜像拉包部署"
