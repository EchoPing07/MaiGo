#!/usr/bin/env bash
# 服务器侧拉取：取 Release 里的发布包（走镜像加速），交给 deploy.sh 切换版本。
# 由 CI 触发（ci-trigger.sh）或手动执行。
# 用法：update.sh [--dry-run] [--force] [--expect-commit <sha>]
set -euo pipefail

ROOT="${MAIGO_ROOT:-/opt/maigo}"
REPO="${MAIGO_REPO:-huntersxy/MaiGo}"
# 国内直连 GitHub 资产常被中断，按顺序回退；内容用 API 给出的 sha256 校验
MIRRORS="${MAIGO_GH_MIRRORS:-https://gh-proxy.com/ https://ghfast.top/ }"
DRY_RUN=0
FORCE=0
EXPECT_COMMIT=""
while [ $# -gt 0 ]; do
    case "$1" in
        --dry-run) DRY_RUN=1; shift ;;
        --force) FORCE=1; shift ;;
        --expect-commit) EXPECT_COMMIT="${2:-}"; shift 2 ;;
        *) echo "未知参数: $1" >&2; exit 2 ;;
    esac
done

log() { printf '[update] %s\n' "$*"; }
die() { printf '[update] 错误: %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "需要 root 运行"
command -v python3 >/dev/null || die "需要 python3 解析 Release JSON"

case "$(uname -m)" in
    x86_64|amd64) ARCH_SUFFIX="linux-amd64" ;;
    aarch64|arm64) ARCH_SUFFIX="linux-arm64" ;;
    *) die "不支持的系统架构: $(uname -m)" ;;
esac

api_base="https://api.github.com/repos/${REPO}"
body="$(mktemp)"
trap 'rm -f "$body"' EXIT

fetch_release() {
    code="$(curl -sS --max-time 30 -o "$body" -w '%{http_code}' "$1" || echo 000)"
}

# 滚动通道每次构建是独立的 rolling-<短提交>；MAIGO_RELEASE=latest 跟正式版本。
# CI 触发时直接按提交定位，手动运行时取列表里最新的 rolling-*。
CHANNEL="${MAIGO_RELEASE:-}"
if [ -z "$CHANNEL" ] && [ -n "$EXPECT_COMMIT" ]; then
    CHANNEL="rolling-${EXPECT_COMMIT:0:7}"
fi
if [ -z "$CHANNEL" ]; then
    fetch_release "${api_base}/releases?per_page=30"
    [ "$code" = 200 ] || die "获取 Release 列表失败（HTTP ${code}）"
    CHANNEL="$(python3 - "$body" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as handle:
    releases = json.load(handle)
print(next((r.get("tag_name") for r in releases
            if (r.get("tag_name") or "").startswith("rolling-")), "rolling"))
PY
)" || die "解析 Release 列表失败"
    log "选择滚动通道：${CHANNEL}"
fi

fetch_tag() {
    case "$CHANNEL" in
        latest) fetch_release "${api_base}/releases/latest" ;;
        *)      fetch_release "${api_base}/releases/tags/${CHANNEL}" ;;
    esac
}

fetch_tag
case "$code" in
    200) ;;
    404)
        case "$CHANNEL" in
            rolling-*)
                log "${CHANNEL} 不存在，回退 rolling"
                CHANNEL="rolling"
                fetch_tag
                case "$code" in
                    200) ;;
                    404) log "仓库还没有 ${CHANNEL} Release，跳过"; exit 0 ;;
                    *) die "获取 Release 失败（HTTP ${code}）：${CHANNEL}" ;;
                esac
                ;;
            *) log "仓库还没有 ${CHANNEL} Release，跳过"; exit 0 ;;
        esac
        ;;
    *) die "获取 Release 失败（HTTP ${code}）：${CHANNEL}" ;;
esac

# 输出：tag / 资产名 / 资产地址 / 大小 / sha256 / Release 记录的提交
parsed="$(python3 - "$body" "$ARCH_SUFFIX" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as handle:
    release = json.load(handle)
arch_suffix = sys.argv[2]
tag = release.get("tag_name") or ""
asset = next(
    (a for a in release.get("assets", [])
     if a.get("name", "").endswith(f"-{arch_suffix}.tar.gz")),
    None,
)
if not tag:
    sys.exit("tag_name 缺失")
