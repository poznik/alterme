"""Raw message storage and owner-only source settings."""

import asyncio
import logging
from contextlib import suppress
from pathlib import Path

from aiohttp import web
from alterme import Event, Module, Request
from psycopg import AsyncConnection
from psycopg.conninfo import make_conninfo

from pages import make_web_app
from reads import register_reads
from store import Store

log = logging.getLogger(__name__)


def create_app(
    *, dsn: str | None = None, data_dir: Path = Path("/data"), web_port: int | None = 8080
) -> Module:
    app = Module()
    store: Store
    ready = asyncio.Event()
    worker = None
    runner = None
    delayed = False

    async def publish_pending():
        nonlocal delayed
        while True:
            ready.clear()
            try:
                count = await store.flush_outbox(app)
                delayed = False
                if count:
                    continue
            except Exception as exc:
                delayed = True
                log.warning("outbox delayed (%s)", type(exc).__name__)
            with suppress(TimeoutError):
                await asyncio.wait_for(ready.wait(), timeout=5 if delayed else 60)

    @app.on_start
    async def start():
        nonlocal store, runner, worker
        connection = dsn
        if connection is None:
            fields = app.instance.database()
            connection = make_conninfo(
                host=fields["host"],
                port=fields["port"],
                dbname=fields["database"],
                user=fields["user"],
                password=fields["password"],
                connect_timeout=5,
            )
        store = Store(connection, data_dir)
        await store.migrate()
        if web_port is not None:
            site = make_web_app(store, app.instance.run / "proxy.key", ready.set)
            runner = web.AppRunner(site, access_log=None)
            await runner.setup()
            await web.TCPSite(runner, "0.0.0.0", web_port).start()  # noqa: S104
        worker = asyncio.create_task(publish_pending())

    @app.on_stop
    async def stop():
        if runner is not None:
            await runner.cleanup()
        if worker is not None:
            worker.cancel()
            with suppress(asyncio.CancelledError):
                await worker

    @app.rpc("raw.v1", "sources.check")
    async def check(req: Request):
        return await store.check_source(req.source, req.body)

    @app.rpc("raw.v1", "receipts.get")
    async def receipt(req: Request):
        return await store.get_receipt(req.source, req.body["event_id"])

    @app.event("raw.record.v1")
    async def record(event: Event):
        await store.ingest(event, app.files)
        ready.set()

    register_reads(app, lambda: store)

    @app.check("database")
    async def database():
        async with await AsyncConnection.connect(store.dsn) as conn:
            await conn.execute("SELECT id FROM sources LIMIT 1")
        return "ok"

    @app.check("volume")
    async def volume():
        return "ok" if (data_dir / "attachments").is_dir() else "failing"

    @app.check("outbox")
    async def notifications():
        return ("degraded", "Задерживается отправка уведомлений") if delayed else "ok"

    @app.on_restored
    async def restored():
        ready.set()

    return app


if __name__ == "__main__":
    create_app().run()
