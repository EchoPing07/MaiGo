"""python_bridge 集成测试插件：覆盖工具、命令、事件、Hook、API 与异步任务。"""

from __future__ import annotations

import asyncio
import os
from typing import Any

from maibot_sdk import API, Command, EventHandler, HookHandler, MaiBotPlugin, Tool
from maibot_sdk.types import EventType, ToolParameterInfo, ToolParamType

from .config_model import SampleConfig


class SamplePlugin(MaiBotPlugin):
    config_model = SampleConfig

    def __init__(self) -> None:
        super().__init__()
        self.loads = 0
        self.unloads = 0
        self.generation = 0
        self.ticks = 0
        self.hook_calls = 0
        self._task: asyncio.Task[Any] | None = None

    async def on_load(self) -> None:
        self.loads += 1
        self._start_task()

    async def on_unload(self) -> None:
        self.unloads += 1
        await self._stop_task()

    async def on_config_update(self, scope: str, config_data: dict[str, Any], version: str) -> None:
        del scope, config_data, version
        self.generation += 1
        await self._stop_task()
        self._start_task()

    def _start_task(self) -> None:
        if self._task is None or self._task.done():
            self._task = asyncio.create_task(self._loop(), name="sample.ticker")

    async def _stop_task(self) -> None:
        task = self._task
        self._task = None
        if task is not None and not task.done():
            task.cancel()
            try:
                await task
            except asyncio.CancelledError:
                pass

    async def _loop(self) -> None:
        while True:
            await asyncio.sleep(0.01)
            self.ticks += 1

    @Tool(
        "sample_echo",
        description="Echo text with a large integer",
        parameters=[ToolParameterInfo(name="text", param_type=ToolParamType.STRING, description="text", required=True)],
    )
    async def sample_echo(self, text: str = "", **kwargs: Any) -> dict[str, Any]:
        del kwargs
        return {"name": "sample_echo", "content": text, "big": 9007199254740993}

    @Tool("sample_state", description="Report plugin lifecycle state")
    async def sample_state(self, **kwargs: Any) -> dict[str, Any]:
        del kwargs
        return {
            "loads": self.loads,
            "unloads": self.unloads,
            "generation": self.generation,
            "ticks": self.ticks,
            "task_alive": bool(self._task and not self._task.done()),
        }

    @Tool(
        "sample_capabilities",
        description="Exercise host capabilities",
        parameters=[ToolParameterInfo(name="stream_id", param_type=ToolParamType.STRING, required=True)],
    )
    async def sample_capabilities(self, stream_id: str = "", **kwargs: Any) -> dict[str, Any]:
        del kwargs
        text_ok = await self.ctx.send.text("hello", stream_id)
        rendered = await self.ctx.render.html2png("<html><body>hi</body></html>")
        generated = await self.ctx.llm.generate("say hi")
        image = rendered.get("image_base64", "") if isinstance(rendered, dict) else ""
        return {"text_ok": text_ok, "image_base64_len": len(image), "llm": generated}

    @Tool(
        "sample_claim_upload",
        description="Claim an uploaded file and land it locally",
        parameters=[ToolParameterInfo(name="upload_id", param_type=ToolParamType.STRING, required=True)],
    )
    async def sample_claim_upload(self, upload_id: str = "", **kwargs: Any) -> dict[str, Any]:
        del kwargs
        upload = await self.ctx.webui.claim_upload(upload_id)
        if not isinstance(upload, dict):
            return {"path": "", "size": 0}
        path = str(upload.get("local_path") or upload.get("path") or "")
        size = os.path.getsize(path) if path and os.path.isfile(path) else 0
        return {"path": path, "size": size, "filename": upload.get("filename", "")}

    @Command("sample_ping", description="Ping", pattern=r"^/ping$")
    async def sample_ping(self, stream_id: str = "", **kwargs: Any) -> tuple[bool, str, int]:
        del stream_id, kwargs
        return True, "pong", 1

    @EventHandler("sample_event", description="Observe message", event_type=EventType.ON_MESSAGE)
    async def sample_event(self, message: Any = None, stream_id: str = "", **kwargs: Any) -> tuple[Any, ...]:
        del kwargs
        return True, True, None, {"seen": stream_id, "message": message}, None

    @HookHandler("sample_hook", hook="chat.receive.before_process")
    async def sample_hook(self, **kwargs: Any) -> dict[str, Any]:
        del kwargs
        self.hook_calls += 1
        return {"success": True, "action": "continue"}

    @API("sample_api", description="Sample API", version="1")
    async def sample_api(self, **kwargs: Any) -> dict[str, Any]:
        del kwargs
        return {"count": self.config.sample.count, "enabled": self.config.plugin.enabled}


def create_plugin() -> SamplePlugin:
    return SamplePlugin()