if asset is None:
    sys.exit(f"{tag} 中没有 {arch_suffix} 发布包")
digest = (asset.get("digest") or "").removeprefix("sha256:")
commit = ""
for line in (release.get("body") or "").splitlines():
    if line.startswith("commit: "):
        commit = line.split(":", 1)[1].strip()
        break
print(tag)
print(asset["name"])
print(asset["browser_download_url"])
print(asset.get("size") or 0)
print(digest)
print(commit)
PY
)" || die "解析 Release 失败"

tag="$(printf '%s\n' "$parsed" | sed -n 1p)"
asset_name="$(printf '%s\n' "$parsed" | sed -n 2p)"
asset_url="$(printf '%s\n' "$parsed" | sed -n 3p)"
expected_size="$(printf '%s\n' "$parsed" | sed -n 4p)"
expected_sha="$(printf '%s\n' "$parsed" | sed -n 5p)"
release_commit="$(printf '%s\n' "$parsed" | sed -n 6p)"

# CI 触发的这次构建必须已经在 Release 里，否则等下一轮，避免部署到旧包
if [ -n "$EXPECT_COMMIT" ]; then
    case "$release_commit" in
        "$EXPECT_COMMIT"*) ;;
        *)
            log "Release 里是 ${release_commit:-未知提交}，还没轮到 ${EXPECT_COMMIT:0:7}，不部署"
            exit 0
            ;;
    esac
fi

active="$(basename "$(readlink -f "$ROOT/current" 2>/dev/null || echo "")")"
active_sha="$(cat "$ROOT/current/.package.sha256" 2>/dev/null || true)"
if [ -n "$expected_sha" ] && [ "$active_sha" = "$expected_sha" ] && [ "$FORCE" -eq 0 ]; then
    log "线上已是最新内容（${active}），跳过"
    exit 0
fi

if [ "$DRY_RUN" -eq 1 ]; then
    log "可更新：${active:-无} -> ${tag}（${asset_name}）"
    exit 0
fi

mkdir -p "$ROOT/incoming"
package="$ROOT/incoming/$asset_name"
local_size="$(stat -c %s "$package" 2>/dev/null || echo 0)"
sha_of() { sha256sum "$1" | cut -d' ' -f1; }

# 滚动通道文件名固定：本地残留可能是旧构建，尺寸或校验不符都要重下
skip_download=0
if [ "$local_size" -gt 0 ] && [ "$expected_size" -gt 0 ]; then
    if [ "$local_size" -gt "$expected_size" ]; then
        rm -f "$package"
    elif [ "$local_size" -eq "$expected_size" ]; then
        if [ -z "$expected_sha" ] || [ "$(sha_of "$package")" = "$expected_sha" ]; then
            log "复用本地已下载的 ${asset_name}"
            skip_download=1
        else
            rm -f "$package"
        fi
    fi
fi

download() {
    local url="$1" code
    log "下载 ${tag}：${url}"
    # 416 表示本地已续传到底，交给校验判断
    code="$(curl -sSL --retry 2 --retry-delay 2 --retry-all-errors -C - \
        --max-time 900 -o "$package" -w '%{http_code}' "$url")" || code="000"
    case "$code" in
        200|206|416) return 0 ;;
        *) log "HTTP ${code}"; return 1 ;;
    esac
}

ok=$skip_download
if [ "$ok" -eq 0 ]; then
    for prefix in $MIRRORS; do
        if download "${prefix}${asset_url}"; then
            if [ -z "$expected_sha" ] || [ "$(sha_of "$package")" = "$expected_sha" ]; then
                ok=1
                break
            fi
            log "校验不符（可能是旧构建残留），删除后重试"
            rm -f "$package"
        else
            log "下载失败，换下一个源"
        fi
    done
fi
[ "$ok" -eq 1 ] || die "所有下载源均失败"

if [ -n "$expected_sha" ]; then
    log "sha256 校验通过（${expected_sha:0:12}…）"
else
    log "Release API 未提供 digest，跳过校验"
fi
# 写成 sha256sum -c 可校验的格式，deploy.sh 会再校验一次
printf '%s  %s\n' "$(sha_of "$package")" "$asset_name" > "$package.sha256"

"$ROOT/deploy/deploy.sh" "$package"
