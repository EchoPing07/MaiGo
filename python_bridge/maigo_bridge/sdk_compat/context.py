"""每个插件独立的 PluginContext；能力调用透传为 Bridge `cap.call`。"""

from __future__ import annotations

import base64
import logging
import os
import uuid
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Awaitable, Callable, Protocol


class CapabilityCaller(Protocol):
    async def cap_call(self, capability: str, args: dict[str, Any]) -> Any:
        """调用 Host 能力，返回 cap.call 响应中的 result。"""


@dataclass(slots=True)
class PluginPaths:
    data_dir: str
    runtime_dir: str
    source_dir: str


def _read_bytes(value: Any) -> bytes | None:
    if isinstance(value, (bytes, bytearray, memoryview)):
        return bytes(value)
    if isinstance(value, str):
        path = Path(value)
        if path.is_file():
            return path.read_bytes()
    return None


class SendProxy:
    def __init__(self, context: "PluginContext") -> None:
        self._ctx = context

    async def _send(self, capability: str, args: dict[str, Any]) -> bool:
        result = await self._ctx.call_capability(capability, args)
        if isinstance(result, dict):
            return bool(result.get("success", True))
        return bool(result)

    async def text(self, text: str, stream_id: str, **options: Any) -> bool:
        return await self._send("send.text", {"text": text, "stream_id": stream_id, **options})

    async def image(self, image: Any, stream_id: str, **options: Any) -> bool:
        raw = _read_bytes(image)
        if raw is not None:
            encoded = base64.b64encode(raw).decode("ascii")
        else:
            encoded = str(image or "")
        return await self._send("send.image", {"image_base64": encoded, "stream_id": stream_id, **options})

    async def hybrid(self, segments: Any, stream_id: str, **options: Any) -> bool:
        return await self._send("send.hybrid", {"segments": segments, "stream_id": stream_id, **options})

    async def forward(self, messages: Any, stream_id: str, **options: Any) -> bool:
        return await self._send("send.forward", {"messages": messages, "stream_id": stream_id, **options})

    async def emoji(self, emoji_base64: str, stream_id: str, **options: Any) -> bool:
        return await self._send("send.emoji", {"emoji_base64": emoji_base64, "stream_id": stream_id, **options})

    async def voice(self, audio: Any, stream_id: str, **options: Any) -> bool:
        raw = _read_bytes(audio)
        encoded = base64.b64encode(raw).decode("ascii") if raw is not None else str(audio or "")
        return await self._send("send.voice", {"audio_base64": encoded, "stream_id": stream_id, **options})

    async def record(self, audio: Any, stream_id: str, **options: Any) -> bool:
        raw = _read_bytes(audio)
        encoded = base64.b64encode(raw).decode("ascii") if raw is not None else str(audio or "")
        return await self._send("send.record", {"audio_base64": encoded, "stream_id": stream_id, **options})

    async def video(self, video: Any, stream_id: str, **options: Any) -> bool:
        return await self._send("send.video", {"video": video, "stream_id": stream_id, **options})

    async def file(self, file: Any, stream_id: str, **options: Any) -> bool:
        return await self._send("send.file", {"file": file, "stream_id": stream_id, **options})

    async def command(self, command: str, stream_id: str, **options: Any) -> bool:
        return await self._send("send.command", {"command": command, "stream_id": stream_id, **options})

    async def custom(self, message_type: str, content: Any, stream_id: str, **options: Any) -> bool:
        return await self._send(
            "send.custom",
            {"message_type": message_type, "content": content, "stream_id": stream_id, **options},
        )


class RenderProxy:
    def __init__(self, context: "PluginContext") -> None:
        self._ctx = context

    async def html2png(self, html: str, **options: Any) -> dict[str, Any] | None:
        result = await self._ctx.call_capability("render.html2png", {"html": html, **options})
        return _unwrap_render(result)


def _unwrap_render(result: Any) -> dict[str, Any] | None:
    if not isinstance(result, dict):
        return None
    if "image_base64" in result:
        return result
    nested = result.get("result")
    if isinstance(nested, dict):
        return nested
    return result


