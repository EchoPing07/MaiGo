from __future__ import annotations

import asyncio

import grpc

from maigo_bridge.client import is_disconnect_error


def test_grpc_eof_and_cancel_are_disconnects() -> None:
    assert is_disconnect_error(None)
    assert is_disconnect_error(grpc.aio.EOF)
    assert is_disconnect_error(asyncio.CancelledError())


def test_real_failure_is_not_swallowed() -> None:
    assert not is_disconnect_error(RuntimeError("boom"))
