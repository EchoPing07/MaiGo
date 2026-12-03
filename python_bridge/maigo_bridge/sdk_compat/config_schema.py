"""Pydantic v2 配置模型 → MaiBot WebUI 同形 config_schema / default_config。"""

from __future__ import annotations

import enum
import types
from pathlib import Path
from typing import Any, ClassVar, Literal, Union, get_args, get_origin

from pydantic import BaseModel, ConfigDict, Field
from pydantic_core import PydanticUndefined

_NoneType = type(None)


class PluginConfigBase(BaseModel):
    """插件配置模型基类；`__ui_label__` 标识配置节标题。"""

    model_config = ConfigDict(extra="ignore", populate_by_name=True, arbitrary_types_allowed=True)

    __ui_label__: ClassVar[str] = ""


def unwrap_annotation(annotation: Any) -> Any:
    origin = get_origin(annotation)
    if origin is Union or origin is types.UnionType:
        args = [item for item in get_args(annotation) if item is not _NoneType]
        if len(args) == 1:
            return unwrap_annotation(args[0])
        return annotation
    if get_origin(annotation) is Literal:
        return annotation
    return annotation


def is_config_model(annotation: Any) -> bool:
    return isinstance(annotation, type) and issubclass(annotation, PluginConfigBase)


def _enum_values(annotation: Any) -> list[Any] | None:
    if get_origin(annotation) is Literal:
        return list(get_args(annotation))
    if isinstance(annotation, type) and issubclass(annotation, enum.Enum):
        return [member.value for member in annotation]
    return None


def _json_type(annotation: Any) -> str:
    annotation = unwrap_annotation(annotation)
    if get_origin(annotation) is Literal:
        args = get_args(annotation)
        return _json_type(type(args[0])) if args else "string"
    if isinstance(annotation, type) and issubclass(annotation, enum.Enum):
        return "string"
    if annotation is bool:
        return "boolean"
    if annotation is int:
        return "integer"
    if annotation is float:
        return "number"
    if annotation in (list, tuple, set, frozenset) or get_origin(annotation) in (list, tuple, set):
        return "array"
    if annotation is dict or get_origin(annotation) is dict:
        return "object"
    return "string"


def _item_type(annotation: Any) -> str | None:
    origin = get_origin(annotation)
    if origin in (list, tuple, set, frozenset):
        args = get_args(annotation)
        if args:
            return _json_type(args[0])
    return None


def _default_value(info: Any) -> Any:
    try:
        default = info.get_default(call_default_factory=True)
    except Exception:
        default = None
    if default is PydanticUndefined:
        return None
    return default


def _field_extra(info: Any) -> dict[str, Any]:
    extra = getattr(info, "json_schema_extra", None)
    return extra if isinstance(extra, dict) else {}


def _ui_type(field_type: str, choices: list[Any] | None, extra: dict[str, Any]) -> str:
    explicit = extra.get("x-widget") or extra.get("x_widget")
    if isinstance(explicit, str) and explicit.strip():
        return explicit.strip()
    if field_type == "boolean":
        return "switch"
    if field_type in {"integer", "number"}:
        return "number"
    if field_type == "array":
        return "list"
    if field_type == "object":
        return "json"
    if choices:
        return "select"
    return "input"


def build_field(name: str, info: Any) -> dict[str, Any]:
    annotation = unwrap_annotation(info.annotation)
    field_type = _json_type(annotation)
    choices = _enum_values(annotation)
    extra = _field_extra(info)
    metadata = getattr(info, "metadata", None) or []
    min_value = extra.get("min")
    max_value = extra.get("max")
    step = extra.get("step")
    for item in metadata:
        ge = getattr(item, "ge", None)
        if ge is not None:
            min_value = ge
        le = getattr(item, "le", None)
        if le is not None:
            max_value = le
    label = str(info.title or name)
    field: dict[str, Any] = {
        "name": name,
        "type": field_type,
        "default": _default_value(info),
        "description": str(info.description or ""),
        "required": bool(info.is_required()),
        "choices": choices,
        "min": min_value,
        "max": max_value,
        "step": step,
        "pattern": extra.get("pattern"),
        "max_length": extra.get("max_length"),
        "label": label,
        "placeholder": extra.get("placeholder"),
        "hint": extra.get("hint"),
        "icon": extra.get("icon"),
        "hidden": bool(extra.get("hidden", False)),
        "disabled": bool(extra.get("disabled", False)),
        "order": int(extra.get("order", 0) or 0),
        "input_type": extra.get("input_type"),
        "ui_type": _ui_type(field_type, choices, extra),
        "rows": int(extra.get("rows", 3) or 3),
        "group": extra.get("group"),
        "depends_on": extra.get("depends_on"),
        "depends_value": extra.get("depends_value"),
        "item_type": extra.get("item_type") or _item_type(annotation),
        "item_fields": extra.get("item_fields"),
        "min_items": extra.get("min_items"),
        "max_items": extra.get("max_items"),
        "example": extra.get("example"),
    }
    return field


