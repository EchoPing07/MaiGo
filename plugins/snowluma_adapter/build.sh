#!/bin/sh
set -eu

destination=${1:?需要提供插件产物目录}
goos=$(go env GOOS)
goarch=$(go env GOARCH)
binary=plugin
if [ "$goos" = windows ]; then
    binary=plugin.exe
fi
mkdir -p "$destination/bin/$goos-$goarch"
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$destination/bin/$goos-$goarch/$binary" ./plugins/snowluma_adapter
cp plugins/snowluma_adapter/_manifest.json plugins/snowluma_adapter/config.toml plugins/snowluma_adapter/README.md "$destination/"
mkdir -p "$destination/assets"
cp plugins/snowluma_adapter/assets/icon-v2.png "$destination/assets/"
