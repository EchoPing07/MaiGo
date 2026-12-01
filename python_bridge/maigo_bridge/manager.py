"""插件发现、依赖排序、注册、激活、热更新与生命周期。"""

from __future__ import annotations

import asyncio
import inspect
import json
import logging
import re
import tomllib
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from .client import BridgeClient, BridgeDisconnected
from .config import BridgeConfig
from .env_manager import DependencyError, DependencyManager
from .log_bridge import BridgeLogHandler
from .manifest import Manifest, ManifestError, go_native_binary, load_manifest
from .sdk_compat import config_schema, loader
from .sdk_compat.context import FileScope, PluginContext, current_file_scope, ensure_paths

LOGGER = logging.getLogger("maigo_bridge.manager")

SKIP_PLUGIN_IDS = {
    "builtin.chinese-typo",
    "builtin.plugin-management",
    "maibot-team.snowluma-adapter",
    "maibot-team.telegram-adapter",
    "maibot-team.weixin-clawbot-adapter",
    "Mai-with-u.qq-adapter",
}

COMPONENT_KIND_BY_METHOD = {
    "plugin.invoke_tool": "TOOL",
    "plugin.invoke_action": "ACTION",
    "plugin.invoke_command": "COMMAND",
    "plugin.invoke_hook": "HOOK_HANDLER",
    "plugin.emit_event": "EVENT_HANDLER",
    "plugin.invoke_message_gateway": "MESSAGE_GATEWAY",
    "plugin.invoke_reply_extension": "REPLY_EXTENSION",
    "plugin.invoke_api": "API",
}


@dataclass(slots=True)
class PluginPackage:
    manifest: Manifest
    source_dir: Path
    config_path: Path

    @property
    def plugin_id(self) -> str:
        return self.manifest.plugin_id


@dataclass(slots=True)
class LoadedPlugin:
    package: PluginPackage
    plugin: Any
    context: PluginContext
    components: list[dict[str, Any]] = field(default_factory=list)
    handlers: dict[str, tuple[str, Any]] = field(default_factory=dict)
    providers: list[dict[str, Any]] = field(default_factory=list)
    provider_handlers: dict[str, Any] = field(default_factory=dict)
    config_data: dict[str, Any] = field(default_factory=dict)
    normalized: dict[str, Any] = field(default_factory=dict)
    config_error: str = ""
    enabled: bool = True
    active: bool = False
    registered: bool = False

    @property
    def plugin_id(self) -> str:
        return self.package.plugin_id


class _PluginCaller:
    def __init__(self, manager: "PluginManager", plugin_id: str) -> None:
        self._manager = manager
        self._plugin_id = plugin_id

    async def __call__(
        self, method: str, _plugin_id: str, payload: dict[str, Any] | None, timeout_ms: int | None = None,
    ) -> Any:
        client = self._manager.client
        if client is None:
            raise BridgeDisconnected("Bridge 尚未连接主核")
        request = payload or {}
        if method == "host.route_message":
            return await client.route_message(self._plugin_id, request, timeout_ms=timeout_ms)
        if method == "host.update_message_gateway_state":
            return await client.update_gateway_state(self._plugin_id, request, timeout_ms=timeout_ms)
        if method != "cap.call":
            raise PermissionError(f"插件不允许直接调用 Host 原始 RPC 方法: {method}")

        capability = str(request.get("capability") or "").strip()
        args = dict(request.get("args") or {})
        if timeout_ms is None:
            aliases = ("rpc_timeout_ms", "_timeout_ms")
            if capability != "render.html2png":
                aliases += ("timeout_ms",)
            for key in aliases:
                if key in args:
                    timeout_ms = args.pop(key)
                    break
        file_call = capability.startswith("files.")
        if file_call:
            scope = current_file_scope.get()
            args["file_scope"] = scope.token if scope and scope.plugin_id == self._plugin_id else ""
        result = await client.cap_call(self._plugin_id, capability, args, timeout_ms=timeout_ms)
        if file_call and isinstance(result, dict) and result.get("success") is True:
            return result["result"]
        return result


