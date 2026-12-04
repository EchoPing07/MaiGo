# syntax=docker/dockerfile:1

# 国内构建可用 --build-arg 覆盖：APK_MIRROR / PIP_INDEX_URL / GOPROXY / GOSUMDB
ARG APK_MIRROR=dl-cdn.alpinelinux.org
ARG PIP_INDEX_URL=https://pypi.org/simple
ARG GOPROXY=https://proxy.golang.org,direct
ARG GOSUMDB=sum.golang.org

# 原版 Dashboard 以 PyPI 包发布；构建期取静态 dist，运行镜像不需要 Python
FROM --platform=$BUILDPLATFORM python:3.13-alpine AS dashboard
ARG APK_MIRROR
ARG PIP_INDEX_URL
RUN if [ "$APK_MIRROR" != "dl-cdn.alpinelinux.org" ]; then \
        sed -i "s#dl-cdn.alpinelinux.org#${APK_MIRROR}#g" /etc/apk/repositories; \
    fi
RUN pip install --no-cache-dir --no-deps --index-url "$PIP_INDEX_URL" --target /out maibot-dashboard==1.10.9

# go-webp 依赖 libwebp，cgo 必须按目标架构构建
FROM --platform=$TARGETPLATFORM golang:1.26.5-alpine AS build
ARG APK_MIRROR
ARG GOPROXY
ARG GOSUMDB
ENV GOPROXY=$GOPROXY GOSUMDB=$GOSUMDB
RUN if [ "$APK_MIRROR" != "dl-cdn.alpinelinux.org" ]; then \
        sed -i "s#dl-cdn.alpinelinux.org#${APK_MIRROR}#g" /etc/apk/repositories; \
    fi && \
    apk add --no-cache build-base libwebp-dev libwebp-static curl meson ninja
COPY deploy/build-rlottie.sh /tmp/build-rlottie.sh
RUN sh /tmp/build-rlottie.sh
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
# 整份静态链接，产物不依赖任何系统动态库；sharpyuv 的 gamma 转换需要 libm
ENV CGO_LDFLAGS="-static -lwebp -lsharpyuv -lm"
RUN CGO_ENABLED=1 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -tags="rlottie sqlite_fts5 sqlite_stat4 sqlite_math_functions sqlite_dbstat" -trimpath -ldflags="-s -w -X MaiGo/internal/common/version.Build=${VERSION}" -o /out/maigo .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH sh plugins/snowluma_adapter/build.sh /out/bundled-plugins/maibot-team_snowluma-adapter

FROM alpine:3.23
ARG APK_MIRROR
ENV TZ=Asia/Shanghai
# 数据库是 SQLite（对齐 MaiBot src/common/database/database.py:33），
# 库文件在 /app/data/MaiBot.db，随 data 卷一起备份，无需 postgresql 客户端
# git 供插件市场下载/更新插件使用；python3 供可选桌宠脚本。
# Python 插件由独立 python_bridge 运行：托管模式需挂载 python_bridge/ 并安装 uv，远程模式由外部容器拨号接入。
RUN if [ "$APK_MIRROR" != "dl-cdn.alpinelinux.org" ]; then \
        sed -i "s#dl-cdn.alpinelinux.org#${APK_MIRROR}#g" /etc/apk/repositories; \
    fi && \
    apk add --no-cache ca-certificates su-exec tzdata wget python3 git chromium font-noto-cjk && \
    addgroup -S maibot && adduser -S -G maibot maibot
WORKDIR /app
COPY --chown=maibot:maibot --from=build /out/maigo /app/maigo
COPY --from=build /out/bundled-plugins /app/bundled-plugins
COPY deploy/host/sync_bundled_plugins.sh /usr/local/lib/maigo/sync_bundled_plugins.sh
COPY --from=build /usr/local/share/licenses/rlottie /usr/share/licenses/rlottie
COPY internal/services/html_render/playwright/LICENSE internal/services/html_render/playwright/NOTICE /usr/share/licenses/maigo/playwright/
COPY plugins/built_in/chinese_typo/*.LICENSE plugins/built_in/chinese_typo/*.NOTICE /usr/share/licenses/maigo/chinese_typo/
COPY --chown=maibot:maibot --from=dashboard /out/maibot_dashboard/dist /app/dashboard/dist
COPY --chown=maibot:maibot internal/desktop_pet/presets /app/desktop_pet/presets
COPY --chmod=755 docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
# config/data/logs/plugins 与 media/stickers 一样预建并改属主，供命名卷首次挂载时继承
RUN mkdir -p /app/config /app/data /app/logs /app/plugins /app/stickers /app/media /app/temp && chown -R maibot:maibot /app
EXPOSE 7468
ENV MAIBOT_DASHBOARD_DIR=/app/dashboard/dist
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["/app/maigo", "run"]
