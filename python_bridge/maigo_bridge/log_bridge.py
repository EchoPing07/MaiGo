"""把 Python logging 批量聚合为 `LogBatchEvent` 上报 Host。"""

from __future__ import annotations

import asyncio
import logging
import traceback
from typing import Any, Awaitable, Callable

LogSender = Callable[[list[dict[str, Any]]], Awaitable[None]]
PluginResolver = Callable[[str], str]


def _entry(record: logging.LogRecord, plugin_id: str) -> dict[str, Any]:
    exception_text = ""
    if record.exc_info:
        exception_text = "".join(traceback.format_exception(*record.exc_info)).strip()
    return {
        "timestamp_ms": int(record.created * 1000),
        "level": int(record.levelno),
        "logger_name": plugin_id or record.name,
        "message": record.getMessage(),
        "exception_text": exception_text,
        "log_color_in_hex": None,
    }


class BridgeLogHandler(logging.Handler):
    def __init__(
        self,
        sender: LogSender,
        resolver: PluginResolver,
        *,
        batch_size: int = 100,
        flush_interval: float = 0.25,
        loop: asyncio.AbstractEventLoop | None = None,
    ) -> None:
        super().__init__(level=logging.INFO)
        self._sender = sender
        self._resolver = resolver
        self._batch_size = max(1, batch_size)
        self._flush_interval = max(0.05, flush_interval)
        self._loop = loop
        self._buffer: list[dict[str, Any]] = []
        self._flush_task: asyncio.Task[None] | None = None
        self._closed = False

    def bind_loop(self, loop: asyncio.AbstractEventLoop) -> None:
        self._loop = loop

    def emit(self, record: logging.LogRecord) -> None:
        try:
            plugin_id = self._resolver(record.name)
            self._buffer.append(_entry(record, plugin_id))
        except Exception:  # noqa: BLE001 - 日志失败不能影响插件
            return
        if len(self._buffer) >= self._batch_size:
            self._schedule(0.0)
        else:
            self._schedule(self._flush_interval)

    def _schedule(self, delay: float) -> None:
        loop = self._loop
        if loop is None or loop.is_closed() or self._closed:
            return
        try:
            running = asyncio.get_running_loop()
        except RuntimeError:
            running = None
        if running is loop:
            if self._flush_task is None or self._flush_task.done():
                self._flush_task = loop.create_task(self._flush_after(delay))
        else:
            loop.call_soon_threadsafe(self._schedule, delay)

    async def _flush_after(self, delay: float) -> None:
        if delay > 0:
            await asyncio.sleep(delay)
        await self.flush()

    async def flush(self) -> None:
        if not self._buffer:
            return
        batch = self._buffer
        self._buffer = []
        try:
            await self._sender(batch)
        except Exception:  # noqa: BLE001 - Host 断线时丢弃本批
            return

    async def aclose(self) -> None:
        self._closed = True
        if self._flush_task is not None and not self._flush_task.done():
            self._flush_task.cancel()
            try:
                await self._flush_task
            except asyncio.CancelledError:
                pass
        await self.flush()
