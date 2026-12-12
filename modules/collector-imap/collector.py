"""Poll a single IMAP account. Only the source and receipt APIs are available."""
# ruff: noqa: RUF001 -- Russian health messages use Cyrillic letters.

import asyncio
import hashlib
import imaplib
import json
import ssl
from contextlib import suppress
from pathlib import Path

from alterme import Module

from mailbox_client import Mailbox
from sync_mail import Sync


def create_app(*, data_dir: Path = Path("/data")) -> Module:
    app = Module()
    wake = asyncio.Event()
    worker = None
    sync = None
    health = ("degraded", "Ожидается первая проверка почты")

    async def run(host, port, login, password, limit, interval):
        nonlocal health
        while True:
            wake.clear()
            try:
                mailbox = await asyncio.to_thread(
                    Mailbox.connect,
                    host,
                    port,
                    login,
                    password,
                    max_bytes=limit,
                )
                try:
                    issues = await sync.poll(mailbox)
                finally:
                    await asyncio.to_thread(mailbox.close)
                health = ("degraded", issues[0]) if issues else ("ok", "")
            except ssl.SSLCertVerificationError:
                health = ("failing", "Не удалось проверить сертификат сервера IMAP")
            except (OSError, imaplib.IMAP4.error):
                health = ("degraded", "Связь с IMAP прервана. Сбор повторится автоматически")
            except Exception:
                # Neither protocol responses nor exception text belong in the health stream.
                health = ("degraded", "Сверка почты не завершена. Сбор повторится автоматически")
            if wake.is_set():
                health = ("degraded", "Ожидается сверка после восстановления")
            with suppress(TimeoutError):
                await asyncio.wait_for(wake.wait(), timeout=interval)

    @app.on_start
    async def start():
        nonlocal worker, sync, health
        config = app.config
        host, port = config["host"], config.get("port", 993)
        try:
            login = app.instance.secret("login")
            password = app.instance.secret("password")
            if not login or not password:
                raise ValueError
        except (FileNotFoundError, ValueError):
            health = ("failing", "Задайте логин и пароль IMAP")
            return
        identity = json.dumps([app.instance.name, host.lower(), port, login]).encode()
        try:
            sync = Sync(
                app,
                data_dir / "mail.sqlite",
                bucket="in-" + config.get("raw_instance", "raw"),
                identity=hashlib.sha256(identity).hexdigest(),
            )
        except ValueError:
            health = ("failing", "Для другого ящика создайте отдельный экземпляр сборщика")
            return
        worker = asyncio.create_task(
            run(
                host,
                port,
                login,
                password,
                config.get("max_message_mib", 12) << 20,
                config.get("poll_seconds", 60),
            )
        )

    @app.on_restored
    async def restored():
        nonlocal health
        if sync is None:
            raise RuntimeError("mailbox state unavailable")
        sync.request_restore(app.restore_id or "legacy")
        health = ("degraded", "Ожидается сверка после восстановления")
        wake.set()

    @app.check("mail")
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
