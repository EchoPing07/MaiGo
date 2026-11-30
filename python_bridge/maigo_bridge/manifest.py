"""`_manifest.json` 读取与依赖提取。"""

from __future__ import annotations

import json
import platform
import sys
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any


class ManifestError(ValueError):
    pass


@dataclass(slots=True)
class Manifest:
    plugin_id: str
    version: str
    name: str
    description: str
    author: str
    dependencies: list[dict[str, Any]] = field(default_factory=list)
    capabilities: list[str] = field(default_factory=list)
    plugin_dependencies: list[str] = field(default_factory=list)
    config_reload_subscriptions: list[str] = field(default_factory=list)
    sdk_min_version: str = ""
    sdk_max_version: str = ""
    raw: dict[str, Any] = field(default_factory=dict)

    def python_requirements(self) -> list[str]:
        requirements: list[str] = []
        for item in self.dependencies:
            if not isinstance(item, dict):
                continue
            if str(item.get("type", "")).strip() != "python_package":
                continue
            name = str(item.get("name", "")).strip()
            if not name:
                continue
            version_spec = str(item.get("version_spec") or item.get("version") or "").strip()
            requirements.append(f"{name}{version_spec}")
        return requirements


def load_manifest(plugin_dir: Path) -> Manifest:
    path = plugin_dir / "_manifest.json"
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except OSError as exc:
        raise ManifestError(f"读取清单失败: {exc}") from exc
    except json.JSONDecodeError as exc:
        raise ManifestError(f"清单不是合法 JSON: {exc}") from exc
    if not isinstance(raw, dict):
        raise ManifestError("清单根节点必须是对象")
    plugin_id = str(raw.get("id", "")).strip()
    version = str(raw.get("version", "")).strip()
    if not plugin_id:
        raise ManifestError("清单缺少 id")
    if not version:
        raise ManifestError("清单缺少 version")
    author = raw.get("author")
    if isinstance(author, dict):
        author_name = str(author.get("name", "")).strip()
    else:
        author_name = str(author or "").strip()
    sdk = raw.get("sdk") if isinstance(raw.get("sdk"), dict) else {}
    dependencies = [item for item in raw.get("dependencies", []) if isinstance(item, dict)]
    return Manifest(
        plugin_id=plugin_id,
        version=version,
        name=str(raw.get("name") or plugin_id).strip(),
        description=str(raw.get("description") or "").strip(),
        author=author_name,
        dependencies=dependencies,
        capabilities=_string_list(raw.get("capabilities")),
        plugin_dependencies=_string_list(raw.get("plugin_dependencies")),
        config_reload_subscriptions=_string_list(raw.get("config_reload_subscriptions")),
        sdk_min_version=str(sdk.get("min_version", "")).strip(),
        sdk_max_version=str(sdk.get("max_version", "")).strip(),
        raw=raw,
    )


def _string_list(value: Any) -> list[str]:
    if not isinstance(value, list):
        return []
    out: list[str] = []
    for item in value:
        text = str(item).strip()
        if text and text not in out:
            out.append(text)
    return out


def go_native_binary(plugin_dir: Path) -> Path | None:
    """返回当前平台可执行的 go_native 产物；存在即跳过 Python 加载。"""
    machine = platform.machine().lower()
    arch = {
        "x86_64": "amd64",
        "amd64": "amd64",
        "aarch64": "arm64",
        "arm64": "arm64",
    }.get(machine, machine)
    goos = {"linux": "linux", "darwin": "darwin", "win32": "windows"}.get(sys.platform, sys.platform)
    name = "plugin.exe" if goos == "windows" else "plugin"
    candidate = plugin_dir / "bin" / f"{goos}-{arch}" / name
    return candidate if candidate.is_file() else None


def looks_like_python_plugin(plugin_dir: Path) -> bool:
    if not plugin_dir.is_dir() or plugin_dir.name.startswith("."):
        return False
    if not (plugin_dir / "_manifest.json").is_file():
        return False
    if not (plugin_dir / "plugin.py").is_file():
        return False
    if go_native_binary(plugin_dir) is not None:
        return False
    return True
