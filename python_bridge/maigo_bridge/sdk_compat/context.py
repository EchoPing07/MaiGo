"""MaiBot SDK context for a bridge-managed plugin."""

from __future__ import annotations

import base64
import logging
import os
import uuid
from contextvars import ContextVar
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from maibot_sdk.capabilities.render import RenderCapability as SDKRenderCapability
from maibot_sdk.context import PluginContext as SDKPluginContext, PluginPaths as SDKPluginPaths, RpcCallFn


@dataclass(frozen=True)
class PluginPaths(SDKPluginPaths):
    source_dir: Path


@dataclass
class FileScope:
    plugin_id: str
    token: str


current_file_scope: ContextVar[FileScope | None] = ContextVar("maigo_bridge_file_scope", default=None)


class RuntimeCapability:
    def __init__(self, context: SDKPluginContext) -> None:
        self._context = context

    async def set_status_badges(self, **kwargs: Any) -> Any:
        return await self._context.call_capability("runtime.set_status_badges", **kwargs)


class RenderCapability(SDKRenderCapability):
    async def html2png(self, html: str, **options: Any) -> Any:
        return await self._ctx.call_capability("render.html2png", {"html": html, **options})


class PluginContext(SDKPluginContext):
    def __init__(
        self, plugin_id: str, paths: PluginPaths, rpc_call: RpcCallFn, config_data: dict[str, Any] | None = None,
    ) -> None:
        super().__init__(plugin_id, rpc_call=rpc_call, paths=paths)
        self.config_data = dict(config_data or {})
        self._logger = logging.getLogger(f"maigo_bridge.plugins.{plugin_id}")
        self.database = self.db
        self.render = RenderCapability(self)
        self.runtime = RuntimeCapability(self)

    async def call_capability(
        self, capability: str, timeout_ms: int | dict[str, Any] | None = None, **kwargs: Any,
    ) -> Any:
        if isinstance(timeout_ms, dict):
            kwargs = {**timeout_ms, **kwargs}
            timeout_ms = None
        result = await self.call_host_method(
            "cap.call", payload={"capability": capability, "args": kwargs}, timeout_ms=timeout_ms,
        )
        result = self._normalize_capability_result(capability, result, return_details=bool(kwargs.get("return_details")))
        if capability == "webui.claim_upload" and isinstance(result, dict) and result.get("content_base64"):
            return self.land_proxied_upload(result)
        return result

    def update_config(self, config_data: dict[str, Any]) -> None:
        self.config_data = dict(config_data or {})

    def land_proxied_upload(self, upload: dict[str, Any]) -> dict[str, Any]:
        """把远程 Bridge 返回的 content_base64 落到本地 data_dir/uploads。"""
        landed = dict(upload)
        encoded = landed.get("content_base64")
        if not encoded:
            return landed
        filename = str(landed.get("filename") or "").strip() or "upload.bin"
        safe_name = os.path.basename(filename) or "upload.bin"
        upload_dir = self.paths.data_dir / "uploads"
        upload_dir.mkdir(parents=True, exist_ok=True)
        target = upload_dir / f"{uuid.uuid4().hex}-{safe_name}"
        try:
            target.write_bytes(base64.b64decode(str(encoded)))
        except Exception:  # noqa: BLE001 - 非法字节代理不阻断插件
            return landed
        landed["path"] = str(target)
        landed["local_path"] = str(target)
        landed.pop("content_base64", None)
        return landed


def ensure_paths(data_dir: str | Path, runtime_dir: str | Path, source_dir: str | Path) -> PluginPaths:
    data_path = Path(data_dir)
    runtime_path = Path(runtime_dir)
    data_path.mkdir(parents=True, exist_ok=True)
    runtime_path.mkdir(parents=True, exist_ok=True)
    return PluginPaths(data_path.resolve(), runtime_path.resolve(), Path(source_dir).resolve())
