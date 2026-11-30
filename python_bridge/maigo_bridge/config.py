"""Bridge 启动配置：CLI 与 MAIGO_GRPC_BRIDGE_* / MAIBOT_PLUGIN_DIRS 环境变量。"""

from __future__ import annotations

import argparse
import os
from dataclasses import dataclass, field
from pathlib import Path

SDK_CONTRACT_VERSION = "2.23.0"


class ConfigError(ValueError):
    """配置不足以启动 Bridge。"""


def _env(*names: str) -> str:
    for name in names:
        value = os.environ.get(name)
        if value is not None and value.strip():
            return value.strip()
    return ""


def _split_dirs(raw: str) -> list[Path]:
    if not raw:
        return []
    return [Path(part).expanduser() for part in raw.split(os.pathsep) if part.strip()]


def _as_bool(raw: str, default: bool) -> bool:
    text = (raw or "").strip().lower()
    if not text:
        return default
    return text in {"1", "true", "yes", "on"}


@dataclass(slots=True)
class BridgeConfig:
    target: str
    token: str
    mode: str = "managed"
    plugin_dirs: list[Path] = field(default_factory=list)
    data_dir: Path | None = None
    instance_dir: Path | None = None
    tls_ca: str | None = None
    tls_cert: str | None = None
    tls_key: str | None = None
    supports_file_proxy: bool = False
    heartbeat_interval: float = 15.0
    request_timeout: float = 30.0
    install_dependencies: bool = True
    log_level: str = "INFO"
    sdk_version: str = SDK_CONTRACT_VERSION

    def resolved_data_dir(self) -> Path:
        if self.data_dir is not None:
            return self.data_dir
        if self.instance_dir is not None:
            return self.instance_dir / "data" / "plugins"
        return Path.cwd() / "data" / "plugins"

    def resolved_plugin_dirs(self) -> list[Path]:
        dirs = [path for path in self.plugin_dirs if str(path).strip()]
        if not dirs and self.instance_dir is not None:
            dirs = [self.instance_dir / "plugins"]
        resolved: list[Path] = []
        seen: set[str] = set()
        for path in dirs:
            key = str(path.resolve()) if path.exists() else str(path)
            if key in seen:
                continue
            seen.add(key)
            resolved.append(path)
        return resolved


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="maigo-bridge", description="MaiGo Python 插件 gRPC Bridge")
    parser.add_argument("--target", help="主核 gRPC 地址：host:port 或 unix:///path")
    parser.add_argument("--token", help="Bearer 会话令牌")
    parser.add_argument("--mode", choices=["managed", "remote"], help="运行模式")
    parser.add_argument("--plugin-dirs", action="append", default=None, help="插件扫描根目录，可多次指定或使用路径分隔符")
    parser.add_argument("--data-dir", help="插件持久化数据根目录")
    parser.add_argument("--instance-dir", help="MaiGo 实例根目录")
    parser.add_argument("--tls-ca", help="校验主核证书的 CA 文件")
    parser.add_argument("--tls-cert", help="客户端证书文件")
    parser.add_argument("--tls-key", help="客户端私钥文件")
    parser.add_argument("--supports-file-proxy", action="store_true", default=None, help="声明可接收文件字节代理")
    parser.add_argument("--no-dependency-install", action="store_true", help="跳过第三方依赖安装")
    parser.add_argument("--log-level", help="日志级别，默认 INFO")
    return parser


def load_config(argv: list[str] | None = None) -> BridgeConfig:
    args = build_parser().parse_args(argv)
    mode = (args.mode or _env("MAIGO_BRIDGE_MODE", "MAIGO_GRPC_BRIDGE_MODE") or "managed").strip().lower()
    if mode not in {"managed", "remote"}:
        raise ConfigError(f"未知运行模式: {mode}")
    target = (args.target or _env("MAIGO_GRPC_BRIDGE_TARGET")).strip()
    if not target:
        raise ConfigError("缺少 MAIGO_GRPC_BRIDGE_TARGET / --target")
    token = (args.token or _env("MAIGO_GRPC_BRIDGE_TOKEN")).strip()
    if not token:
        raise ConfigError("缺少 MAIGO_GRPC_BRIDGE_TOKEN / --token")

    dirs: list[Path] = []
    if args.plugin_dirs:
        for value in args.plugin_dirs:
            dirs.extend(_split_dirs(value))
    else:
        dirs.extend(_split_dirs(_env("MAIBOT_PLUGIN_DIRS", "MAIGO_PLUGIN_DIRS")))

    instance_raw = (args.instance_dir or _env("MAIGO_INSTANCE_DIR", "MAIBOT_INSTANCE_DIR")).strip()
    instance_dir = Path(instance_raw).expanduser() if instance_raw else None

    data_raw = (args.data_dir or _env("MAIGO_BRIDGE_DATA_DIR")).strip()
    data_dir = Path(data_raw).expanduser() if data_raw else None

    if args.supports_file_proxy is None:
        supports_file_proxy = _as_bool(_env("MAIGO_GRPC_BRIDGE_SUPPORTS_FILE_PROXY"), default=mode == "remote")
    else:
        supports_file_proxy = args.supports_file_proxy

    heartbeat = float(_env("MAIGO_BRIDGE_HEARTBEAT_SECONDS") or 15)
    request_timeout = float(_env("MAIGO_BRIDGE_REQUEST_TIMEOUT_SECONDS") or 30)
    install_dependencies = not args.no_dependency_install and not _as_bool(
        _env("MAIGO_BRIDGE_SKIP_DEP_INSTALL"), False
    )

    return BridgeConfig(
        target=target,
        token=token,
        mode=mode,
        plugin_dirs=dirs,
        data_dir=data_dir,
        instance_dir=instance_dir,
        tls_ca=args.tls_ca or _env("MAIGO_GRPC_TLS_CA") or None,
        tls_cert=args.tls_cert or _env("MAIGO_GRPC_TLS_CERT") or None,
        tls_key=args.tls_key or _env("MAIGO_GRPC_TLS_KEY") or None,
        supports_file_proxy=supports_file_proxy,
        heartbeat_interval=max(heartbeat, 3.0),
        request_timeout=max(request_timeout, 5.0),
        install_dependencies=install_dependencies,
        log_level=(args.log_level or _env("MAIGO_BRIDGE_LOG_LEVEL") or "INFO").upper(),
    )