class LLMProxy:
    def __init__(self, context: "PluginContext") -> None:
        self._ctx = context

    async def generate(self, prompt: Any, **options: Any) -> Any:
        return await self._ctx.call_capability("llm.generate", {"prompt": prompt, **options})


class WebUIProxy:
    def __init__(self, context: "PluginContext") -> None:
        self._ctx = context

    async def claim_upload(self, upload_id: str) -> dict[str, Any] | None:
        result = await self._ctx.call_capability("webui.claim_upload", {"upload_id": upload_id})
        if not isinstance(result, dict):
            return None
        upload = result.get("upload") if isinstance(result.get("upload"), dict) else result
        return self._ctx.land_proxied_upload(upload)


class ConfigProxy:
    def __init__(self, context: "PluginContext") -> None:
        self._ctx = context

    def get(self, key: str, default: Any = None) -> Any:
        current: Any = self._ctx.config_data
        for part in str(key).split("."):
            if not isinstance(current, dict) or part not in current:
                return default
            current = current[part]
        return current

    def get_all(self) -> dict[str, Any]:
        return dict(self._ctx.config_data)


class CapabilityDomain:
    def __init__(self, context: "PluginContext", domain: str) -> None:
        self._ctx = context
        self._domain = domain

    def __getattr__(self, name: str) -> Callable[..., Awaitable[Any]]:
        if name.startswith("_"):
            raise AttributeError(name)
        capability = f"{self._domain}.{name}"

        async def invoke(**kwargs: Any) -> Any:
            return await self._ctx.call_capability(capability, kwargs)

        return invoke


class APIProxy(CapabilityDomain):
    async def call(self, api_name: str, *, version: str = "", **kwargs: Any) -> Any:
        result = await self._ctx.call_capability("api.call", {"api_name": api_name, "version": version, "args": kwargs})
        if isinstance(result, dict) and "success" in result and "result" in result:
            return result["result"]
        return result


class PluginContext:
    def __init__(
        self,
        plugin_id: str,
        paths: PluginPaths,
        caller: CapabilityCaller,
        config_data: dict[str, Any] | None = None,
    ) -> None:
        self.plugin_id = plugin_id
        self.paths = paths
        self.config_data = dict(config_data or {})
        self._caller = caller
        self.logger = logging.getLogger(f"maigo_bridge.plugins.{plugin_id}")
        self.send = SendProxy(self)
        self.render = RenderProxy(self)
        self.llm = LLMProxy(self)
        self.webui = WebUIProxy(self)
        self.config = ConfigProxy(self)
        self.database = CapabilityDomain(self, "database")
        self.chat = CapabilityDomain(self, "chat")
        self.message = CapabilityDomain(self, "message")
        self.maisaka = CapabilityDomain(self, "maisaka")
        self.person = CapabilityDomain(self, "person")
        self.emoji = CapabilityDomain(self, "emoji")
        self.files = CapabilityDomain(self, "files")
        self.api = APIProxy(self, "api")
        self.runtime = CapabilityDomain(self, "runtime")
        self.knowledge = CapabilityDomain(self, "knowledge")
        self.web = CapabilityDomain(self, "web")

    async def call_capability(self, capability: str, args: dict[str, Any] | None = None, **kwargs: Any) -> Any:
        payload = dict(args or {})
        payload.update(kwargs)
        return await self._caller.cap_call(capability, payload)

    def update_config(self, config_data: dict[str, Any]) -> None:
        self.config_data = dict(config_data or {})

    def land_proxied_upload(self, upload: dict[str, Any]) -> dict[str, Any]:
        """把远程 Bridge 返回的 `content_base64` 落到本地 data_dir/uploads。"""
        landed = dict(upload)
        encoded = landed.get("content_base64")
        if not encoded:
            return landed
        filename = str(landed.get("filename") or "").strip() or "upload.bin"
        safe_name = os.path.basename(filename) or "upload.bin"
        upload_dir = Path(self.paths.data_dir) / "uploads"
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
    return PluginPaths(
        data_dir=str(data_path.resolve()),
        runtime_dir=str(runtime_path.resolve()),
        source_dir=str(Path(source_dir).resolve()),
    )
