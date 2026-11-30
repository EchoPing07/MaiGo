from __future__ import annotations

from typing import ClassVar, Literal

from maibot_sdk import Field, PluginConfigBase


class PluginSection(PluginConfigBase):
    __ui_label__: ClassVar[str] = "插件"
    enabled: bool = Field(default=True, description="是否启用插件")
    config_version: str = Field(default="1.0.0", description="配置版本")


class SampleSection(PluginConfigBase):
    __ui_label__: ClassVar[str] = "示例"
    message: str = Field(default="hello", description="示例文本")
    count: int = Field(default=3, ge=1, description="计数")
    mode: Literal["a", "b"] = Field(default="a", description="模式")


class SampleConfig(PluginConfigBase):
    plugin: PluginSection = Field(default_factory=PluginSection)
    sample: SampleSection = Field(default_factory=SampleSection)
