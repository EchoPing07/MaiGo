"""MaiBot SDK declarations and bridge-specific plugin binding."""

from __future__ import annotations

import inspect
from typing import Any, Callable, ClassVar

from maibot_sdk import components
from maibot_sdk.llm_provider import LLMProviderBase
from maibot_sdk.types import (
    ActionComponentInfo,
    ActivationType,
    ChatMode,
    ComponentChatScope,
    LLMProviderInfo,
    MessageGatewayRouteType,
    ToolComponentInfo,
    ToolParameterInfo,
)
from pydantic_core import to_jsonable_python

from .config_schema import (
    PluginConfigBase,
    build_config_schema,
    default_config,
    is_config_model,
    resolve_enabled,
    validate_config,
)


def Command(
    name: str,
    description: str = "",
    pattern: str | None = None,
    aliases: list[str] | None = None,
    **metadata: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    metadata.setdefault("intercept_message_level", 1)
    return _sdk_command(name, description, pattern or rf"^/{name}$", aliases, **metadata)


def HomeCard(
    name: str,
    title: str,
    content: Any = "",
    *,
    description: str = "",
    link_url: str = "",
    link_label: str = "",
    icon: str = "",
    width: str = "",
    order: int = 0,
    **metadata: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    return _sdk_home_card(
        name, title or name, content, description=description, link_url=link_url,
        link_label=link_label, icon=icon, width=width, order=order, **metadata,
    )


def MessageGateway(
    route_type: str,
    *,
    name: str = "",
    description: str = "",
    platform: str = "",
    protocol: str = "",
    account_id: str = "",
    scope: str = "",
    **metadata: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    if isinstance(route_type, MessageGatewayRouteType):
        route_type = route_type.value
    return _sdk_message_gateway(
        route_type, name=name, description=description, platform=platform,
        protocol=protocol, account_id=account_id, scope=scope, **metadata,
    )


def ReplyExtension(
    name: str,
    description: str = "",
    parameters: list[ToolParameterInfo] | dict[str, Any] | None = None,
    *,
    platforms: str | list[str] | None = None,
    priority: int = 0,
    generation_prompt: str = "",
    timeout_ms: int = 60000,
    chat_scope: ComponentChatScope = "all",
    allowed_session: list[str] | None = None,
    enabled: bool = True,
    **metadata: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    legacy_schema = metadata.pop("parameters_schema", None)
    return _sdk_reply_extension(
        name, description, parameters if parameters is not None else legacy_schema,
        platforms=platforms, priority=priority, generation_prompt=generation_prompt, timeout_ms=timeout_ms,
        chat_scope=chat_scope, allowed_session=allowed_session, enabled=enabled, **metadata,
    )


def Action(
    name: str,
    description: str = "",
    activation_type: ActivationType = ActivationType.ALWAYS,
    activation_keywords: list[str] | None = None,
    activation_probability: float = 1.0,
    chat_mode: ChatMode = ChatMode.NORMAL,
    action_parameters: dict[str, Any] | None = None,
    action_require: list[str] | None = None,
    associated_types: list[str] | None = None,
    parallel_action: bool = False,
    action_prompt: str = "",
    **metadata: Any,
) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    legacy_parameters = metadata.pop("parameters", None)
    info = ActionComponentInfo(
        name=name, description=description, activation_type=activation_type,
        activation_keywords=activation_keywords or [], activation_probability=activation_probability,
        chat_mode=chat_mode, action_parameters=action_parameters if action_parameters is not None else legacy_parameters or {},
        action_require=action_require or [], associated_types=associated_types or [],
        parallel_action=parallel_action, action_prompt=action_prompt, metadata=metadata,
    )

    def decorate(handler: Callable[..., Any]) -> Callable[..., Any]:
        setattr(handler, "__maibot_component_info__", info)
        return handler

    return decorate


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
        provider_metadata = {**(metadata or {}), **extra}
        if formats is not None:
            provider_metadata["formats"] = formats
        info = LLMProviderInfo(
            client_type=resolved_client_type, name=name or getattr(target, "__name__", resolved_client_type),
            description=description, version=version or "1", metadata=provider_metadata,
        )
        setattr(target, "__maibot_llm_provider_info__", info)
        return target

    return attach(cls) if cls is not None and not isinstance(cls, str) else attach


_sdk_command = components.Command
_sdk_home_card = components.HomeCard
_sdk_message_gateway = components.MessageGateway
_sdk_reply_extension = components.ReplyExtension


class MaiBotPlugin:
    """插件基类，宿主在激活前注入配置与 PluginContext。"""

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

    @classmethod
    def get_config_model(cls) -> type[PluginConfigBase] | None:
        model = cls.config_model
        return model if is_config_model(model) else None

    @classmethod
    def build_default_config(cls) -> dict[str, Any]:
        return default_config(cls.get_config_model())

    @classmethod
    def build_config_schema(
        cls,
        *,
        plugin_id: str = "",
        plugin_name: str = "",
        plugin_version: str = "",
        plugin_description: str = "",
        plugin_author: str = "",
    ) -> dict[str, Any]:
        return build_config_schema(cls.get_config_model(), plugin_id, {
            "id": plugin_id,
            "name": plugin_name,
            "version": plugin_version,
            "description": plugin_description,
            "author": plugin_author,
        })

    def get_default_config(self) -> dict[str, Any]:
        return type(self).build_default_config()

    def get_webui_config_schema(self, **metadata: str) -> dict[str, Any]:
        return type(self).build_config_schema(**metadata)

    def set_config(self, data: dict[str, Any] | None) -> str:
        self._config, self._config_data, error = validate_config(
            type(self).get_config_model(), data
        )
        return error

    def config_data(self) -> dict[str, Any]:
        return dict(self._config_data)

    def is_enabled(self) -> bool:
        return resolve_enabled(self._config_data)

    def register_dynamic_api(self, name: str, handler: Callable[..., Any]) -> None:
        self._dynamic_apis[name] = handler


def collect_components(plugin: MaiBotPlugin) -> tuple[list[dict[str, Any]], dict[str, tuple[str, Callable[..., Any]]]]:
    """将 SDK 声明转换为 Host 的注册负载和调用表。"""
    declarations = components.collect_components(plugin)
    handlers: dict[str, tuple[str, Callable[..., Any]]] = {}
    for declaration in declarations:
        kind = declaration.pop("type")
        declaration["component_type"] = kind
        metadata = declaration["metadata"]
        handler = getattr(plugin, metadata["handler_name"])
        info = getattr(handler, "__maibot_component_info__")
        if kind == "API":
            metadata["handler_name"] = declaration["name"]
        if kind == "COMMAND":
            for field in ("chat_scope", "platforms", "allowed_session"):
                if field in metadata:
                    declaration[field] = metadata.pop(field)
        if isinstance(info, ToolComponentInfo):
            metadata["parameters_raw"] = to_jsonable_python(info.get_parameters_schema() or {})
        handlers[declaration["name"]] = (kind, handler)
    for name, handler in plugin._dynamic_apis.items():
        if callable(handler):
            declarations.append({
                "component_type": "API",
                "name": name,
                "metadata": {"version": "1", "handler_name": name, "dynamic": True},
            })
            handlers[name] = ("API", handler)
    return declarations, handlers


def collect_llm_providers(plugin: MaiBotPlugin) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    declarations = components.collect_llm_providers(plugin)
    handlers: dict[str, Any] = {}
    for declaration in declarations:
        metadata = declaration["metadata"]
        declaration["formats"] = metadata.get("formats", {})
        member = getattr(plugin, metadata["handler_name"])
        instance = member() if inspect.isclass(member) else member
        if isinstance(instance, LLMProviderBase):
            instance = instance.dispatch
        handler = getattr(instance, "invoke", instance)
        if callable(handler):
            handlers[declaration["client_type"]] = handler
    return declarations, handlers
