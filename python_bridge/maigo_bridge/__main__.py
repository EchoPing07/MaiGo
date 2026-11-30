"""`python -m maigo_bridge` / `maigo-bridge` 入口。"""

from __future__ import annotations

import asyncio
import logging
import signal
import sys

from .client import BridgeClient
from .config import ConfigError, load_config
from .manager import PluginManager


def _install_signal_handlers(loop: asyncio.AbstractEventLoop, stop: asyncio.Event) -> None:
    for sig in (signal.SIGINT, signal.SIGTERM):
        try:
            loop.add_signal_handler(sig, stop.set)
        except (NotImplementedError, RuntimeError):
            signal.signal(sig, lambda *_args: loop.call_soon_threadsafe(stop.set))


async def _run() -> int:
    config = load_config()
    logging.basicConfig(
        level=getattr(logging, config.log_level, logging.INFO),
        format="%(asctime)s %(levelname)s %(name)s %(message)s",
        stream=sys.stderr,
    )
    manager = PluginManager(config)
    manager.discover()
    client = BridgeClient(config, manager)
    manager.attach_client(client)
    manager.install_log_handler()

    loop = asyncio.get_running_loop()
    stop = asyncio.Event()
    _install_signal_handlers(loop, stop)

    run_task = client.start()
    shutdown_task = asyncio.create_task(manager.shutdown_requested.wait(), name="maigo-bridge-shutdown")
    stop_task = asyncio.create_task(stop.wait(), name="maigo-bridge-stop")
    try:
        await asyncio.wait({run_task, shutdown_task, stop_task}, return_when=asyncio.FIRST_COMPLETED)
    finally:
        stop.set()
        await client.stop()
        await manager.shutdown()
        for task in (shutdown_task, stop_task):
            task.cancel()
        await asyncio.gather(shutdown_task, stop_task, return_exceptions=True)
    return 0


def main() -> int:
    try:
        return asyncio.run(_run())
    except ConfigError as exc:
        print(f"python_bridge 配置错误: {exc}", file=sys.stderr)
        return 2
    except KeyboardInterrupt:
        return 0


if __name__ == "__main__":
    raise SystemExit(main())
