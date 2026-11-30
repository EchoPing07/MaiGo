from __future__ import annotations

from pathlib import Path

import pytest

from maigo_bridge.sdk_compat import loader

FIXTURE_PLUGIN = Path(__file__).parent / "fixtures" / "sample_plugin"
FIXTURE_PLUGIN_ID = "test.python-bridge-sample"


@pytest.fixture(autouse=True)
def sdk_modules() -> None:
    loader.install_sdk_modules()
