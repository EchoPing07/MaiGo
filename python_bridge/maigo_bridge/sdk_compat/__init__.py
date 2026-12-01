"""`maibot_sdk` 兼容层，对齐 maibot-plugin-sdk 2.23.0 的导入路径与装饰器语义。"""

from __future__ import annotations

import enum
import inspect
from typing import Any, Callable, ClassVar

from pydantic import Field

from .config_schema import PluginConfigBase, default_config, deep_merge, parse_config, resolve_enabled
from .types import (
    CONFIG_RELOAD_SCOPE_SELF,
    ComponentInfo,
    ErrorPolicy,
    EventType,
    HookMode,
    HookOrder,
    ToolParameterInfo,
    ToolParamType,
)

__all__ = [
    "API",
    "Action",
    "CONFIG_RELOAD_SCOPE_SELF",
    "Command",
    "ErrorPolicy",
    "EventHandler",
    "Field",
    "HomeCard",
    "HookHandler",
    "HookMode",
    "HookOrder",
    "LLMProvider",
    "MaiBotPlugin",
    "MessageGateway",
    "PluginConfigBase",
    "ReplyExtension",
    "Tool",
    "ToolParameterInfo",
    "ToolParamType",
    "collect_components",
    "collect_llm_providers",
]


def _value(value: Any) -> Any:
    return value.value if isinstance(value, enum.Enum) else value


def _attach(info: ComponentInfo) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    def decorator(func: Callable[..., Any]) -> Callable[..., Any]:
        setattr(func, "__maibot_component_info__", info)
        return func

    return decorator


