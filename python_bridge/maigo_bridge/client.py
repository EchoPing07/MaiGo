"""grpc.aio 双向流客户端：多路复用、心跳、断线重连与优雅取消。"""

from __future__ import annotations

import asyncio
import json
import logging
import time
import uuid
from typing import Any, Awaitable

import grpc

from .config import BridgeConfig
from .pb import bridge_pb2, bridge_pb2_grpc

LOGGER = logging.getLogger("maigo_bridge.client")
MAX_HOST_TIMEOUT_MS = (2**63 - 1) // 1_000_000  # Go time.Duration stores nanoseconds in an int64.


class BridgeRPCError(RuntimeError):
    def __init__(self, code: str, message: str, details: Any = None) -> None:
        super().__init__(message or code)
        self.code = code
        self.message = message
        self.details = details


class BridgeDisconnected(RuntimeError):
    pass


def _encode(payload: Any) -> bytes:
    return json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")


def _decode(raw: bytes) -> Any:
    if not raw:
        return {}
    return json.loads(raw.decode("utf-8"))


def is_disconnect_error(error: BaseException | None) -> bool:
    """grpc.aio.EOF 是哨兵对象，断线与取消都不应向上抛出。"""
    return error is None or error is grpc.aio.EOF or isinstance(error, asyncio.CancelledError)