def build_section(name: str, model: type[PluginConfigBase], order: int) -> dict[str, Any]:
    fields: dict[str, Any] = {}
    for index, (field_name, info) in enumerate(model.model_fields.items()):
        field = build_field(field_name, info)
        field["order"] = field["order"] or index
        fields[field_name] = field
    return {
        "name": name,
        "title": str(getattr(model, "__ui_label__", "") or name),
        "description": "",
        "icon": None,
        "collapsed": False,
        "order": order,
        "fields": fields,
    }


def build_config_schema(
    config_model: type[PluginConfigBase] | None,
    plugin_id: str,
    plugin_info: dict[str, Any] | None = None,
) -> dict[str, Any]:
    sections: dict[str, Any] = {}
    if config_model is not None:
        general: dict[str, Any] = {}
        order = 0
        for name, info in config_model.model_fields.items():
            annotation = unwrap_annotation(info.annotation)
            if is_config_model(annotation):
                sections[name] = build_section(name, annotation, order)
                order += 1
            else:
                field = build_field(name, info)
                field["order"] = field["order"] or len(general)
                general[name] = field
        if general:
            sections["general"] = {
                "name": "general",
                "title": "通用",
                "description": "",
                "icon": None,
                "collapsed": False,
                "order": order,
                "fields": general,
            }
    return {
        "plugin_id": plugin_id,
        "plugin_info": dict(plugin_info or {}),
        "sections": sections,
        "layout": {"type": "auto", "tabs": []},
    }


def defaults_for_model(model: type[PluginConfigBase]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for name, info in model.model_fields.items():
        annotation = unwrap_annotation(info.annotation)
        if is_config_model(annotation):
            out[name] = defaults_for_model(annotation)
        else:
            out[name] = _default_value(info)
    return out


def default_config(config_model: type[PluginConfigBase] | None) -> dict[str, Any]:
    if config_model is None:
        return {}
    return normalize_toml_value(defaults_for_model(config_model))


def deep_merge(base: dict[str, Any], override: dict[str, Any]) -> dict[str, Any]:
    merged = dict(base)
    for key, value in override.items():
        current = merged.get(key)
        if isinstance(current, dict) and isinstance(value, dict):
            merged[key] = deep_merge(current, value)
        else:
            merged[key] = value
    return merged


def validate_config(
    config_model: type[PluginConfigBase] | None,
    data: dict[str, Any] | None,
) -> tuple[PluginConfigBase | dict[str, Any], dict[str, Any], str]:
    raw = data or {}
    if config_model is None:
        return raw, normalize_toml_value(raw), ""
    merged = deep_merge(defaults_for_model(config_model), raw)
    try:
        instance = config_model.model_validate(merged)
    except Exception as exc:  # noqa: BLE001 - 校验错误原文回传给 WebUI
        return raw, normalize_toml_value(raw), str(exc)
    return instance, normalize_toml_value(instance.model_dump(mode="python")), ""


def parse_config(
    config_model: type[PluginConfigBase] | None,
    data: dict[str, Any] | None,
) -> tuple[dict[str, Any], str]:
    _, normalized, error = validate_config(config_model, data)
    return normalized, error


def resolve_enabled(normalized: dict[str, Any]) -> bool:
    plugin = normalized.get("plugin")
    if isinstance(plugin, dict) and isinstance(plugin.get("enabled"), bool):
        return bool(plugin["enabled"])
    if isinstance(normalized.get("enabled"), bool):
        return bool(normalized["enabled"])
    return True


def normalize_toml_value(value: Any) -> Any:
    if isinstance(value, enum.Enum):
        return value.value
    if isinstance(value, Path):
        return str(value)
    if isinstance(value, dict):
        return {str(key): normalize_toml_value(item) for key, item in value.items()}
    if isinstance(value, (list, tuple, set, frozenset)):
        return [normalize_toml_value(item) for item in value]
    return value