def _read_toml(path: Path) -> dict[str, Any]:
    if not path.is_file():
        return {}
    try:
        return tomllib.loads(path.read_text(encoding="utf-8"))
    except (OSError, tomllib.TOMLDecodeError) as exc:
        raise ValueError(f"配置解析失败: {exc}") from exc


def _enabled_from_raw(raw: dict[str, Any]) -> bool:
    section = raw.get("plugin")
    if isinstance(section, dict) and isinstance(section.get("enabled"), bool):
        return bool(section["enabled"])
    return True


def _filter_kwargs(handler: Any, args: dict[str, Any]) -> dict[str, Any]:
    try:
        signature = inspect.signature(handler)
    except (TypeError, ValueError):
        return dict(args)
    if any(param.kind is inspect.Parameter.VAR_KEYWORD for param in signature.parameters.values()):
        return dict(args)
    accepted = {
        name
        for name, param in signature.parameters.items()
        if param.kind in (inspect.Parameter.POSITIONAL_OR_KEYWORD, inspect.Parameter.KEYWORD_ONLY)
    }
    return {key: value for key, value in args.items() if key in accepted}


class PluginManager:
    def __init__(self, config: BridgeConfig) -> None:
        self.config = config
        self.client: BridgeClient | None = None
        self.packages: dict[str, PluginPackage] = {}
        self.loaded: dict[str, LoadedPlugin] = {}
        self.order: list[str] = []
        self.dependencies = DependencyManager(enabled=config.install_dependencies)
        self.shutdown_requested = asyncio.Event()
        self._lifecycle_lock = asyncio.Lock()
        self._log_handler: BridgeLogHandler | None = None
        self._logger_map: dict[str, str] = {}

    def attach_client(self, client: BridgeClient) -> None:
        self.client = client

    # ---- 发现 ----

    def discover(self) -> list[str]:
        found: dict[str, PluginPackage] = {}
        skipped: set[str] = set(SKIP_PLUGIN_IDS)
        for root in self.config.resolved_plugin_dirs():
            if not root.is_dir():
                continue
            for entry in sorted(root.iterdir(), key=lambda item: item.name):
                if not entry.is_dir() or entry.name.startswith("."):
                    continue
                if not (entry / "_manifest.json").is_file() or not (entry / "plugin.py").is_file():
                    continue
                if go_native_binary(entry) is not None:
                    continue
                try:
                    manifest = load_manifest(entry)
                except ManifestError as exc:
                    LOGGER.warning("跳过无法解析的插件目录 %s：%s", entry, exc)
                    continue
                if manifest.plugin_id in skipped:
                    continue
                if manifest.plugin_id in found:
                    LOGGER.warning("插件 %s 存在多个目录，保留 %s", manifest.plugin_id, found[manifest.plugin_id].source_dir)
                    continue
                found[manifest.plugin_id] = PluginPackage(
                    manifest=manifest,
                    source_dir=entry,
                    config_path=entry / "config.toml",
                )
        self.packages = found
        self.order = self._topological_order(found)
        self._refresh_logger_map()
        return list(self.order)

    def _topological_order(self, packages: dict[str, PluginPackage]) -> list[str]:
        visited: dict[str, int] = {}
        ordered: list[str] = []

        def visit(plugin_id: str, chain: tuple[str, ...]) -> None:
            state = visited.get(plugin_id)
            if state == 2:
                return
            if state == 1:
                LOGGER.warning("插件依赖存在环：%s", " -> ".join((*chain, plugin_id)))
                return
            visited[plugin_id] = 1
            package = packages.get(plugin_id)
            if package is not None:
                for dependency in package.manifest.plugin_dependencies:
                    if dependency in packages:
                        visit(dependency, (*chain, plugin_id))
            visited[plugin_id] = 2
            ordered.append(plugin_id)

        for plugin_id in sorted(packages):
            visit(plugin_id, ())
        return ordered

    def _refresh_logger_map(self) -> None:
        mapping: dict[str, str] = {}
        for plugin_id in self.packages:
            mapping[loader.PACKAGE_PREFIX + "." + re.sub(r"[^0-9a-zA-Z_]", "_", plugin_id)] = plugin_id
            mapping["maigo_bridge.plugins." + plugin_id] = plugin_id
        self._logger_map = mapping

    def _resolve_logger_plugin(self, name: str) -> str:
        for prefix, plugin_id in self._logger_map.items():
            if name == prefix or name.startswith(prefix + "."):
                return plugin_id
        return ""

    def discovered_plugin_ids(self) -> list[str]:
        return list(self.order)

    def active_plugin_ids(self) -> list[str]:
        return [plugin_id for plugin_id, item in self.loaded.items() if item.active]

    # ---- 日志 ----

    def install_log_handler(self) -> None:
        if self._log_handler is not None:
            return
        if self.client is None:
            raise RuntimeError("client 尚未注入")
        self._log_handler = BridgeLogHandler(self.client.send_log_batch, self._resolve_logger_plugin)
        root = logging.getLogger()
        root.setLevel(getattr(logging, self.config.log_level, logging.INFO))
        root.addHandler(self._log_handler)

    async def close_log_handler(self) -> None:
        if self._log_handler is None:
            return
        logging.getLogger().removeHandler(self._log_handler)
        await self._log_handler.aclose()
        self._log_handler = None

    # ---- 连接生命周期 ----

    async def on_connected(self) -> None:
        if not self.packages:
            self.discover()
        for plugin_id in self.order:
            package = self.packages.get(plugin_id)
            if package is None:
                continue
            try:
                raw_config = _read_toml(package.config_path)
                if raw_config and not _enabled_from_raw(raw_config):
                    continue
            except ValueError:
                pass
            try:
                async with self._lifecycle_lock:
                    loaded = self.loaded.get(plugin_id)
                    if loaded is None:
                        loaded = await self._prepare(package)
                    if loaded is None:
                        continue
                    await self._register(loaded, include_components=loaded.active or loaded.enabled)
                    if loaded.enabled and not loaded.active:
                        await self._activate(loaded)
            except Exception as exc:  # noqa: BLE001 - 单插件失败隔离
                LOGGER.exception("插件 %s 启动失败", plugin_id)
                await self._report(plugin_id, "failed", str(exc))

    async def on_disconnected(self) -> None:
        for loaded in self.loaded.values():
            loaded.registered = False
        LOGGER.info("Bridge 已断开，保留 %d 个已加载插件等待重连", len(self.loaded))

    async def _report(self, plugin_id: str, status: str, reason: str = "") -> None:
        if self.client is None:
            return
        try:
            await self.client.report_status(plugin_id, status, reason)
        except Exception:  # noqa: BLE001 - 状态上报失败不阻断
            return

    # ---- 加载与配置 ----

    async def _ensure_package(self, plugin_id: str) -> PluginPackage | None:
        package = self.packages.get(plugin_id)
        if package is not None:
            return package
        for root in self.config.resolved_plugin_dirs():
            if not root.is_dir():
                continue
            for entry in sorted(root.iterdir(), key=lambda item: item.name):
                if not entry.is_dir() or not (entry / "_manifest.json").is_file():
                    continue
                try:
                    manifest = load_manifest(entry)
                except ManifestError:
                    continue
                if manifest.plugin_id != plugin_id:
                    continue
                package = PluginPackage(manifest=manifest, source_dir=entry, config_path=entry / "config.toml")
                self.packages[plugin_id] = package
                if plugin_id not in self.order:
                    self.order.append(plugin_id)
                self._refresh_logger_map()
                return package
        return None

    async def _prepare(self, package: PluginPackage) -> LoadedPlugin | None:
        loader.install_sdk_modules()
        try:
            await self.dependencies.ensure(package.manifest)
        except DependencyError as exc:
            LOGGER.error("插件 %s 依赖准备失败: %s", package.plugin_id, exc)
            await self._report(package.plugin_id, "failed", str(exc))
            return None
        try:
            plugin = loader.load_plugin(package.source_dir, package.plugin_id)
        except Exception as exc:  # noqa: BLE001 - 导入失败按插件隔离
            LOGGER.exception("加载插件 %s 源码失败", package.plugin_id)
            await self._report(package.plugin_id, "failed", f"加载失败: {exc}")
            return None
        raw, normalized, config_error, enabled = self._load_config_with(plugin, package)
        paths = ensure_paths(
            self._data_dir(package.plugin_id),
            self._runtime_dir(package.plugin_id),
            package.source_dir,
        )
        context = PluginContext(package.plugin_id, paths, _PluginCaller(self, package.plugin_id), normalized)
        plugin.set_context(context)
        plugin.set_config(raw)
        components, handlers, providers, provider_handlers = loader.inspect_plugin(plugin)
        loaded = LoadedPlugin(
            package=package,
            plugin=plugin,
            context=context,
            components=components,
            handlers=handlers,
            providers=providers,
            provider_handlers=provider_handlers,
            config_data=raw,
            normalized=normalized,
            config_error=config_error,
            enabled=enabled,
        )
        self.loaded[package.plugin_id] = loaded
        return loaded

    def _load_config_with(self, plugin: Any, package: PluginPackage) -> tuple[dict[str, Any], dict[str, Any], str, bool]:
        raw: dict[str, Any] = {}
        file_error = ""
        try:
            raw = _read_toml(package.config_path)
        except ValueError as exc:
            file_error = str(exc)
        model = getattr(type(plugin), "config_model", None)
        normalized, error = config_schema.parse_config(model, raw)
        if file_error:
            error = file_error
        return raw, normalized, error, _enabled_from_raw(raw) if raw else True

    def _data_dir(self, plugin_id: str) -> Path:
        return self.config.resolved_data_dir() / plugin_id

    def _runtime_dir(self, plugin_id: str) -> Path:
        if self.config.instance_dir is not None:
            return self.config.instance_dir / "temp" / "plugins" / plugin_id
        return self.config.resolved_data_dir() / plugin_id / "runtime"

    # ---- 注册与激活 ----

    def _registration_payload(self, loaded: LoadedPlugin, include_components: bool) -> dict[str, Any]:
        manifest = loaded.package.manifest
        model = getattr(type(loaded.plugin), "config_model", None)
        plugin_info = {
            "id": manifest.plugin_id,
            "name": manifest.name,
            "version": manifest.version,
            "description": manifest.description,
            "author": manifest.author,
        }
        return {
            "plugin_id": manifest.plugin_id,
            "display_name": manifest.name,
            "plugin_version": manifest.version,
            "plugin_type": "third_party",
            "components": list(loaded.components) if include_components else [],
            "llm_providers": list(loaded.providers),
            "capabilities_required": list(manifest.capabilities),
            "dependencies": manifest.python_requirements(),
            "config_reload_subscriptions": list(manifest.config_reload_subscriptions),
            "default_config": config_schema.default_config(model),
            "config_schema": config_schema.build_config_schema(model, manifest.plugin_id, plugin_info),
            "config_error": loaded.config_error,
            "desktop_pet_buttons": [],
        }

    async def _register(self, loaded: LoadedPlugin, include_components: bool) -> None:
        if self.client is None:
            raise BridgeDisconnected("Bridge 尚未连接主核")
        manifest = loaded.package.manifest
        await self.client.bootstrap_plugin(
            manifest.plugin_id, manifest.version, "third_party", list(manifest.capabilities)
        )
        await self.client.register_plugin(
            manifest.plugin_id, self._registration_payload(loaded, include_components)
        )
        loaded.registered = True

    async def _activate(self, loaded: LoadedPlugin) -> None:
        if loaded.config_error:
            await self._report(loaded.plugin_id, "failed", loaded.config_error)
            await self._register(loaded, include_components=False)
            return
        try:
            await self.dependencies.ensure(loaded.package.manifest)
        except DependencyError as exc:
            loaded.config_error = str(exc)
            await self._report(loaded.plugin_id, "failed", str(exc))
            await self._register(loaded, include_components=False)
            return
        token = loader.set_current_plugin(loaded.plugin)
        try:
            await self._register(loaded, include_components=True)
            await self._call_on_load(loaded)
            loaded.active = True
            await self._report(loaded.plugin_id, "success", "")
        except Exception as exc:  # noqa: BLE001 - 激活失败隔离
            LOGGER.exception("插件 %s 激活失败", loaded.plugin_id)
            loaded.active = False
            loaded.config_error = str(exc)
            await self._report(loaded.plugin_id, "failed", str(exc))
        finally:
            loader.reset_current_plugin(token)

    async def _call_on_load(self, loaded: LoadedPlugin) -> None:
        handler = getattr(loaded.plugin, "on_load", None)
        if callable(handler):
            result = handler()
            if inspect.isawaitable(result):
                await result

    async def _deactivate(self, loaded: LoadedPlugin) -> None:
        if not loaded.active:
            return
        token = loader.set_current_plugin(loaded.plugin)
        try:
            handler = getattr(loaded.plugin, "on_unload", None)
            if callable(handler):
                result = handler()
                if inspect.isawaitable(result):
                    await result
        finally:
            await loader.cancel_plugin_tasks(loaded.plugin)
            loader.reset_current_plugin(token)
        loaded.active = False

    async def _unregister(self, loaded: LoadedPlugin, reason: str) -> None:
        if self.client is None or not loaded.registered:
            return
        try:
            await self.client.unregister_plugin(loaded.plugin_id, reason)
        except Exception as exc:  # noqa: BLE001 - Host 断线时忽略
            LOGGER.warning("注销插件 %s 失败：%s", loaded.plugin_id, exc)
        loaded.registered = False

    # ---- 下行请求 ----

    async def handle_downstream(self, frame: Any) -> Any:
        kind = frame.WhichOneof("body")
        plugin_id = frame.plugin_id
        if kind == "lifecycle":
            return await self._lifecycle(plugin_id, frame.lifecycle.action, self._loads(frame.lifecycle.args_json))
        if kind == "config_updated":
            return await self._config_updated(plugin_id, frame.config_updated)
        if kind == "config_widgets":
            return await self._config_widgets(plugin_id, frame.config_widgets)
        if kind == "webui_reload":
            return await self._webui_reload(plugin_id)
        if kind == "desktop_pet_buttons":
            return await self._desktop_pet_buttons(plugin_id, frame.desktop_pet_buttons)
        if kind == "invoke_component":
            return await self._invoke_component(plugin_id, frame.invoke_component)
        if kind == "invoke_llm_provider":
            return await self._invoke_provider(plugin_id, frame.invoke_llm_provider)
        raise ValueError(f"不支持的 Host 下行帧: {kind}")

    @staticmethod
    def _loads(raw: bytes) -> dict[str, Any]:
        if not raw:
            return {}
        value = json.loads(raw.decode("utf-8"))
        return value if isinstance(value, dict) else {"value": value}

    async def _lifecycle(self, plugin_id: str, action: str, args: dict[str, Any]) -> dict[str, Any]:
        if not plugin_id and action in {"prepare_shutdown", "shutdown"}:
            for loaded in list(self.loaded.values()):
                await self._deactivate(loaded)
                await self._unregister(loaded, "shutdown")
            self.shutdown_requested.set()
            return {"success": True}
        if action == "describe":
            loaded = self.loaded.get(plugin_id)
            if loaded is None:
                return {}
            return self._registration_payload(loaded, include_components=True)
        loaded = await self._require_loaded(plugin_id)
        if action == "validate_config":
            model = getattr(type(loaded.plugin), "config_model", None)
            normalized, error = config_schema.parse_config(model, args.get("config_data") or {})
            if error:
                raise sdk_compat_error("E_CONFIG_INVALID", error)
            return {"success": True, "normalized_config": normalized}
        if action == "inspect_config":
            return self._inspect(loaded, args)
        if action == "activate":
            async with self._lifecycle_lock:
                await self._apply_activate_args(loaded, args)
                if not loaded.active:
                    await self._activate(loaded)
            return {"success": True}
        if action == "deactivate":
            async with self._lifecycle_lock:
                await self._deactivate(loaded)
            return {"success": True}
        if action == "reload":
            async with self._lifecycle_lock:
                return await self._reload(loaded, args)
        if action in {"prepare_shutdown", "shutdown"}:
            async with self._lifecycle_lock:
                await self._deactivate(loaded)
                await self._unregister(loaded, "shutdown")
            return {"success": True}
        raise sdk_compat_error("E_METHOD_NOT_ALLOWED", f"未知生命周期动作: {action}")

    def _inspect(self, loaded: LoadedPlugin, args: dict[str, Any]) -> dict[str, Any]:
        model = getattr(type(loaded.plugin), "config_model", None)
        if args.get("use_provided_config"):
            raw = args.get("config_data") or {}
            error = ""
        else:
            try:
                raw = _read_toml(loaded.package.config_path)
                error = ""
            except ValueError as exc:
                raw = {}
                error = str(exc)
        normalized, normalize_error = config_schema.parse_config(model, raw)
        config_error = error or normalize_error
        plugin_info = {
            "id": loaded.plugin_id,
            "name": loaded.package.manifest.name,
            "version": loaded.package.manifest.version,
            "description": loaded.package.manifest.description,
            "author": loaded.package.manifest.author,
        }
        return {
            "success": True,
            "config_error": config_error,
            "default_config": config_schema.default_config(model),
            "config_schema": config_schema.build_config_schema(model, loaded.plugin_id, plugin_info),
            "normalized_config": normalized,
            "changed": False,
            "enabled": _enabled_from_raw(raw) if raw else loaded.enabled,
        }

    async def _apply_activate_args(self, loaded: LoadedPlugin, args: dict[str, Any]) -> None:
        config_data = args.get("config_data")
        if isinstance(config_data, dict):
            loaded.config_data = config_data
            error = loaded.plugin.set_config(config_data)
            loaded.config_error = error
            model = getattr(type(loaded.plugin), "config_model", None)
            loaded.normalized, _ = config_schema.parse_config(model, config_data)
            loaded.context.update_config(loaded.normalized)
        source = args.get("source_dir")
        if isinstance(source, str) and source:
            loaded.package.source_dir = Path(source)
        for key, setter in (("data_dir", "data_dir"), ("runtime_dir", "runtime_dir")):
            value = args.get(key)
            if isinstance(value, str) and value:
                setattr(loaded.context.paths, setter, value)

    async def _reload(self, loaded: LoadedPlugin, args: dict[str, Any]) -> dict[str, Any]:
        raw, normalized, error, enabled = self._load_config_with(loaded.plugin, loaded.package)
        loaded.config_data = raw
        loaded.normalized = normalized
        loaded.config_error = error
        loaded.enabled = enabled
        loaded.plugin.set_config(raw)
        loaded.context.update_config(normalized)
        result = {
            "success": True,
            "requested_plugin_id": loaded.plugin_id,
            "reloaded_plugins": [],
            "unloaded_plugins": [],
            "inactive_plugins": [],
            "explicitly_disabled_plugins": [],
            "failed_plugins": {},
        }
        if not enabled:
            await self._deactivate(loaded)
            await self._unregister(loaded, args.get("reason") or "config_disabled")
            result["inactive_plugins"] = [loaded.plugin_id]
            result["explicitly_disabled_plugins"] = [loaded.plugin_id]
            return result
        if error:
            await self._deactivate(loaded)
            await self._register(loaded, include_components=False)
            result["success"] = False
            result["failed_plugins"] = {loaded.plugin_id: error}
            return result
        try:
            if not loaded.active:
                loaded.enabled = True
                await self._activate(loaded)
            else:
                await self._register(loaded, include_components=True)
            result["reloaded_plugins"] = [loaded.plugin_id]
        except Exception as exc:  # noqa: BLE001 - 重载失败保留旧状态
            result["success"] = False
            result["failed_plugins"] = {loaded.plugin_id: str(exc)}
        return result

    async def _require_loaded(self, plugin_id: str) -> LoadedPlugin:
        loaded = self.loaded.get(plugin_id)
        if loaded is not None:
            return loaded
        package = await self._ensure_package(plugin_id)
        if package is None:
            raise sdk_compat_error("E_PLUGIN_NOT_FOUND", f"插件未安装: {plugin_id}")
        prepared = await self._prepare(package)
        if prepared is None:
            raise sdk_compat_error("E_PLUGIN_LOAD_FAILED", f"插件加载失败: {plugin_id}")
        return prepared

    async def _config_updated(self, plugin_id: str, request: Any) -> dict[str, Any]:
        loaded = await self._require_loaded(plugin_id)
        async with self._lifecycle_lock:
            return await self._apply_config_update(loaded, request)

    async def _apply_config_update(self, loaded: LoadedPlugin, request: Any) -> dict[str, Any]:
        plugin_id = loaded.plugin_id
        scope = request.config_scope or "self"
        version = request.config_version
        data = self._loads(request.config_json)
        if scope == "self":
            error = loaded.plugin.set_config(data)
            loaded.config_data = data
            model = getattr(type(loaded.plugin), "config_model", None)
            loaded.normalized, normalize_error = config_schema.parse_config(model, data)
            loaded.config_error = error or normalize_error
            loaded.context.update_config(loaded.normalized)
            payload = loaded.normalized
        else:
            payload = data
        handler = getattr(loaded.plugin, "on_config_update", None)
        if callable(handler):
            token = loader.set_current_plugin(loaded.plugin)
            try:
                result = handler(scope, payload, version)
                if inspect.isawaitable(result):
                    await result
            finally:
                loader.reset_current_plugin(token)
        return {"acknowledged": True}

    async def _config_widgets(self, plugin_id: str, request: Any) -> dict[str, Any]:
        loaded = await self._require_loaded(plugin_id)
        action_id = request.action_id
        args = self._loads(request.args_json)
        handler = getattr(loaded.plugin, "config_widgets", None) or getattr(loaded.plugin, "get_config_widgets", None)
        if callable(handler):
            result = handler(action_id, args)
            if inspect.isawaitable(result):
                result = await result
            if isinstance(result, dict):
                return result
        if action_id:
            raise sdk_compat_error("E_METHOD_NOT_ALLOWED", f"未知配置页操作: {action_id}")
        return {"widgets": [], "values": {}}

    async def _webui_reload(self, plugin_id: str) -> dict[str, Any]:
        loaded = await self._require_loaded(plugin_id)
        handler = getattr(loaded.plugin, "webui_documents", None) or getattr(loaded.plugin, "get_webui_documents", None)
        if not callable(handler):
            return {"documents": []}
        result = handler()
        if inspect.isawaitable(result):
            result = await result
        return {"documents": list(result or [])}

    async def _desktop_pet_buttons(self, plugin_id: str, request: Any) -> dict[str, Any]:
        loaded = await self._require_loaded(plugin_id)
        states: dict[str, Any] = {}
        handler = getattr(loaded.plugin, "desktop_pet_button_states", None)
        if callable(handler):
            result = handler(request.button_id)
            if inspect.isawaitable(result):
                result = await result
            if isinstance(result, dict):
                states = result
        return {"buttons": [], "states": states}

    async def _invoke_component(self, plugin_id: str, request: Any) -> Any:
        loaded = await self._require_loaded(plugin_id)
        method = request.method
        name = request.component_name
        args = self._loads(request.args_json)
        expected_kind = COMPONENT_KIND_BY_METHOD.get(method)
        entry = loaded.handlers.get(name)
        if entry is None and method == "plugin.invoke_api":
            handler = loaded.plugin._dynamic_apis.get(name)
            # The Host resolves a dynamic API's handler name from its owner-scoped registry.
            if handler is None and "__maibot_api_full_name__" in args:
                handler = getattr(loaded.plugin, name, None)
            if callable(handler):
                entry = ("API", handler)
        if entry is None:
            raise sdk_compat_error("E_COMPONENT_NOT_FOUND", f"插件组件不存在: {name}")
        kind, handler = entry
        if expected_kind and kind != expected_kind:
            raise sdk_compat_error("E_COMPONENT_MISMATCH", f"组件 {name} 类型为 {kind}，请求方法为 {method}")
        scope_token = args.pop("_file_scope", None)
        scope = FileScope(
            plugin_id,
            scope_token if method in {"plugin.invoke_tool", "plugin.invoke_action"} and isinstance(scope_token, str) else "",
        )
        kwargs = _filter_kwargs(handler, args)
        token = loader.set_current_plugin(loaded.plugin)
        file_scope_token = current_file_scope.set(scope)
        try:
            result = handler(**kwargs)
            if inspect.isawaitable(result):
                result = await result
        except Exception as exc:  # noqa: BLE001 - 原样回传 Host
            raise sdk_compat_error("E_PLUGIN_ERROR", str(exc)) from exc
        finally:
            scope.token = ""
            current_file_scope.reset(file_scope_token)
            loader.reset_current_plugin(token)
        return self._wrap_result(method, result)

    def _wrap_result(self, method: str, result: Any) -> Any:
        if method == "plugin.emit_event":
            if isinstance(result, dict) and "continue_processing" in result:
                return result
            if isinstance(result, (tuple, list)):
                return {
                    "success": True,
                    "continue_processing": bool(result[0]) if result else True,
                    "modified_message": result[2] if len(result) > 2 else None,
                    "custom_result": result[3] if len(result) > 3 else None,
                }
            if isinstance(result, bool):
                return {"success": True, "continue_processing": result}
            return {"success": True, "continue_processing": True, "custom_result": result}
        if method == "plugin.invoke_hook":
            if isinstance(result, dict):
                return result
            return {"success": True, "action": "continue", "custom_result": result}
        if isinstance(result, dict) and "success" in result and "result" in result:
            return result
        return {"success": True, "result": result}

    async def _invoke_provider(self, plugin_id: str, request: Any) -> Any:
        loaded = await self._require_loaded(plugin_id)
        handler = loaded.provider_handlers.get(request.client_type)
        if handler is None:
            raise sdk_compat_error("E_PROVIDER_NOT_FOUND", f"LLM Provider 不存在: {request.client_type}")
        request_data = self._loads(request.request_json)
        token = loader.set_current_plugin(loaded.plugin)
        try:
            result = handler(request.operation, request_data)
            if inspect.isawaitable(result):
                result = await result
        except Exception as exc:  # noqa: BLE001
            raise sdk_compat_error("E_PLUGIN_ERROR", str(exc)) from exc
        finally:
            loader.reset_current_plugin(token)
        return {"success": True, "result": result}

    async def shutdown(self) -> None:
        for loaded in list(self.loaded.values()):
            try:
                await self._deactivate(loaded)
                await self._unregister(loaded, "shutdown")
            except Exception:  # noqa: BLE001 - 关停尽力清理
                LOGGER.exception("插件 %s 关停失败", loaded.plugin_id)
        for plugin_id in list(self.loaded):
            loader.unload_plugin_modules(plugin_id)
        self.loaded.clear()
        await self.close_log_handler()


def sdk_compat_error(code: str, message: str) -> Exception:
    from .client import BridgeRPCError

    return BridgeRPCError(code, message)
