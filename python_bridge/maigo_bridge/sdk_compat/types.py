"""`maibot_sdk.types` 兼容类型，对齐 maibot-plugin-sdk 2.23.0。"""

from __future__ import annotations

from dataclasses import dataclass, field
from enum import Enum
from typing import Any

CONFIG_RELOAD_SCOPE_SELF = "self"


class _StrEnum(str, Enum):
    def __str__(self) -> str:
        return str(self.value)


class EventType(_StrEnum):
    ON_START = "on_start"
    ON_STOP = "on_stop"
    ON_MESSAGE_PRE_PROCESS = "on_message_pre_process"
    ON_MESSAGE = "on_message"
    ON_PLAN = "on_plan"
    POST_LLM = "post_llm"
    AFTER_LLM = "after_llm"
    POST_SEND_PRE_PROCESS = "post_send_pre_process"
    POST_SEND = "post_send"
    AFTER_SEND = "after_send"
    UNKNOWN = "unknown"


class ToolParamType(_StrEnum):
    STRING = "string"
    INTEGER = "integer"
    NUMBER = "number"
    FLOAT = "number"
    BOOLEAN = "boolean"
    OBJECT = "object"
    ARRAY = "array"


class HookMode(_StrEnum):
    BLOCKING = "blocking"
    OBSERVE = "observe"


class HookOrder(_StrEnum):
    EARLY = "early"
    NORMAL = "normal"
    LATE = "late"


class ErrorPolicy(_StrEnum):
    ABORT = "abort"
    SKIP = "skip"
    LOG = "log"


@dataclass(slots=True)
class ToolParameterInfo:
    name: str
    param_type: ToolParamType | str = ToolParamType.STRING
    description: str = ""
    required: bool = True
    default: Any = None
    enum: list[Any] | None = None

    def type_name(self) -> str:
        value = self.param_type.value if isinstance(self.param_type, Enum) else str(self.param_type)
        if value == "float":
            return "number"
        return value or "string"

    def to_metadata(self) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "name": self.name,
            "type": self.type_name(),
            "description": self.description,
            "required": self.required,
        }
        if self.default is not None:
            payload["default"] = self.default
        if self.enum:
            payload["enum"] = list(self.enum)
        return payload


@dataclass(slots=True)
class ComponentInfo:
    kind: str
    name: str
    metadata: dict[str, Any] = field(default_factory=dict)
    chat_scope: str = ""
    platforms: list[str] = field(default_factory=list)
    allowed_session: list[str] = field(default_factory=list)

    def declaration(self) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "name": self.name,
            "component_type": self.kind,
            "metadata": dict(self.metadata),
        }
        if self.chat_scope:
            payload["chat_scope"] = self.chat_scope
        if self.platforms:
            payload["platforms"] = list(self.platforms)
        if self.allowed_session:
            payload["allowed_session"] = list(self.allowed_session)
        return payload
