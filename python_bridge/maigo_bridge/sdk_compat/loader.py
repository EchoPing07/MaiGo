"""隔离包加载 plugin.py，并追踪插件创建的 asyncio 任务。"""

from __future__ import annotations

import asyncio
import importlib.util
import re
import sys
import types
from contextvars import ContextVar
from pathlib import Path
from typing import Any

import maigo_bridge.sdk_compat as _sdk

from . import config_schema as _config_schema
from . import context as _context
from . import types as _types
from . import collect_components, collect_llm_providers

PACKAGE_PREFIX = "maigo_bridge_plugins"

_current_plugin: ContextVar[Any] = ContextVar("maigo_bridge_current_plugin", default=None)
_task_factory_loop: asyncio.AbstractEventLoop | None = None


def install_sdk_modules() -> None:
    """把兼容层挂到 `maibot_sdk` 导入路径，供插件源码直接导入。"""
    sdk = _sdk
    sys.modules.setdefault("maibot_sdk", sdk)
    sys.modules.setdefault("maibot_sdk.types", _types)
    sys.modules.setdefault("maibot_sdk.context", _context)
    sys.modules.setdefault("maibot_sdk.config_schema", _config_schema)
    sdk.types = _types  # type: ignore[attr-defined]
    sdk.context = _context  # type: ignore[attr-defined]
    sdk.config_schema = _config_schema  # type: ignore[attr-defined]


def _sanitize(value: str) -> str:
    return re.sub(r"[^0-9a-zA-Z_]", "_", value)


def _install_task_factory(loop: asyncio.AbstractEventLoop) -> None:
    global _task_factory_loop
    if _task_factory_loop is loop:
        return
    _task_factory_loop = loop

    def factory(loop: asyncio.AbstractEventLoop, coro: Any, **kwargs: Any) -> asyncio.Task[Any]:
        task = asyncio.Task(coro, loop=loop, **kwargs)
        plugin = _current_plugin.get()
        tracked = getattr(plugin, "_tracked_tasks", None)
        if isinstance(tracked, set):
            tracked.add(task)
        return task

    loop.set_task_factory(factory)


def set_current_plugin(plugin: Any) -> Any:
    _install_task_factory(asyncio.get_running_loop())
    return _current_plugin.set(plugin)


def reset_current_plugin(token: Any) -> None:
    _current_plugin.reset(token)


async def cancel_plugin_tasks(plugin: Any) -> None:
    tracked = getattr(plugin, "_tracked_tasks", None)
    if not isinstance(tracked, set):
        return
    pending = [task for task in tracked if not task.done()]
    for task in pending:
        task.cancel()
    if pending:
        await asyncio.gather(*pending, return_exceptions=True)
    tracked.clear()


def load_plugin(source_dir: str | Path, plugin_id: str) -> Any:
    """按包语义加载 `<source>/plugin.py` 并返回 `create_plugin()` 实例。"""
    source = Path(source_dir)
    plugin_file = source / "plugin.py"
    if not plugin_file.is_file():
        raise FileNotFoundError(f"插件缺少 plugin.py: {source}")
    install_sdk_modules()
    unload_plugin_modules(plugin_id)

    package_name = f"{PACKAGE_PREFIX}.{_sanitize(plugin_id)}"
    parent = sys.modules.get(PACKAGE_PREFIX)
    if parent is None:
        parent = types.ModuleType(PACKAGE_PREFIX)
        parent.__path__ = []  # type: ignore[attr-defined]
        sys.modules[PACKAGE_PREFIX] = parent

    package = types.ModuleType(package_name)
    package.__file__ = str(plugin_file)
    package.__path__ = [str(source)]  # type: ignore[attr-defined]
    package.__package__ = package_name
    sys.modules[package_name] = package

    module_name = f"{package_name}.plugin"
    spec = importlib.util.spec_from_file_location(module_name, plugin_file)
    if spec is None or spec.loader is None:
        raise ImportError(f"无法加载插件模块: {plugin_file}")
    module = importlib.util.module_from_spec(spec)
    module.__package__ = package_name
    sys.modules[module_name] = module
    spec.loader.exec_module(module)

    factory = getattr(module, "create_plugin", None)
    if not callable(factory):
        raise AttributeError("plugin.py 缺少 create_plugin()")
    plugin = factory()
    if plugin is None:
        raise ValueError("create_plugin() 返回空")
    if not isinstance(getattr(plugin, "_tracked_tasks", None), set):
        plugin._tracked_tasks = set()
    return plugin


def unload_plugin_modules(plugin_id: str) -> None:
    package_name = f"{PACKAGE_PREFIX}.{_sanitize(plugin_id)}"
    for name in [name for name in sys.modules if name == package_name or name.startswith(package_name + ".")]:
        sys.modules.pop(name, None)


def inspect_plugin(plugin: Any) -> tuple[list[dict[str, Any]], dict[str, tuple[str, Any]], list[dict[str, Any]], dict[str, Any]]:
    components, handlers = collect_components(plugin)
    providers, provider_handlers = collect_llm_providers(plugin)
    return components, handlers, providers, provider_handlers
