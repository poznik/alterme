"""AlterMe demo notebook."""

from __future__ import annotations

import asyncio
import hmac
from contextlib import suppress
from html import escape
from pathlib import Path
from typing import Any

import yaml
from aiohttp import web
from alterme import BadRequest, Denied, FileCorrupted, FileRef, Module, Pass, Request, Timeout, ulid
from alterme.instance import manifest_path
from alterme.proxy import verify_proxy_request
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.hmac import HMAC
from psycopg.conninfo import make_conninfo

from store import MAX_ATTACHMENT, Attachment, Note, Notebook

INTERFACE = "demo.v1"
DEFAULT_TITLE = "Блокнот"
PROXY_HEADERS = ("X-AlterMe-Account", "X-AlterMe-Role", "X-AlterMe-Time", "X-AlterMe-Sig")
VERSIONS = {"1.0.0", "1.1.0", "2.0.0"}


def verified_pass(req: Request) -> Pass:
    if req.pass_ is None:
        raise Denied()
    return req.pass_


def require_note_read(pass_: Pass, spheres: list[str]) -> None:
    pass_.require_read(spheres)


def check_unicode(text: str, tags: list[str]) -> None:
    try:
        for value in (text, *tags):
            if "\x00" in value:
                raise BadRequest()
            value.encode()
    except UnicodeEncodeError as exc:
        raise BadRequest() from exc


async def read_incoming(app: Module, raw_ref: dict[str, Any]) -> tuple[Attachment, bytes]:
    try:
        ref = FileRef.from_json(raw_ref)
        if (
            ref.bucket != f"in-{app.instance.name}"
            or not ulid.PATTERN.fullmatch(ref.key)
            or ref.size > MAX_ATTACHMENT
        ):
            raise ValueError("invalid notebook inbox reference")
        attachment = Attachment(ref.size, ref.sha256, ref.content_type)
        async with asyncio.timeout(5):
            content = await app.files.read(ref)
        attachment.verify(content)
    except TimeoutError as exc:
        raise Timeout() from exc
    except (FileCorrupted, FileNotFoundError, ValueError) as exc:
        raise BadRequest() from exc
    return attachment, content


async def publish_outbox(app: Module, notebook: Notebook, ready: asyncio.Event) -> None:
    while True:
        ready.clear()
        try:
            async with await notebook.connect() as conn:
                event = await notebook.next_event(conn)
                if event is not None:
                    await app.publish(
                        event.type,
                        {"id": event.note_id},
                        spheres=event.spheres,
                        event_id=event.event_id,
                    )
                    await notebook.remove_event(conn, event.event_id)
        except Exception as exc:
            app.log.warning("notebook event delivery failed", extra={"error": type(exc).__name__})
            await asyncio.sleep(1)
            continue
        if event is None:
            with suppress(TimeoutError):
                await asyncio.wait_for(ready.wait(), timeout=5)


def make_web_app(module: Module, version: str) -> web.Application:
    async def index(request: web.Request) -> web.Response:
        try:
            key = (module.instance.run / "proxy.key").read_bytes()
        except OSError as exc:
            raise web.HTTPServiceUnavailable(text="Ключ прокси недоступен.") from exc
        headers = request.headers
        if any(len(headers.getall(name, ())) != 1 for name in PROXY_HEADERS):
            raise web.HTTPForbidden(text="Требуется подпись прокси ядра.")
        if not verify_proxy_request(key, request.method, request.path, headers):
            raise web.HTTPForbidden(text="Требуется подпись прокси ядра.")

        title = escape(module.config.get("title", DEFAULT_TITLE))
        checks = await module.health()
        labels = {"database": "База данных", "volume": "Файловый том", "signing": "Подпись"}
        statuses = {"ok": "исправно", "degraded": "ограничено", "failing": "ошибка"}
        items = "".join(
            f"<li>{labels[check['name']]} — {statuses[check['status']]}</li>"
            for check in checks["checks"]
        )
        return web.Response(
            text=f"""<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{title}</title></head>
<body><main>
<h1>{title}</h1>
<p>Версия {version}</p>
<h2>Хранилища и самопроверка</h2>
<ul>{items}</ul>
</main></body>
</html>""",
            content_type="text/html",
            headers={"Cache-Control": "no-store"},
        )

    app = web.Application()
    app.router.add_get("/", index, allow_head=False)
    return app