def Command(
    name: str,
    *,
    description: str = "",
    pattern: str | None = None,
    permission: str = "public",
    aliases: list[str] | None = None,
    intercept_message_level: int = 1,
    chat_scope: str = "",
    platforms: list[str] | None = None,
    allowed_session: list[str] | None = None,
    timeout_ms: int | None = None,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata: dict[str, Any] = {
        "description": description,
        "command_pattern": pattern or rf"^/{name}$",
        "permission": permission or "public",
        "intercept_message_level": int(intercept_message_level),
    }
    if aliases:
        metadata["aliases"] = list(aliases)
    if timeout_ms is not None:
        metadata["timeout_ms"] = int(timeout_ms)
    metadata.update(extra)
    return _attach(
        ComponentInfo(
            kind="COMMAND",
            name=name,
            metadata=metadata,
            chat_scope=chat_scope,
            platforms=list(platforms or []),
            allowed_session=list(allowed_session or []),
        )
    )


def Tool(
    name: str,
    *,
    description: str = "",
    parameters: list[ToolParameterInfo] | None = None,
    chat_scope: str = "",
    platforms: list[str] | None = None,
    timeout_ms: int | None = None,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    parameter_list = list(parameters or [])
    declared = [item.to_metadata() for item in parameter_list]
    properties: dict[str, Any] = {}
    required: list[str] = []
    for item in parameter_list:
        prop: dict[str, Any] = {"type": item.type_name(), "description": item.description}
        if item.enum:
            prop["enum"] = list(item.enum)
        if item.default is not None:
            prop["default"] = item.default
        properties[item.name] = prop
        if item.required:
            required.append(item.name)
    parameters_raw: dict[str, Any] = {"type": "object", "properties": properties}
    if required:
        parameters_raw["required"] = required
    metadata: dict[str, Any] = {
        "description": description,
        "parameters": declared,
        "parameters_raw": parameters_raw,
    }
    if timeout_ms is not None:
        metadata["timeout_ms"] = int(timeout_ms)
    metadata.update(extra)
    return _attach(
        ComponentInfo(
            kind="TOOL",
            name=name,
            metadata=metadata,
            chat_scope=chat_scope,
            platforms=list(platforms or []),
            allowed_session=[],
        )
    )


def EventHandler(
    name: str,
    *,
    description: str = "",
    event_type: EventType | str = EventType.ON_MESSAGE,
    weight: int = 0,
    intercept_message: bool = False,
    timeout_ms: int | None = None,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata: dict[str, Any] = {
        "description": description,
        "event_type": str(_value(event_type)),
        "weight": int(weight),
        "intercept_message": bool(intercept_message),
    }
    if timeout_ms is not None:
        metadata["timeout_ms"] = int(timeout_ms)
    metadata.update(extra)
    return _attach(ComponentInfo(kind="EVENT_HANDLER", name=name, metadata=metadata))


def HookHandler(
    hook: str,
    *,
    name: str = "",
    description: str = "",
    mode: HookMode | str = HookMode.BLOCKING,
    order: HookOrder | str = HookOrder.NORMAL,
    timeout_ms: int = 0,
    error_policy: ErrorPolicy | str = ErrorPolicy.SKIP,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    normalized_hook = str(hook or "").strip()
    if not normalized_hook:
        raise ValueError("HookHandler 的 hook 名称不能为空")

    def decorator(func: Callable[..., Any]) -> Callable[..., Any]:
        component_name = str(name or func.__name__).strip()
        if not component_name:
            raise ValueError("HookHandler 的组件名称不能为空")
        metadata: dict[str, Any] = dict(extra)
        metadata.update(
            {
                "description": description,
                "hook": normalized_hook,
                "mode": str(_value(mode)),
                "order": str(_value(order)),
                "error_policy": str(_value(error_policy)),
                "timeout_ms": int(timeout_ms),
            }
        )
        return _attach(ComponentInfo(kind="HOOK_HANDLER", name=component_name, metadata=metadata))(func)

    return decorator


def API(
    name: str,
    *,
    description: str = "",
    version: str = "1",
    public: bool = False,
    timeout_ms: int | None = None,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata: dict[str, Any] = {
        "description": description,
        "version": version or "1",
        "public": bool(public),
        "handler_name": name,
    }
    if timeout_ms is not None:
        metadata["timeout_ms"] = int(timeout_ms)
    metadata.update(extra)
    return _attach(ComponentInfo(kind="API", name=name, metadata=metadata))


def HomeCard(
    name: str,
    *,
    title: str = "",
    description: str = "",
    width: str = "",
    order: int = 0,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata: dict[str, Any] = {
        "title": title or name,
        "description": description,
        "order": int(order),
    }
    if width:
        metadata["width"] = width
    metadata.update(extra)
    return _attach(ComponentInfo(kind="HOME_CARD", name=name, metadata=metadata))


def Action(
    name: str,
    *,
    description: str = "",
    parameters: dict[str, str] | None = None,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata: dict[str, Any] = {"description": description}
    if parameters:
        metadata["action_parameters"] = dict(parameters)
    metadata.update(extra)
    return _attach(ComponentInfo(kind="ACTION", name=name, metadata=metadata))


def ReplyExtension(
    name: str,
    *,
    description: str = "",
    chat_scope: str = "all",
    platforms: list[str] | None = None,
    priority: int = 0,
    parameters_schema: dict[str, Any] | None = None,
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata: dict[str, Any] = {
        "description": description,
        "priority": int(priority),
        "parameters_schema": dict(parameters_schema or {}),
    }
    metadata.update(extra)
    return _attach(
        ComponentInfo(
            kind="REPLY_EXTENSION",
            name=name,
            metadata=metadata,
            chat_scope=chat_scope or "all",
            platforms=list(platforms or []),
        )
    )


def MessageGateway(
    name: str,
    *,
    route_type: str = "duplex",
    platform: str = "",
    protocol: str = "",
    account_id: str = "",
    scope: str = "",
    **extra: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata: dict[str, Any] = {
        "route_type": route_type,
        "platform": platform,
        "protocol": protocol,
        "account_id": account_id,
        "scope": scope,
    }
    metadata.update(extra)
    return _attach(ComponentInfo(kind="MESSAGE_GATEWAY", name=name, metadata=metadata))


class LLMProviderInfo:
    def __init__(
        self,
        client_type: str,
        name: str,
        description: str,
        version: str,
        *,
        formats: dict[str, Any] | None = None,
        metadata: dict[str, Any] | None = None,
    ) -> None:
        self.client_type = client_type
        self.name = name
        self.description = description
        self.version = version
        self.formats = dict(formats or {})
        self.metadata = dict(metadata or {})


def LLMProvider(
    cls: Any = None,
    *,
    client_type: str | None = None,
    name: str = "",
    description: str = "",
    version: str = "1",
    formats: dict[str, Any] | None = None,
    metadata: dict[str, Any] | None = None,
    **extra: Any,
) -> Any:
    resolved_client_type = client_type or (cls if isinstance(cls, str) else "")
    if not resolved_client_type:
        raise ValueError("LLMProvider 需要 client_type")

    def attach(target: Any) -> Any:
        info_metadata = dict(metadata or {})
        info_metadata.update(extra)
        setattr(
            target,
            "__maibot_llm_provider__",
            LLMProviderInfo(
                client_type=resolved_client_type,
                name=name or getattr(target, "__name__", resolved_client_type),
                description=description,
                version=version or "1",
                formats=formats,
                metadata=info_metadata,
            ),
        )
        return target

    if cls is not None and not isinstance(cls, str):
        return attach(cls)
    return attach


class MaiBotPlugin:
    """插件基类；宿主在激活前注入配置与 PluginContext。"""

    config_model: ClassVar[type[PluginConfigBase] | None] = None

    def __init__(self) -> None:
        self._ctx: Any = None
        self._config: Any = None
        self._config_data: dict[str, Any] = {}
        self._dynamic_apis: dict[str, Callable[..., Any]] = {}

    @property
    def ctx(self) -> Any:
        if self._ctx is None:
            raise RuntimeError("插件上下文尚未注入")
        return self._ctx

    @property
    def config(self) -> Any:
        return self._config

    def set_context(self, ctx: Any) -> None:
        self._ctx = ctx

    def set_config(self, data: dict[str, Any] | None) -> str:
        raw = data or {}
        model = type(self).config_model
        if model is None:
            self._config = raw
            self._config_data = raw
            return ""
        merged = deep_merge(default_config(model), raw)
        try:
            self._config = model.model_validate(merged)
        except Exception as exc:  # noqa: BLE001 - 原文回传配置页
            self._config = raw
            self._config_data = raw
            return str(exc)
        normalized, error = parse_config(model, merged)
        self._config_data = normalized
        return error

    def config_data(self) -> dict[str, Any]:
        return dict(self._config_data)

    def is_enabled(self) -> bool:
        return resolve_enabled(self._config_data)

    def register_dynamic_api(self, name: str, handler: Callable[..., Any]) -> None:
        self._dynamic_apis[name] = handler


def _component_handlers(plugin: MaiBotPlugin) -> list[tuple[ComponentInfo, Callable[..., Any]]]:
    found: list[tuple[ComponentInfo, Callable[..., Any]]] = []
    for _, member in inspect.getmembers(type(plugin)):
        info = getattr(member, "__maibot_component_info__", None)
        if isinstance(info, ComponentInfo):
            found.append((info, getattr(plugin, member.__name__)))
    for name, handler in plugin._dynamic_apis.items():
        if callable(handler):
            found.append(
                (
                    ComponentInfo(
                        kind="API",
                        name=name,
                        metadata={"version": "1", "handler_name": name, "dynamic": True},
                    ),
                    handler,
                )
            )
    return found


def collect_components(plugin: MaiBotPlugin) -> tuple[list[dict[str, Any]], dict[str, tuple[str, Callable[..., Any]]]]:
    """返回组件声明列表与 `组件名 → (kind, 绑定方法)` 分发表。"""
    declarations: list[dict[str, Any]] = []
    handlers: dict[str, tuple[str, Callable[..., Any]]] = {}
    for info, handler in _component_handlers(plugin):
        declarations.append(info.declaration())
        handlers[info.name] = (info.kind, handler)
    return declarations, handlers


def collect_llm_providers(plugin: MaiBotPlugin) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    declarations: list[dict[str, Any]] = []
    handlers: dict[str, Any] = {}
    for _, member in inspect.getmembers(type(plugin)):
        info = getattr(member, "__maibot_llm_provider__", None)
        if not isinstance(info, LLMProviderInfo):
            continue
        declaration: dict[str, Any] = {
            "client_type": info.client_type,
            "name": info.name,
            "description": info.description,
            "version": info.version,
            "formats": info.formats,
            "metadata": info.metadata,
        }
        declarations.append(declaration)
        instance = member() if inspect.isclass(member) else getattr(plugin, member.__name__)
        invoke = getattr(instance, "invoke", None)
        if callable(invoke):
            handlers[info.client_type] = invoke
        elif callable(instance):
            handlers[info.client_type] = instance
    return declarations, handlers
