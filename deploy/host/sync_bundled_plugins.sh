# sync_bundled_plugins.sh
# 将发布包内 bundled-plugins 同步到实例 plugins/，保留已有 config.toml 与 data/
# 由 deploy.sh 在切换 current 后调用。
set -eu

ROOT="${MAIGO_ROOT:-/opt/maigo}"
RELEASE_DIR="${1:-}"
SERVICE_USER="${MAIGO_SERVICE_USER:-maibot}"

log() { printf '[bundled-plugins] %s\n' "$*"; }

if [ -z "$RELEASE_DIR" ] || [ ! -d "$RELEASE_DIR" ]; then
    log "跳过：发布目录无效"
    exit 0
fi

BUNDLE="$RELEASE_DIR/bundled-plugins"
if [ ! -d "$BUNDLE" ]; then
    log "跳过：本包未附带 bundled-plugins"
    exit 0
fi

INSTANCE_ROOT="${MAIBOT_INSTANCE_DIR:-$ROOT/app}"

bundled_bin_needs_sync() {
    python3 - "$1" "$2" <<'PY'
import hashlib, json, os, re, sys

src, dst = sys.argv[1], sys.argv[2]

def load_ver(root):
    try:
        m = json.load(open(os.path.join(root, '_manifest.json'), encoding='utf-8'))
        raw = str(m.get('version') or (m.get('plugin_info') or {}).get('version') or '')
        nums = [int(x) for x in re.findall(r'\d+', raw)]
        return tuple(nums)
    except Exception:
        return ()

def bin_hashes(root):
    base = os.path.join(root, 'bin')
    out = {}
    if not os.path.isdir(base):
        return out
    for dirpath, _, filenames in os.walk(base):
        for name in filenames:
            full = os.path.join(dirpath, name)
            rel = os.path.relpath(full, base)
            h = hashlib.sha256()
            with open(full, 'rb') as f:
                for chunk in iter(lambda: f.read(65536), b''):
                    h.update(chunk)
            out[rel] = h.hexdigest()
    return out

sv, dv = load_ver(src), load_ver(dst)
if dv and sv and dv > sv:
    sys.exit(1)
if sv and (not dv or sv > dv):
    sys.exit(0)
sys.exit(0 if bin_hashes(src) != bin_hashes(dst) else 1)
PY
}

sync_one() {
    local src="$1"
    local plugins_root="$2"
    local manifest="$src/_manifest.json"
    [ -f "$manifest" ] || return 0
    local plugin_id
    plugin_id="$(python3 - "$manifest" <<'PY'
import json, sys
m = json.load(open(sys.argv[1], encoding='utf-8'))
info = m.get('plugin_info') if isinstance(m.get('plugin_info'), dict) else {}
pid = m.get('id') or info.get('id') or info.get('plugin_id') or ''
print(pid.strip())
PY
)"
    [ -n "$plugin_id" ] || {
        log "跳过 $(basename "$src"): 无插件 ID"
        return 0
    }
    case "$plugin_id" in
        *[!a-zA-Z0-9_.-]*|.|..) return 1 ;;
    esac
    local dest_name
    dest_name="$(printf '%s' "$plugin_id" | tr '.' '_')"
    local dest="$plugins_root/$dest_name"
    local seed=""
    if [ -d "$src/bin" ]; then
        seed="$plugins_root/.bundled/$dest_name"
        mkdir -p "$(dirname "$seed")"
        chown "$SERVICE_USER:$SERVICE_USER" "$(dirname "$seed")" 2>/dev/null || true
        # 已卸载的随包插件不自动重新安装
        if [ -f "$seed" ] && [ ! -d "$dest" ]; then
            return 0
        fi
        # 已安装且二进制与版本均最新时跳过；不覆盖更高版本
        if [ -d "$dest/bin" ] && ! bundled_bin_needs_sync "$src" "$dest"; then
            touch "$seed"
            return 0
        fi
    fi
    local staging
    staging="$(mktemp -d "$plugins_root/.bundled-sync-XXXXXX")"
    # 先完整复制到临时目录，再保留现网配置与数据后原子替换
    cp -a "$src"/. "$staging/"
    find "$staging" -type d -name '__pycache__' -prune -exec rm -rf {} +
    find "$staging" -type f -name '*.pyc' -delete
    if [ -d "$dest" ]; then
        if [ -f "$dest/config.toml" ]; then
            cp -a "$dest/config.toml" "$staging/config.toml"
        fi
        if [ -d "$dest/data" ]; then
            rm -rf "$staging/data"
            cp -a "$dest/data" "$staging/data"
        fi
        if [ -d "$dest/config_back" ]; then
            cp -a "$dest/config_back" "$staging/config_back"
        fi
    fi
    chown -R "$SERVICE_USER:$SERVICE_USER" "$staging"
    local previous=""
    if [ -d "$dest" ]; then
        previous="$(mktemp -d "$plugins_root/.bundled-previous-XXXXXX")"
        mv "$dest" "$previous/plugin"
    fi
    if ! mv "$staging" "$dest"; then
        if [ -n "$previous" ]; then
            mv "$previous/plugin" "$dest"
        fi
        rm -rf "$staging"
        return 1
    fi
    if [ -n "$previous" ]; then
        rm -rf "$previous"
    fi
    if [ -n "$seed" ]; then
        touch "$seed"
        chown "$SERVICE_USER:$SERVICE_USER" "$seed" 2>/dev/null || true
    fi
    log "已同步 $plugin_id -> $dest"
}

sync_dir() {
    local plugins_root="$1"
    mkdir -p "$plugins_root"
    chown "$SERVICE_USER:$SERVICE_USER" "$plugins_root" 2>/dev/null || true
    for src in "$BUNDLE"/*; do
        [ -d "$src" ] || continue
        sync_one "$src" "$plugins_root"
    done
}

sync_dir "$INSTANCE_ROOT/plugins"

if [ -d "$INSTANCE_ROOT/bots" ]; then
    for bot_dir in "$INSTANCE_ROOT/bots"/*; do
        [ -d "$bot_dir" ] || continue
        if [ -f "$bot_dir/config/bot_config.toml" ] || [ -d "$bot_dir/plugins" ]; then
            sync_dir "$bot_dir/plugins"
        fi
    done
fi