def create_app(
    version: str,
    *,
    data_dir: Path = Path("/data"),
    dsn: str | None = None,
    web_port: int | None = 8080,
) -> Module:
    if version not in VERSIONS:
        raise ValueError(f"unknown demo version {version}")
    app = Module()
    has_tags = version != "1.0.0"
    outbox_ready = asyncio.Event()
    outbox_worker: asyncio.Task[None] | None = None
    runner: web.AppRunner | None = None
    notebook: Notebook

    @app.on_start
    async def start() -> None:
        nonlocal notebook, outbox_worker, runner
        connection = dsn
        if connection is None:
            fields = app.instance.database()
            connection = make_conninfo(
                host=fields["host"],
                port=fields["port"],
                dbname=fields["database"],
                user=fields["user"],
                password=fields["password"],
            )
        notebook = Notebook(connection, data_dir, has_tags=has_tags)
        await notebook.migrate()
        if web_port is not None:
            runner = web.AppRunner(make_web_app(app, version), access_log=None)
            await runner.setup()
            await web.TCPSite(runner, "0.0.0.0", web_port).start()  # noqa: S104
        outbox_worker = asyncio.create_task(publish_outbox(app, notebook, outbox_ready))

    @app.on_stop
    async def stop() -> None:
        if outbox_worker is not None:
            outbox_worker.cancel()
            with suppress(asyncio.CancelledError):
                await outbox_worker
        if runner is not None:
            await runner.cleanup()

    @app.on_config
    async def change_config(new_config: dict[str, Any]) -> None:
        # The page takes the current title from Module.config on every request.
        if not isinstance(new_config.get("title", DEFAULT_TITLE), str):
            raise ValueError("title must be a string")

    @app.rpc(INTERFACE, "notes.create", needs_pass=True)
    async def create(req: Request) -> dict[str, str]:
        if not req.addressed:
            raise Denied()
        spheres = req.body["spheres"]
        verified_pass(req).require_write(spheres)
        if not has_tags and "tags" in req.body:
            raise BadRequest()
        text, tags = req.body["text"], req.body.get("tags", [])
        check_unicode(text, tags)

        async with notebook.write(req.source, req.envelope.id) as conn:
            attachment = content = None
            if "attachment" in req.body:
                attachment, content = await read_incoming(app, req.body["attachment"])
            note = Note(ulid.new(), text, spheres, tags, attachment)
            await notebook.create(conn, note, content)
            await notebook.enqueue_event(conn, "demo.created.v1", note)
        outbox_ready.set()
        return {"id": note.id}

    @app.rpc(INTERFACE, "notes.get", needs_pass=True)
    async def get(req: Request) -> dict[str, Any]:
        pass_ = verified_pass(req)
        try:
            note = await notebook.get(req.body["id"])
            if note is None:
                raise Denied()
            require_note_read(pass_, note.spheres)
        except Denied:
            await app.audit_release(req, released=0, denied=1)
            raise

        content = None
        if note.attachment is not None:
            content = await asyncio.to_thread(notebook.read_attachment, note.id, note.attachment)
        await app.audit_release(req, released=1, denied=0)

        reply = {"id": note.id, "text": note.text, "spheres": note.spheres}
        if has_tags:
            reply["tags"] = note.tags
        if content is not None and note.attachment is not None:
            ref = await app.files.put(
                f"in-{req.source}", content, content_type=note.attachment.content_type
            )
            reply["attachment"] = ref.to_json()
        return reply

    @app.rpc(INTERFACE, "notes.update", needs_pass=True)
    async def update(req: Request) -> dict[str, str]:
        if not req.addressed:
            raise Denied()
        pass_ = verified_pass(req)
        note = await notebook.get(req.body["id"])
        if note is None:
            raise Denied()
        require_note_read(pass_, note.spheres)
        pass_.require_write(note.spheres)
        if not has_tags and "tags" in req.body:
            raise BadRequest()
        text, tags = req.body["text"], req.body.get("tags")
        check_unicode(text, tags or [])

        async with notebook.write(req.source, req.envelope.id) as conn:
            await notebook.update(conn, note.id, text, tags)
            if version == "2.0.0":
                await notebook.enqueue_event(conn, "demo.updated.v1", note)
        if version == "2.0.0":
            outbox_ready.set()
        return {"id": note.id}

    @app.canary
    async def canary(pass_: Pass, foreign: list[str]) -> list[list[str]]:
        allowed = sorted(pass_.read)
        probes = [allowed, [], *([sphere] for sphere in foreign)]
        probes.extend([*allowed, sphere] for sphere in foreign)
        released = []
        for spheres in probes:
            try:
                require_note_read(pass_, spheres)
            except Denied:
                continue
            released.append(spheres)
        return released

    @app.check("database")
    async def check_database() -> str:
        await notebook.check_database()
        return "ok"

    @app.check("volume")
    async def check_volume() -> str:
        return "ok" if await asyncio.to_thread(notebook.check_volume) else "failing"

    @app.check("signing")
    async def check_signing() -> str:
        key = app.instance.secret("signing_key").encode()
        if not key:
            return "failing"
        message = b"alterme-demo-self-check"
        signature = hmac.digest(key, message, "sha256")
        verifier = HMAC(key, hashes.SHA256())
        verifier.update(message)
        try:
            verifier.verify(signature)
        except InvalidSignature:
            return "failing"
        return "ok"

    return app


if __name__ == "__main__":
    manifest = yaml.safe_load(manifest_path().read_text(encoding="utf-8"))
    create_app(manifest["version"]).run()
