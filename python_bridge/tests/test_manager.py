from __future__ import annotations

import json
import tomllib
from pathlib import Path

from maigo_bridge.config import BridgeConfig
from maigo_bridge.manager import PluginManager
from maigo_bridge.sdk_compat import config_schema, loader

from conftest import FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID


def test_sample_plugin_config_toml_roundtrip() -> None:
    plugin = loader.load_plugin(FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID)
    model = type(plugin).config_model
    raw = tomllib.loads((FIXTURE_PLUGIN / "config.toml").read_text(encoding="utf-8"))
    normalized, error = config_schema.parse_config(model, raw)
    assert error == ""
    assert normalized["plugin"]["enabled"] is True
    assert normalized["sample"]["count"] == 3
    assert config_schema.resolve_enabled(normalized) is True


def test_manager_discovers_plugins_and_python_requirements(tmp_path: Path) -> None:
    plugins_dir = tmp_path / "plugins"
    dep_plugin = plugins_dir / "with_deps"
    dep_plugin.mkdir(parents=True)
    (dep_plugin / "_manifest.json").write_text(
        json.dumps(
            {
                "manifest_version": 2,
                "id": "test.with-deps",
                "version": "0.1.0",
                "name": "Deps Plugin",
                "sdk": {"min_version": "2.20.0", "max_version": "2.99.99"},
                "dependencies": [
                    {"type": "python_package", "name": "aiohttp", "version_spec": ">=3.9.0"},
                ],
                "capabilities": ["send.text"],
            }
        ),
        encoding="utf-8",
    )
    (dep_plugin / "plugin.py").write_text(
        "from maibot_sdk import MaiBotPlugin\n"
        "class DepsPlugin(MaiBotPlugin):\n"
        "    pass\n"
        "def create_plugin():\n"
        "    return DepsPlugin()\n",
        encoding="utf-8",
    )

    config = BridgeConfig(
        target="127.0.0.1:1",
        token="token",
        mode="managed",
        plugin_dirs=[FIXTURE_PLUGIN.parent, plugins_dir],
        data_dir=tmp_path / "data",
    )
    manager = PluginManager(config)
    discovered = manager.discover()
    assert FIXTURE_PLUGIN_ID in discovered
    assert "test.with-deps" in discovered

    sample_pkg = manager.packages[FIXTURE_PLUGIN_ID]
    assert sample_pkg.manifest.version == "1.0.0"
    assert sample_pkg.manifest.python_requirements() == []

    deps_pkg = manager.packages["test.with-deps"]
    assert deps_pkg.manifest.python_requirements() == ["aiohttp>=3.9.0"]
