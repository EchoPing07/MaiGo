"""基于 uv 的插件第三方依赖管理（共享 Bridge venv）。"""

from __future__ import annotations

import asyncio
import importlib.metadata
import os
import shutil
import sys
from dataclasses import dataclass

from packaging.requirements import InvalidRequirement, Requirement
from packaging.version import InvalidVersion, Version

from .config import SDK_CONTRACT_VERSION
from .manifest import Manifest


class DependencyError(RuntimeError):
    """单个插件的依赖安装失败；不影响其他插件。"""


@dataclass(slots=True)
class DependencyPlan:
    satisfied: list[str]
    missing: list[str]


def _satisfied(requirement: str) -> bool:
    try:
        parsed = Requirement(requirement)
    except InvalidRequirement:
        return False
    try:
        installed = importlib.metadata.version(parsed.name)
    except importlib.metadata.PackageNotFoundError:
        return False
    try:
        return parsed.specifier.contains(Version(installed), prereleases=True)
    except InvalidVersion:
        return False


def plan_dependencies(manifest: Manifest) -> DependencyPlan:
    requirements = manifest.python_requirements()
    missing = [item for item in requirements if not _satisfied(item)]
    satisfied = [item for item in requirements if item not in missing]
    return DependencyPlan(satisfied=satisfied, missing=missing)


class DependencyManager:
    def __init__(self, *, enabled: bool = True, uv_bin: str | None = None, timeout: float = 900.0) -> None:
        self.enabled = enabled
        self.uv_bin = uv_bin or os.environ.get("MAIGO_UV_BIN") or shutil.which("uv")
        self.timeout = timeout

    async def ensure(self, manifest: Manifest) -> DependencyPlan:
        plan = plan_dependencies(manifest)
        if not plan.missing:
            return plan
        if not self.enabled:
            raise DependencyError(
                f"插件 {manifest.plugin_id} 缺少依赖 {', '.join(plan.missing)}，依赖安装已禁用"
            )
        await self._install(manifest, plan.missing)
        return plan

    async def _install(self, manifest: Manifest, requirements: list[str]) -> None:
        if not self.uv_bin:
            raise DependencyError("未找到 uv，可设置 MAIGO_UV_BIN 或预先安装插件依赖")
        command = [self.uv_bin, "pip", "install", "--python", sys.executable, "--constraints", "-", *requirements]
        try:
            process = await asyncio.create_subprocess_exec(
                *command,
                stdin=asyncio.subprocess.PIPE,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.STDOUT,
            )
        except OSError as exc:
            raise DependencyError(f"启动 uv 失败: {exc}") from exc
        try:
            constraint = f"maibot-plugin-sdk=={SDK_CONTRACT_VERSION}\n".encode()
            output, _ = await asyncio.wait_for(process.communicate(constraint), timeout=self.timeout)
        except asyncio.TimeoutError as exc:
            process.kill()
            await process.wait()
            raise DependencyError(f"插件 {manifest.plugin_id} 依赖安装超时") from exc
        if process.returncode != 0:
            tail = output.decode("utf-8", "replace").strip().splitlines()[-20:]
            raise DependencyError(
                f"插件 {manifest.plugin_id} 依赖安装失败（uv 退出码 {process.returncode}）：" + "\n".join(tail)
            )
