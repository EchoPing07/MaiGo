# python_bridge

MaiGo 的独立 Python 插件运行时。它以 gRPC 双向流主动拨号到 MaiGo 主核，在同一进程内承载遵循 `maibot-plugin-sdk 2.23.0` 契约的 Python 插件。

## 运行模式

- `managed`：由主核按需拉起。主核仅在有启用中的 Python 插件时注入 `MAIGO_GRPC_BRIDGE_TARGET`、`MAIGO_GRPC_BRIDGE_TOKEN` 与 `MAIGO_BRIDGE_MODE=managed` 后启动本进程。
- `remote`：独立部署或远程容器主动连接主核。连接断开后按指数退避重连，并按已启用插件重新注册。

## 命令行

```sh
uv run maigo-bridge \
  --target 127.0.0.1:7469 \
  --token <secret> \
  --mode remote \
  --plugin-dirs /app/plugins \
  --data-dir /data/plugins
```

所有参数都有对应的 `MAIGO_GRPC_BRIDGE_*` / `MAIBOT_PLUGIN_DIRS` / `MAIGO_BRIDGE_*` 环境变量，CLI 优先。

## 本地开发

```sh
cd python_bridge
uv sync
uv run python scripts/gen_pb.py   # 重新生成 pb（proto 变更时）
uv run pytest
```

`maigo_bridge/pb/` 由 `proto/maigo_plugin/v1/bridge.proto` 生成，不得手改 Wire 字段号。

## 目录

- `maigo_bridge/client.py`：gRPC 双向流客户端，多路复用、心跳、断线重连与取消。
- `maigo_bridge/manager.py`：插件发现、依赖排序、注册、激活、热更新与生命周期。
- `maigo_bridge/sdk_compat/`：`maibot_sdk` 兼容层（装饰器、配置模型、上下文、加载器）。
- `maigo_bridge/manifest.py`：`_manifest.json` 读取与依赖提取。
- `maigo_bridge/env_manager.py`：基于 `uv pip` 的插件依赖安装。
- `maigo_bridge/log_bridge.py`：`logging.Handler` → 批量 `LogBatchEvent`。
