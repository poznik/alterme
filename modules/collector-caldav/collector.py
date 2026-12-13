"""Collect events of one CalDAV account. Only the source and receipt APIs are available."""
# ruff: noqa: RUF001 -- Russian health messages use Cyrillic letters.

import asyncio
import hashlib
import json
from contextlib import suppress
from pathlib import Path

import aiohttp
from alterme import Module

from caldav_client import Client, ServerError, check_url
from sync_calendar import Sync


def create_app(*, data_dir: Path = Path("/data")) -> Module:
    app = Module()
    wake = asyncio.Event()
    worker = None
    sync = None
    health = ("degraded", "Ожидается первая проверка календаря")

    async def run(url, login, password, interval):
        nonlocal health
        while True:
            wake.clear()
            client = Client(url, login, password)
            try:
                issues = await sync.poll(client)
                health = ("degraded", issues[0]) if issues else ("ok", "")
            except aiohttp.ClientResponseError:
                health = ("degraded", "Сервер календаря отклонил запрос")
            except (aiohttp.ClientError, TimeoutError, OSError):
                health = ("degraded", "Связь с сервером календаря прервана. Сбор повторится")
            except ServerError:
                health = ("degraded", "Сервер календаря ответил неожиданно. Проверьте адрес и вход")
            except Exception:
                # Neither server answers nor exception text belong in the health stream.
                health = ("degraded", "Сверка календаря не завершена. Сбор повторится")
            finally:
                await client.close()
            if wake.is_set():
                health = ("degraded", "Ожидается сверка после восстановления")
            with suppress(TimeoutError):
                await asyncio.wait_for(wake.wait(), timeout=interval)

    @app.on_start
    async def start():
        nonlocal worker, sync, health
        config = app.config
        url = config["url"]
        try:
            check_url(url)
        except ValueError:
            health = ("failing", "Адрес календаря должен начинаться с https://")
            return
        try:
            login = app.instance.secret("login")
            password = app.instance.secret("password")
            if not login or not password:
                raise ValueError
        except (FileNotFoundError, ValueError):
            health = ("failing", "Задайте логин и пароль календаря")
            return
        data_dir.mkdir(parents=True, exist_ok=True)
        identity = json.dumps([app.instance.name, url.rstrip("/").lower(), login]).encode()
        try:
            sync = Sync(
                app, data_dir / "calendar.sqlite", identity=hashlib.sha256(identity).hexdigest()
            )
        except ValueError:
            health = ("failing", "Для другой учётной записи создайте отдельный экземпляр сборщика")
            return
        worker = asyncio.create_task(run(url, login, password, config.get("poll_seconds", 300)))

    @app.on_config
    async def configure(config):
        wake.set()

    @app.on_restored
    async def restored():
        if sync is None:
            raise RuntimeError("calendar state unavailable")
        sync.request_restore(app.restore_id or "legacy")
        wake.set()

    @app.check("calendar")
    async def check():
        return health

    @app.on_stop
    async def stop():
        if worker is not None:
            worker.cancel()
            with suppress(asyncio.CancelledError):
                await worker
        if sync is not None:
            sync.close()

    return app


if __name__ == "__main__":
    create_app().run()
