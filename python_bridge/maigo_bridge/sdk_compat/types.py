"""Bridge extensions for public MaiBot SDK types."""

from __future__ import annotations

from typing import Any

from maibot_sdk.types import ToolParameterInfo as SDKToolParameterInfo, ToolParamType


class ToolParameterInfo(SDKToolParameterInfo):
    def __init__(
        self,
        name: str,
        param_type: ToolParamType | str = ToolParamType.STRING,
        description: str = "",
        required: bool = True,
        default: Any = None,
        enum: list[Any] | None = None,
        **kwargs: Any,
    ) -> None:
        if enum is not None:
            kwargs.setdefault("enum_values", enum)
        super().__init__(
            name=name, param_type=param_type, description=description, required=required, default=default, **kwargs,
        )

    @property
    def enum(self) -> list[Any] | None:
        return self.enum_values