class BridgeClient:
    def __init__(self, config: BridgeConfig, manager: Any) -> None:
        self.config = config
        self.manager = manager
        self.bridge_id = f"bridge-{uuid.uuid4().hex[:12]}"
        self._stop = asyncio.Event()
        self._ready = asyncio.Event()
        self._call: Any = None
        self._pending: dict[int, asyncio.Future[bridge_pb2.HostResponse]] = {}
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
        if self._call is not None:
            self._call.cancel()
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

    async def _serve_connection(self) -> None:
        channel = self._build_channel()
        stub = bridge_pb2_grpc.PluginBridgeServiceStub(channel)
        metadata = (("authorization", f"Bearer {self.config.token}"),)
        call = stub.Connect(metadata=metadata)
        self._call = call
        reader = asyncio.create_task(self._read_loop(call), name="maigo-bridge-reader")
        try:
            await self._hello(call)
            self._connected = True
            self._ready.set()
            beat = asyncio.create_task(self._heartbeat_loop(call), name="maigo-bridge-heartbeat")
            try:
                await self.manager.on_connected()
                done, _ = await asyncio.wait({reader, beat}, return_when=asyncio.FIRST_COMPLETED)
                for task in done:
                    error = task.exception()
                    if not is_disconnect_error(error):
                        raise error
            finally:
                beat.cancel()
                await asyncio.gather(beat, return_exceptions=True)
        finally:
            self._connected = False
            reader.cancel()
            await asyncio.gather(reader, return_exceptions=True)
            call.cancel()
            await self.manager.on_disconnected()
            self._call = None
            await channel.close()

    def _build_channel(self) -> grpc.aio.Channel:
        options = [
            ("grpc.max_receive_message_length", 32 * 1024 * 1024),
            ("grpc.max_send_message_length", 32 * 1024 * 1024),
            ("grpc.keepalive_time_ms", 20000),
            ("grpc.keepalive_timeout_ms", 10000),
            ("grpc.keepalive_permit_without_calls", 1),
        ]
        target = self.config.target
        if target.startswith("/") or target.endswith(".sock"):
            target = "unix://" + target
        if self.config.tls_ca:
            root = open(self.config.tls_ca, "rb").read()
            key = open(self.config.tls_key, "rb").read() if self.config.tls_key else None
            cert = open(self.config.tls_cert, "rb").read() if self.config.tls_cert else None
            credentials = grpc.ssl_channel_credentials(
                root_certificates=root, private_key=key, certificate_chain=cert
            )
            return grpc.aio.secure_channel(target, credentials, options=options)
        return grpc.aio.insecure_channel(target, options=options)

    async def _hello(self, call: Any) -> None:
        hello = bridge_pb2.BridgeHelloRequest(
            bridge_id=self.bridge_id,
            sdk_version=self.config.sdk_version,
            mode=self.config.mode,
            session_token=self.config.token,
            supports_file_proxy=self.config.supports_file_proxy,
            discovered_plugin_ids=self.manager.discovered_plugin_ids(),
        )
        response = await self._send(call, bridge_pb2.BridgeToHostFrame(hello=hello), self.config.request_timeout)
        payload = _decode(response.json_payload)
        if not payload.get("accepted", False):
            raise BridgeRPCError("E_HELLO_REJECTED", payload.get("reason") or "bridge.hello 被拒绝")

    async def _heartbeat_loop(self, call: Any) -> None:
        while not self._stop.is_set():
            try:
                await asyncio.wait_for(self._stop.wait(), self.config.heartbeat_interval)
                return
            except asyncio.TimeoutError:
                pass
            frame = bridge_pb2.BridgeToHostFrame(
                heartbeat=bridge_pb2.HeartbeatPayload(
                    uptime_ms=int((time.monotonic() - self._started_at) * 1000),
                    loaded_plugins=self.manager.active_plugin_ids(),
                )
            )
            try:
                await self._write(call, frame)
            except Exception:  # noqa: BLE001 - 读循环会感知断线
                return

    async def _read_loop(self, call: Any) -> None:
        while True:
            frame = await call.read()
            if frame is grpc.aio.EOF:
                raise BridgeDisconnected("Bridge 流已关闭")
            await self._dispatch_frame(call, frame)

    async def _dispatch_frame(self, call: Any, frame: bridge_pb2.HostToBridgeFrame) -> None:
        kind = frame.WhichOneof("body")
        if kind == "response":
            self._resolve(frame.request_id, frame.response)
            return
        if kind == "cancel":
            self._cancel_downstream(frame.cancel.target_request_id)
            return
        if kind == "heartbeat":
            return
        task = asyncio.create_task(self._handle_downstream(call, frame), name=f"bridge-downstream-{frame.request_id}")
        self._downstream[frame.request_id] = task
        task.add_done_callback(lambda _task, rid=frame.request_id: self._downstream.pop(rid, None))

    async def _handle_downstream(self, call: Any, frame: bridge_pb2.HostToBridgeFrame) -> None:
        timeout = frame.timeout_ms / 1000 if frame.timeout_ms > 0 else self.config.request_timeout
        try:
            payload = await asyncio.wait_for(self.manager.handle_downstream(frame), timeout)
            response = bridge_pb2.BridgeResponse(ok=True, json_payload=_encode(payload if payload is not None else {}))
        except asyncio.CancelledError:
            raise
        except BridgeRPCError as exc:
            response = bridge_pb2.BridgeResponse(
                ok=False,
                error=bridge_pb2.RpcError(code=exc.code, message=exc.message, details_json=_encode(exc.details or {})),
            )
        except asyncio.TimeoutError:
            response = bridge_pb2.BridgeResponse(
                ok=False, error=bridge_pb2.RpcError(code="E_TIMEOUT", message="插件处理超时")
            )
        except Exception as exc:  # noqa: BLE001 - 异常回传 Host
            response = bridge_pb2.BridgeResponse(
                ok=False, error=bridge_pb2.RpcError(code="E_PLUGIN_ERROR", message=str(exc))
            )
        outbound = bridge_pb2.BridgeToHostFrame(
            request_id=frame.request_id,
            plugin_id=frame.plugin_id,
            response=response,
        )
        try:
            await self._write(call, outbound)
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

    async def _write(self, call: Any, frame: bridge_pb2.BridgeToHostFrame) -> None:
        async with self._write_lock:
            await call.write(frame)

    async def _send(
        self, call: Any, frame: bridge_pb2.BridgeToHostFrame, timeout: float
    ) -> bridge_pb2.HostResponse:
        request_id = self._next_id()
        frame.request_id = request_id
        frame.timestamp_ms = int(time.time() * 1000)
        future: asyncio.Future[bridge_pb2.HostResponse] = asyncio.get_running_loop().create_future()
        self._pending[request_id] = future
        try:
            async with asyncio.timeout(timeout):
                await self._write(call, frame)
                return await future
        finally:
            self._pending.pop(request_id, None)

    def _resolve(self, request_id: int, response: bridge_pb2.HostResponse) -> None:
        future = self._pending.get(request_id)
        if future is not None and not future.done():
            future.set_result(response)

    def _fail_pending(self, message: str) -> None:
        for future in list(self._pending.values()):
            if not future.done():
                future.set_exception(BridgeDisconnected(message))
        self._pending.clear()

    async def _request(self, frame: bridge_pb2.BridgeToHostFrame, timeout: float | None = None) -> dict[str, Any]:
        call = self._call
        if call is None or not self._connected:
            raise BridgeDisconnected("Bridge 尚未连接主核")
        response = await self._send(call, frame, timeout or self.config.request_timeout)
        if not response.ok:
            error = response.error
            raise BridgeRPCError(
                error.code or "E_UNKNOWN",
                error.message or "主核请求失败",
                _decode(error.details_json) if error.details_json else None,
            )
        payload = _decode(response.json_payload)
        return payload if isinstance(payload, dict) else {"result": payload}

    async def _plugin_request(
        self, frame: bridge_pb2.BridgeToHostFrame, timeout_ms: int | None,
    ) -> dict[str, Any]:
        if timeout_ms is None:
            timeout_ms = int(self.config.request_timeout * 1000)
        try:
            timeout_ms = int(timeout_ms)
        except (TypeError, ValueError, OverflowError) as exc:
            raise ValueError(f"RPC timeout_ms 无效: {timeout_ms}") from exc
        if not 0 < timeout_ms <= MAX_HOST_TIMEOUT_MS:
            raise ValueError(f"RPC timeout_ms 超出有效范围: {timeout_ms}")
        frame.timeout_ms = timeout_ms
        return await self._request(frame, timeout_ms / 1000)

    async def cap_call(
        self, plugin_id: str, capability: str, args: dict[str, Any], *, timeout_ms: int | None = None,
    ) -> Any:
        payload = await self._plugin_request(
            bridge_pb2.BridgeToHostFrame(
                plugin_id=plugin_id,
                cap_call=bridge_pb2.CapCallRequest(capability=capability, args_json=_encode(args)),
            ),
            timeout_ms,
        )
        return payload.get("result")

    async def register_plugin(self, plugin_id: str, registration: dict[str, Any]) -> dict[str, Any]:
        return await self._request(
            bridge_pb2.BridgeToHostFrame(
                plugin_id=plugin_id,
                register_plugin=bridge_pb2.RegisterPluginRequest(registration_json=_encode(registration)),
            )
        )

    async def unregister_plugin(self, plugin_id: str, reason: str) -> dict[str, Any]:
        return await self._request(
            bridge_pb2.BridgeToHostFrame(
                plugin_id=plugin_id,
                unregister_plugin=bridge_pb2.UnregisterPluginRequest(reason=reason),
            )
        )

    async def bootstrap_plugin(
        self, plugin_id: str, plugin_version: str, plugin_type: str, capabilities: list[str]
    ) -> dict[str, Any]:
        return await self._request(
            bridge_pb2.BridgeToHostFrame(
                plugin_id=plugin_id,
                bootstrap_plugin=bridge_pb2.BootstrapPluginRequest(
                    plugin_version=plugin_version,
                    plugin_type=plugin_type,
                    capabilities_required=list(capabilities),
                ),
            )
        )

    async def route_message(
        self, plugin_id: str, payload: dict[str, Any], *, timeout_ms: int | None = None,
    ) -> dict[str, Any]:
        return await self._plugin_request(
            bridge_pb2.BridgeToHostFrame(
                plugin_id=plugin_id,
                route_message=bridge_pb2.RouteMessageRequest(payload_json=_encode(payload)),
            ),
            timeout_ms,
        )

    async def update_gateway_state(
        self, plugin_id: str, payload: dict[str, Any], *, timeout_ms: int | None = None,
    ) -> dict[str, Any]:
        return await self._plugin_request(
            bridge_pb2.BridgeToHostFrame(
                plugin_id=plugin_id,
                gateway_state_update=bridge_pb2.GatewayStateUpdateRequest(payload_json=_encode(payload)),
            ),
            timeout_ms,
        )

    async def report_status(self, plugin_id: str, status: str, reason: str = "") -> None:
        call = self._call
        if call is None:
            return
        try:
            await self._write(
                call,
                bridge_pb2.BridgeToHostFrame(
                    plugin_id=plugin_id,
                    plugin_status=bridge_pb2.PluginStatusEvent(status=status, reason=reason),
                ),
            )
        except Exception:  # noqa: BLE001 - 状态上报不阻断插件
            return

    async def send_log_batch(self, entries: list[dict[str, Any]]) -> None:
        call = self._call
        if call is None or not entries:
            return
        await self._write(
            call,
            bridge_pb2.BridgeToHostFrame(
                log_batch=bridge_pb2.LogBatchEvent(entries_json=_encode(entries)),
            ),
        )
