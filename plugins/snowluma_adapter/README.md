# OneBot 适配器

插件 ID 为 `maibot-team.snowluma-adapter`，网关为 `snowluma_gateway`。通过 Go SDK 与 MaiGo 宿主通信，支持 OneBot v11、SnowLuma 和 NapCat，保留默认配置、连接组件和 `adapter.napcat.*` API。协议来源为 [MaiBot SnowLuma Adapter](https://github.com/Mai-with-u/MaiBot-SnowLuma-Adapter)。

发行资产 `maigo-onebot-<插件版本>-linux-amd64.zip` 可通过支持独立 OneBot 插件的 MaiGo WebUI 安装。上传不同版本的 Go 插件 ZIP 会保留配置和数据，激活失败时恢复原包。处理中的消息先排空，适配器更新时会重新建立 WebSocket 连接。新安装后在适配器管理中填写连接参数并启用。

使用与 MaiGo 相同的 Go 和平台构建依赖，在仓库根目录运行：

```sh
sh plugins/snowluma_adapter/build.sh /tmp/maigo-onebot
```

把生成目录整体打包为 ZIP，包内应包含 `_manifest.json` 和当前系统及架构的 `bin/<GOOS>-<GOARCH>/plugin`。Windows 产物使用 `plugin.exe`。
