from __future__ import annotations

import importlib.util
import json
import sys
import tomllib
from pathlib import Path

import pytest

from maigo_bridge.config import BridgeConfig
from maigo_bridge.manager import PluginManager
from maigo_bridge.sdk_compat import config_schema

REPO_ROOT = Path(__file__).resolve().parents[2]
BILIBILI_DIR = REPO_ROOT / "plugins" / "bilibili"


pytestmark = pytest.mark.skipif(not BILIBILI_DIR.is_dir(), reason="plugins/bilibili 不存在")


def _load_settings():
    name = "bilibili_settings_under_test"
    spec = importlib.util.spec_from_file_location(name, BILIBILI_DIR / "settings.py")
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def test_manifest_structure_and_dependencies() -> None:
    manifest = json.loads((BILIBILI_DIR / "_manifest.json").read_text(encoding="utf-8"))
    assert manifest["id"] == "soulter.bilibili"
    assert manifest["version"] == "1.7.2"
    packages = [item["name"] for item in manifest["dependencies"] if item["type"] == "python_package"]
    assert "bilibili-api-python" in packages
    assert "aiohttp" in packages
    assert set(manifest["capabilities"]) == {
        "send.text",
        "send.image",
        "send.hybrid",
        "send.forward",
        "render.html2png",
        "llm.generate",
        "webui.claim_upload",
    }
    source = (BILIBILI_DIR / "plugin.py").read_text(encoding="utf-8")
    assert "class BilibiliPlugin(MaiBotPlugin)" in source
    assert "def create_plugin()" in source
    assert "asyncio.create_task" in source


def test_settings_config_schema_roundtrip() -> None:
    settings = _load_settings()
    model = settings.BilibiliPluginConfig
    schema = config_schema.build_config_schema(model, "soulter.bilibili", {"id": "soulter.bilibili"})
    assert set(schema["sections"]) == {"plugin", "credential", "polling", "render", "parse", "ai"}
    render_field = schema["sections"]["render"]["fields"]["renderer_template"]
    assert render_field["choices"] == ["template_1", "template_2", "simple"]
    assert schema["sections"]["polling"]["fields"]["interval_secs"]["min"] == 1

    raw = tomllib.loads((BILIBILI_DIR / "config.toml").read_text(encoding="utf-8"))
    normalized, error = config_schema.parse_config(model, raw)
    assert error == ""
    assert normalized["plugin"]["enabled"] is True
    assert normalized["polling"]["interval_secs"] == 300
    assert config_schema.resolve_enabled(normalized) is True
    defaults = config_schema.default_config(model)
    assert defaults["render"]["renderer_template"] == "template_2"


def test_manager_discovers_bilibili_without_loading(tmp_path: Path) -> None:
    config = BridgeConfig(
        target="127.0.0.1:1",
        token="token",
        mode="managed",
        plugin_dirs=[REPO_ROOT / "plugins"],
        data_dir=tmp_path / "data",
    )
    manager = PluginManager(config)
    discovered = manager.discover()
    assert "soulter.bilibili" in discovered
    package = manager.packages["soulter.bilibili"]
    assert package.manifest.version == "1.7.2"
    assert package.manifest.python_requirements()
