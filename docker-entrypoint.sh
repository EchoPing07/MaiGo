#!/bin/sh
set -eu

# 只读根目录下 config/data/logs/plugins/temp 由命名卷或 tmpfs 提供；
# media/stickers 可能没有挂卷，此时目录属于镜像层且不可写，chown 失败不能拖垮启动（镜像构建期已设好属主）
for dir in /app/config /app/data /app/host /app/bots /app/logs /app/plugins /app/temp /app/media /app/stickers; do
    mkdir -p "$dir" 2>/dev/null || true
    chown maibot:maibot "$dir" 2>/dev/null || true
done

# 数据库是 SQLite（/app/data/MaiBot.db），随 data 卷备份/恢复，无需 postgresql 客户端

# 模型与 MCP 密钥由 MAIBOT_SECRET_KEY 加密；首次启动自动生成并随 data 卷保存
secret_file=/app/data/.secret_key
if [ -z "${MAIBOT_SECRET_KEY:-}" ]; then
    if [ -s "$secret_file" ]; then
        MAIBOT_SECRET_KEY=$(cat "$secret_file")
    else
        MAIBOT_SECRET_KEY=$(head -c 32 /dev/urandom | base64 | tr -d '\n')
        (umask 077; printf '%s' "$MAIBOT_SECRET_KEY" > "$secret_file")
        chown maibot:maibot "$secret_file" 2>/dev/null || true
    fi
    export MAIBOT_SECRET_KEY
fi

export MAIBOT_INSTANCE_DIR="${MAIBOT_INSTANCE_DIR:-/app}"
export PYTHONDONTWRITEBYTECODE=1
sh /usr/local/lib/maigo/sync_bundled_plugins.sh /app

exec su-exec maibot:maibot "$@"
