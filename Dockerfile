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
RUN pip install --no-cache-dir --no-deps --index-url "$PIP_INDEX_URL" --target /out maibot-dashboard==1.10.8

# 插件 Runner 复用 MaiBot 原版 Python 实现，只装 runner 真正需要的依赖
# （maibot wheel 提供 src.plugin_runtime.runner，--no-deps 避免拉入 faiss/playwright 等）
# 必须与运行镜像同发行版同 Python 版本：pydantic_core/msgpack 是编译扩展
FROM --platform=$TARGETPLATFORM alpine:3.23 AS plugin-runtime
ARG APK_MIRROR
ARG PIP_INDEX_URL
RUN if [ "$APK_MIRROR" != "dl-cdn.alpinelinux.org" ]; then \
        sed -i "s#dl-cdn.alpinelinux.org#${APK_MIRROR}#g" /etc/apk/repositories; \
    fi && \
    apk add --no-cache python3 py3-pip && \
    python3 -m venv /runner && \
    /runner/bin/pip install --no-cache-dir --no-input --no-deps --index-url "$PIP_INDEX_URL" "maibot==1.4.8" && \
    /runner/bin/pip install --no-cache-dir --no-input --index-url "$PIP_INDEX_URL" \
        pydantic tomlkit structlog packaging msgpack maibot-plugin-sdk \
        "aiohttp>=3.14.3,<4" "httpx>=0.28,<1" "socksio>=1,<2" "pillow>=12.3" "qrcode>=8.2" \
        "cryptography>=50.0.0" "imageio-ffmpeg>=0.6,<1" "rlottie-python>=1.3.7,<2" \
        "pycryptodome>=3.20,<4" "jieba>=0.42.1" "pypinyin>=0.54.0"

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
RUN CGO_ENABLED=1 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -tags=rlottie -trimpath -ldflags="-s -w -X MaiGo/internal/common/version.Build=${VERSION}" -o /out/maigo .

FROM alpine:3.23
ARG APK_MIRROR
ENV TZ=Asia/Shanghai
# 数据库是 SQLite（对齐 MaiBot src/common/database/database.py:33），
# 库文件在 /app/data/MaiBot.db，随 data 卷一起备份，无需 postgresql 客户端
# git 供插件市场下载/更新插件使用
RUN if [ "$APK_MIRROR" != "dl-cdn.alpinelinux.org" ]; then \
        sed -i "s#dl-cdn.alpinelinux.org#${APK_MIRROR}#g" /etc/apk/repositories; \
    fi && \
    apk add --no-cache ca-certificates su-exec tzdata wget python3 git chromium font-noto-cjk && \
    addgroup -S maibot && adduser -S -G maibot maibot
WORKDIR /app
COPY --chown=maibot:maibot --from=build /out/maigo /app/maigo
COPY --from=build /usr/local/share/licenses/rlottie /usr/share/licenses/rlottie
COPY internal/services/html_render/playwright/LICENSE internal/services/html_render/playwright/NOTICE /usr/share/licenses/maigo/playwright/
COPY plugins/built_in/chinese_typo/*.LICENSE plugins/built_in/chinese_typo/*.NOTICE /usr/share/licenses/maigo/chinese_typo/
COPY --chown=maibot:maibot --from=dashboard /out/maibot_dashboard/dist /app/dashboard/dist
# Python Runner 独立 venv；MAIBOT_PLUGIN_SPAWN=1 时直接用它拉起原版 runner_main
COPY --chown=maibot:maibot --from=plugin-runtime /runner /app/plugin-runtime
# 只读根目录下 Runner venv 需要可写才能装插件依赖：镜像内留一份种子，
# 由 entrypoint 在命名卷首次挂载时拷进去
RUN cp -a /app/plugin-runtime /opt/plugin-runtime
COPY --chown=maibot:maibot internal/desktop_pet/presets /app/desktop_pet/presets
COPY --chmod=755 docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
# config/data/logs/plugins 与 media/stickers 一样预建并改属主，供命名卷首次挂载时继承
# temp 是 Runner 的非持久运行时目录（Python build_plugin_paths 写 temp/plugins）
RUN mkdir -p /app/config /app/data /app/logs /app/plugins /app/stickers /app/media /app/temp && chown -R maibot:maibot /app
EXPOSE 7468
ENV MAIBOT_DASHBOARD_DIR=/app/dashboard/dist
ENV MAIBOT_PLUGIN_PYTHON=/app/plugin-runtime/bin/python
ENV PIP_NO_CACHE_DIR=1
ENV PIP_DISABLE_PIP_VERSION_CHECK=1
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["/app/maigo", "run"]
