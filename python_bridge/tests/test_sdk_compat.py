from __future__ import annotations

import asyncio
import base64
from pathlib import Path
from typing import Any

from maigo_bridge.sdk_compat import loader
from maigo_bridge.sdk_compat.context import PluginContext, ensure_paths

from conftest import FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID


class FakeCaller:
    def __init__(self, responses: dict[str, Any] | None = None) -> None:
        self.responses = responses or {}
        self.calls: list[tuple[str, dict[str, Any]]] = []

    async def cap_call(self, capability: str, args: dict[str, Any]) -> Any:
        self.calls.append((capability, args))
        return self.responses.get(capability)


def _context(tmp_path: Path, caller: FakeCaller) -> PluginContext:
    paths = ensure_paths(tmp_path / "data", tmp_path / "runtime", FIXTURE_PLUGIN)
    return PluginContext(FIXTURE_PLUGIN_ID, paths, caller, {"plugin": {"enabled": True}})


def test_decorators_build_component_declarations() -> None:
    plugin = loader.load_plugin(FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID)
    components, handlers, providers, _ = loader.inspect_plugin(plugin)
    by_name = {item["name"]: item for item in components}
    assert set(by_name) == {"sample_echo", "sample_state", "sample_capabilities", "sample_claim_upload", "sample_ping", "sample_event", "sample_hook", "sample_api"}
    assert by_name["sample_echo"]["component_type"] == "TOOL"
    assert by_name["sample_echo"]["metadata"]["parameters"][0]["name"] == "text"
    assert by_name["sample_ping"]["metadata"]["command_pattern"] == "^/ping$"
    assert by_name["sample_event"]["metadata"]["event_type"] == "on_message"
    assert by_name["sample_hook"]["metadata"]["hook"] == "chat.receive.before_process"
    assert by_name["sample_api"]["metadata"]["version"] == "1"
    assert handlers["sample_ping"][0] == "COMMAND"
    assert providers == []


async def test_claim_upload_lands_proxied_bytes(tmp_path: Path) -> None:
    payload = b"fake-png-bytes"
    caller = FakeCaller(
        {
            "webui.claim_upload": {
                "success": True,
                "upload": {
                    "path": "/remote/uploads/logo.png",
                    "filename": "logo.png",
                    "content_base64": base64.b64encode(payload).decode("ascii"),
                },
            }
        }
    )
    context = _context(tmp_path, caller)
    upload = await context.webui.claim_upload("token-1")
    assert upload is not None
    local = Path(upload["local_path"])
    assert local.is_file()
    assert local.read_bytes() == payload
    assert upload["filename"] == "logo.png"
    assert "content_base64" not in upload
    assert caller.calls[0][0] == "webui.claim_upload"


async def test_send_and_render_unwrap_capability_results(tmp_path: Path) -> None:
    caller = FakeCaller(
        {
            "send.text": {"success": True, "message_id": 1},
            "render.html2png": {"success": True, "result": {"image_base64": "abc", "mime_type": "image/png"}},
            "llm.generate": {"response": "hi"},
        }
    )
    context = _context(tmp_path, caller)
    assert await context.send.text("hello", "stream") is True
    rendered = await context.render.html2png("<html></html>")
    assert rendered is not None and rendered["image_base64"] == "abc"
    assert await context.llm.generate("prompt") == {"response": "hi"}


async def test_tasks_created_during_on_load_are_cancelled(tmp_path: Path) -> None:
    plugin = loader.load_plugin(FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID)
    caller = FakeCaller()
    plugin.set_context(_context(tmp_path, caller))
    assert plugin.set_config({"plugin": {"enabled": True}}) == ""

    token = loader.set_current_plugin(plugin)
    try:
        await plugin.on_load()
    finally:
        loader.reset_current_plugin(token)
    await asyncio.sleep(0.03)
    assert plugin._tracked_tasks
    assert any(not task.done() for task in plugin._tracked_tasks)

    token = loader.set_current_plugin(plugin)
    try:
        await plugin.on_unload()
    finally:
        loader.reset_current_plugin(token)
    assert plugin.unloads == 1
    assert all(task.done() for task in plugin._tracked_tasks)


async def test_orphan_tasks_are_cancelled_by_loader(tmp_path: Path) -> None:
    plugin = loader.load_plugin(FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID)
    token = loader.set_current_plugin(plugin)
    try:
        orphan = asyncio.create_task(asyncio.sleep(60))
    finally:
        loader.reset_current_plugin(token)
    await loader.cancel_plugin_tasks(plugin)
    assert orphan.done()
