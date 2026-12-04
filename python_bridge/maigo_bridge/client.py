"""轻量级双向帧客户端（UDS / TCP+TLS）：多路复用、心跳、断线重连与优雅取消。"""

from __future__ import annotations

import asyncio
import json
import logging
import ssl
import struct
import time
import urllib.parse
import uuid
from typing import Any, Awaitable

from .config import BridgeConfig

LOGGER = logging.getLogger("maigo_bridge.client")
MAX_HOST_TIMEOUT_MS = (2**63 - 1) // 1_000_000  # Go time.Duration stores nanoseconds in an int64.
MAX_FRAME_BYTES = 32 * 1024 * 1024
_FRAME_HEADER = struct.Struct("!I")


class BridgeRPCError(RuntimeError):
    def __init__(self, code: str, message: str, details: Any = None) -> None:
        super().__init__(message or code)
        self.code = code
        self.message = message
        self.details = details


class BridgeDisconnected(RuntimeError):
    pass


def _encode_frame(frame: dict[str, Any]) -> bytes:
    raw = json.dumps(frame, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    if not raw or len(raw) > MAX_FRAME_BYTES:
        raise ValueError(f"Bridge 帧长度超出限制: {len(raw)}")
    return _FRAME_HEADER.pack(len(raw)) + raw


def is_disconnect_error(error: BaseException | None) -> bool:
    return error is None or isinstance(
        error,
        (BridgeDisconnected, EOFError, ConnectionError, asyncio.IncompleteReadError, asyncio.CancelledError),
    )


def _parse_tcp_target(target: str) -> tuple[str, int]:
    parsed = urllib.parse.urlsplit("//" + target)
    if not parsed.hostname or parsed.port is None:
        raise ValueError(f"无效的 Bridge 目标地址: {target}")
    return parsed.hostname, parsed.port


class BridgeClient:
    def __init__(self, config: BridgeConfig, manager: Any) -> None:
        self.config = config
        self.manager = manager
        self.bridge_id = f"bridge-{uuid.uuid4().hex[:12]}"
        self._stop = asyncio.Event()
        self._ready = asyncio.Event()
        self._writer: asyncio.StreamWriter | None = None
        self._pending: dict[int, asyncio.Future[dict[str, Any]]] = {}
        self._downstream: dict[int, asyncio.Task[None]] = {}
        self._write_lock = asyncio.Lock()
        self._request_id = 0
        self._started_at = time.monotonic()
        self._run_task: asyncio.Task[None] | None = None
        self._connected = False

    # ---- 生命周期 ----

    def start(self) -> asyncio.Task[None]:
        self._run_task = asyncio.create_task(self._run(), name="maigo-bridge-client")
        return self._run_task

    async def stop(self) -> None:
        self._stop.set()
        writer = self._writer
        if writer is not None:
            try:
                writer.close()
            except OSError:
                pass
        if self._run_task is not None:
            try:
                await self._run_task
            except asyncio.CancelledError:
                pass

    def wait_ready(self, timeout: float | None = None) -> Awaitable[None]:
        return asyncio.wait_for(self._ready.wait(), timeout)

    @property
    def connected(self) -> bool:
        return self._connected

    # ---- 连接与重连 ----

    async def _run(self) -> None:
        backoff = 1.0
        while not self._stop.is_set():
            try:
                await self._serve_connection()
                backoff = 1.0
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001 - 断线统一走退避
                if not self._stop.is_set():
                    LOGGER.warning("Bridge 连接中断：%s", exc)
            finally:
                self._connected = False
                self._ready.clear()
                self._fail_pending("Bridge 连接已断开")
            if self._stop.is_set():
                break
            delay = min(backoff, 30.0)
            LOGGER.info("%.1fs 后重连主核", delay)
            try:
                await asyncio.wait_for(self._stop.wait(), delay)
            except asyncio.TimeoutError:
                pass
            backoff = min(backoff * 2, 30.0)

    async def _open_stream(self) -> tuple[asyncio.StreamReader, asyncio.StreamWriter]:
        target = self.config.target.strip()
        if target.startswith("unix://") or target.startswith("/") or target.endswith(".sock"):
            path = target[len("unix://") :] if target.startswith("unix://") else target
            return await asyncio.open_unix_connection(path, limit=MAX_FRAME_BYTES)
        host, port = _parse_tcp_target(target)
        ssl_ctx: ssl.SSLContext | None = None
        if self.config.tls_ca:
            ssl_ctx = ssl.create_default_context(ssl.Purpose.SERVER_AUTH, cafile=self.config.tls_ca)
            if self.config.tls_cert and self.config.tls_key:
                ssl_ctx.load_cert_chain(certfile=self.config.tls_cert, keyfile=self.config.tls_key)
        return await asyncio.open_connection(host, port, ssl=ssl_ctx, limit=MAX_FRAME_BYTES)

    async def _serve_connection(self) -> None:
        reader, writer = await self._open_stream()
        self._writer = writer
        read_task = asyncio.create_task(self._read_loop(reader, writer), name="maigo-bridge-reader")
        try:
            await self._hello(writer)
            self._connected = True
            self._ready.set()
            beat = asyncio.create_task(self._heartbeat_loop(writer), name="maigo-bridge-heartbeat")
            try:
                await self.manager.on_connected()
                done, _ = await asyncio.wait({read_task, beat}, return_when=asyncio.FIRST_COMPLETED)
                for task in done:
                    error = task.exception()
                    if not is_disconnect_error(error):
                        raise error
            finally:
                beat.cancel()
                await asyncio.gather(beat, return_exceptions=True)
        finally:
            self._connected = False
            read_task.cancel()
            await asyncio.gather(read_task, return_exceptions=True)
            for task in list(self._downstream.values()):
                if not task.done():
                    task.cancel()
            if self._downstream:
                await asyncio.gather(*self._downstream.values(), return_exceptions=True)
            self._downstream.clear()
            await self.manager.on_disconnected()
            self._writer = None
            try:
                writer.close()
                await writer.wait_closed()
            except OSError:
                pass

    async def _hello(self, writer: asyncio.StreamWriter) -> None:
        frame = {
            "kind": "hello",
            "hello": {
                "bridge_id": self.bridge_id,
                "sdk_version": self.config.sdk_version,
                "mode": self.config.mode,
                "session_token": self.config.token,
                "supports_file_proxy": self.config.supports_file_proxy,
                "discovered_plugin_ids": self.manager.discovered_plugin_ids(),
            },
        }
        response = await self._send(writer, frame, self.config.request_timeout)
        payload = response.get("json_payload")
        if not isinstance(payload, dict) or not payload.get("accepted", False):
            reason = payload.get("reason") if isinstance(payload, dict) else None
            raise BridgeRPCError("E_HELLO_REJECTED", reason or "bridge.hello 被拒绝")

    async def _heartbeat_loop(self, writer: asyncio.StreamWriter) -> None:
        while not self._stop.is_set():
            try:
                await asyncio.wait_for(self._stop.wait(), self.config.heartbeat_interval)
                return
            except asyncio.TimeoutError:
                pass
            frame = {
                "kind": "heartbeat",
                "timestamp_ms": int(time.time() * 1000),
                "heartbeat": {
                    "uptime_ms": int((time.monotonic() - self._started_at) * 1000),
                    "loaded_plugins": self.manager.active_plugin_ids(),
                },
            }
            try:
                await self._write(writer, frame)
            except Exception:  # noqa: BLE001 - 读循环会感知断线
                return

    async def _read_loop(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        while True:
            try:
                header = await reader.readexactly(4)
                (size,) = _FRAME_HEADER.unpack(header)
                if size == 0 or size > MAX_FRAME_BYTES:
                    raise BridgeDisconnected(f"Bridge 帧长度非法: {size}")
                raw = await reader.readexactly(size)
            except asyncio.IncompleteReadError as exc:
                raise BridgeDisconnected("Bridge 流已关闭") from exc
            frame = json.loads(raw.decode("utf-8"))
            if not isinstance(frame, dict):
                continue
            await self._dispatch_frame(writer, frame)

    async def _dispatch_frame(self, writer: asyncio.StreamWriter, frame: dict[str, Any]) -> None:
        kind = frame.get("kind", "")
        request_id = int(frame.get("request_id") or 0)
        if kind == "response":
            response = frame.get("response")
            if isinstance(response, dict):
                self._resolve(request_id, response)
            return
        if kind == "cancel":
            cancel = frame.get("cancel") or {}
            self._cancel_downstream(int(cancel.get("target_request_id") or 0))
            return
        if kind == "heartbeat":
            return
        task = asyncio.create_task(self._handle_downstream(writer, frame), name=f"bridge-downstream-{request_id}")
        self._downstream[request_id] = task
        task.add_done_callback(lambda _task, rid=request_id: self._downstream.pop(rid, None))

    async def _handle_downstream(self, writer: asyncio.StreamWriter, frame: dict[str, Any]) -> None:
        timeout_ms = int(frame.get("timeout_ms") or 0)
        timeout = timeout_ms / 1000 if timeout_ms > 0 else self.config.request_timeout
        try:
            payload = await asyncio.wait_for(self.manager.handle_downstream(frame), timeout)
            response: dict[str, Any] = {"ok": True, "json_payload": payload if payload is not None else {}}
        except asyncio.CancelledError:
            raise
        except BridgeRPCError as exc:
            response = {
                "ok": False,
                "error": {"code": exc.code, "message": exc.message, "details": exc.details or {}},
            }
        except asyncio.TimeoutError:
            response = {"ok": False, "error": {"code": "E_TIMEOUT", "message": "插件处理超时"}}
        except Exception as exc:  # noqa: BLE001 - 异常回传 Host
            response = {"ok": False, "error": {"code": "E_PLUGIN_ERROR", "message": str(exc)}}
        outbound = {
            "request_id": int(frame.get("request_id") or 0),
            "plugin_id": frame.get("plugin_id") or "",
            "timestamp_ms": int(time.time() * 1000),
            "kind": "response",
            "response": response,
        }
        try:
            await self._write(writer, outbound)
        except Exception:  # noqa: BLE001 - 读循环负责断线处理
            return

    def _cancel_downstream(self, request_id: int) -> None:
        task = self._downstream.pop(request_id, None)
        if task is not None and not task.done():
            task.cancel()

    # ---- 上行请求 ----

    def _next_id(self) -> int:
        self._request_id += 1
        return self._request_id

    async def _write(self, writer: asyncio.StreamWriter, frame: dict[str, Any]) -> None:
        encoded = _encode_frame(frame)
        async with self._write_lock:
            writer.write(encoded)
            await writer.drain()

    async def _send(
        self, writer: asyncio.StreamWriter, frame: dict[str, Any], timeout: float
    ) -> dict[str, Any]:
        request_id = self._next_id()
        frame["request_id"] = request_id
        frame["timestamp_ms"] = int(time.time() * 1000)
        future: asyncio.Future[dict[str, Any]] = asyncio.get_running_loop().create_future()
        self._pending[request_id] = future
        try:
            async with asyncio.timeout(timeout):
                await self._write(writer, frame)
                return await future
        finally:
            self._pending.pop(request_id, None)

    def _resolve(self, request_id: int, response: dict[str, Any]) -> None:
        future = self._pending.get(request_id)
        if future is not None and not future.done():
            future.set_result(response)

    def _fail_pending(self, message: str) -> None:
        for future in list(self._pending.values()):
            if not future.done():
                future.set_exception(BridgeDisconnected(message))
        self._pending.clear()

    async def _request(self, frame: dict[str, Any], timeout: float | None = None) -> dict[str, Any]:
        writer = self._writer
        if writer is None or not self._connected:
            raise BridgeDisconnected("Bridge 尚未连接主核")
        response = await self._send(writer, frame, timeout or self.config.request_timeout)
        if not response.get("ok", False):
            error = response.get("error") or {}
            raise BridgeRPCError(
                error.get("code") or "E_UNKNOWN",
                error.get("message") or "主核请求失败",
                error.get("details"),
            )
        payload = response.get("json_payload")
        if payload is None:
            return {}
        return payload if isinstance(payload, dict) else {"result": payload}

    async def _plugin_request(
        self, frame: dict[str, Any], timeout_ms: int | None,
    ) -> dict[str, Any]:
        if timeout_ms is None:
            timeout_ms = int(self.config.request_timeout * 1000)
        try:
            timeout_ms = int(timeout_ms)
        except (TypeError, ValueError, OverflowError) as exc:
            raise ValueError(f"RPC timeout_ms 无效: {timeout_ms}") from exc
        if not 0 < timeout_ms <= MAX_HOST_TIMEOUT_MS:
            raise ValueError(f"RPC timeout_ms 超出有效范围: {timeout_ms}")
        frame["timeout_ms"] = timeout_ms
        return await self._request(frame, timeout_ms / 1000)

    async def cap_call(
        self, plugin_id: str, capability: str, args: dict[str, Any], *, timeout_ms: int | None = None,
    ) -> Any:
        payload = await self._plugin_request(
            {
                "plugin_id": plugin_id,
                "kind": "cap_call",
                "cap_call": {"capability": capability, "args": args},
            },
            timeout_ms,
        )
        return payload.get("result")

    async def register_plugin(self, plugin_id: str, registration: dict[str, Any]) -> dict[str, Any]:
        return await self._request(
            {
                "plugin_id": plugin_id,
                "kind": "register_plugin",
                "register_plugin": {"registration": registration},
            }
        )

    async def unregister_plugin(self, plugin_id: str, reason: str) -> dict[str, Any]:
        return await self._request(
            {
                "plugin_id": plugin_id,
                "kind": "unregister_plugin",
                "unregister_plugin": {"reason": reason},
            }
        )

    async def bootstrap_plugin(
        self, plugin_id: str, plugin_version: str, plugin_type: str, capabilities: list[str]
    ) -> dict[str, Any]:
        return await self._request(
            {
                "plugin_id": plugin_id,
                "kind": "bootstrap_plugin",
                "bootstrap_plugin": {
                    "plugin_version": plugin_version,
                    "plugin_type": plugin_type,
                    "capabilities_required": list(capabilities),
                },
            }
        )

    async def route_message(
        self, plugin_id: str, payload: dict[str, Any], *, timeout_ms: int | None = None,
    ) -> dict[str, Any]:
        return await self._plugin_request(
            {
                "plugin_id": plugin_id,
                "kind": "route_message",
                "route_message": {"payload": payload},
            },
            timeout_ms,
        )

    async def update_gateway_state(
        self, plugin_id: str, payload: dict[str, Any], *, timeout_ms: int | None = None,
    ) -> dict[str, Any]:
        return await self._plugin_request(
            {
                "plugin_id": plugin_id,
                "kind": "gateway_state_update",
                "gateway_state_update": {"payload": payload},
            },
            timeout_ms,
        )

    async def report_status(self, plugin_id: str, status: str, reason: str = "") -> None:
        writer = self._writer
        if writer is None:
            return
        try:
            await self._write(
                writer,
                {
                    "plugin_id": plugin_id,
                    "timestamp_ms": int(time.time() * 1000),
                    "kind": "plugin_status",
                    "plugin_status": {"status": status, "reason": reason},
                },
            )
        except Exception:  # noqa: BLE001 - 状态上报不阻断插件
            return

    async def send_log_batch(self, entries: list[dict[str, Any]]) -> None:
        writer = self._writer
        if writer is None or not entries:
            return
        await self._write(
            writer,
            {
                "timestamp_ms": int(time.time() * 1000),
                "kind": "log_batch",
                "log_batch": {"entries": entries},
            },
        )
