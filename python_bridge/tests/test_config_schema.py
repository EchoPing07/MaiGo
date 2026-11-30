from __future__ import annotations

from maigo_bridge.sdk_compat import config_schema, loader

from conftest import FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID


def _model():
    plugin = loader.load_plugin(FIXTURE_PLUGIN, FIXTURE_PLUGIN_ID)
    return type(plugin).config_model


def test_schema_matches_webui_shape() -> None:
    model = _model()
    schema = config_schema.build_config_schema(model, FIXTURE_PLUGIN_ID, {"id": FIXTURE_PLUGIN_ID})
    assert schema["plugin_id"] == FIXTURE_PLUGIN_ID
    assert schema["layout"] == {"type": "auto", "tabs": []}
    sections = schema["sections"]
    assert set(sections) == {"plugin", "sample"}
    assert sections["plugin"]["title"] == "插件"
    assert sections["sample"]["title"] == "示例"

    enabled = sections["plugin"]["fields"]["enabled"]
    assert enabled["type"] == "boolean"
    assert enabled["ui_type"] == "switch"
    assert enabled["default"] is True

    count = sections["sample"]["fields"]["count"]
    assert count["type"] == "integer"
    assert count["min"] == 1
    assert count["ui_type"] == "number"

    mode = sections["sample"]["fields"]["mode"]
    assert mode["choices"] == ["a", "b"]
    assert mode["ui_type"] == "select"


def test_default_and_normalized_config() -> None:
    model = _model()
    defaults = config_schema.default_config(model)
    assert defaults == {
        "plugin": {"enabled": True, "config_version": "1.0.0"},
        "sample": {"message": "hello", "count": 3, "mode": "a"},
    }
    normalized, error = config_schema.parse_config(model, {"sample": {"count": 5}})
    assert error == ""
    assert normalized["sample"]["count"] == 5
    assert normalized["sample"]["message"] == "hello"

    _, error = config_schema.parse_config(model, {"sample": {"count": 0}})
    assert error
    assert config_schema.resolve_enabled(normalized) is True
