"""Acceptance probe module verifying isolation, bus, files, DB, volume, and hot config."""

from __future__ import annotations

import asyncio
import contextlib
from pathlib import Path
from typing import Any

import nats
import psycopg

from alterme import Event, FileRef, Module, Pass, Request
from alterme.instance import Manifest

app = Module(key_refresh=3.0, health_every=2.0)
_manifest = Manifest.load()

if ("probe.v1", "demo.check") in _manifest.provides_rpc:
    import demo_check

    demo_check.register(app)

_peer_file_ok = False
_peer_event_ok = False
_dlq_marker: str | None = None
_exchange_task: asyncio.Task[None] | None = None
_first_restore = Path("/data/first-restore")
_allow_restore = Path("/data/allow-restore")
_jobs = Path("/data/restore-jobs")


@app.on_start
async def on_start() -> None:
    global _exchange_task
    # Simulate resuming the accepted job only after the test restarts probe-a.
    for job in _jobs.glob("*.running"):
        job.rename(job.with_suffix(".done"))
    _exchange_task = asyncio.create_task(_exchange_loop())


@app.on_stop
async def on_stop() -> None:
    if _exchange_task is not None:
        _exchange_task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await _exchange_task


@app.on_config
async def on_config(new_cfg: dict[str, Any]) -> None:
    app.log.info("config updated", extra={"greeting": new_cfg.get("greeting", "")})


@app.on_restored
async def on_restored() -> None:
    if app.instance.name == "probe-a":
        key = app.restore_id
        if not key:
            raise RuntimeError("missing restore_id")
        if not _first_restore.exists():
            _first_restore.write_text(key, encoding="ascii")
            raise RuntimeError("injected restore failure")
        previous = _first_restore.read_text(encoding="ascii")
        if key != previous:
            if not (_jobs / f"{previous}.done").exists():
                raise RuntimeError("restore_id changed on retry")
            _first_restore.write_text(key, encoding="ascii")
        if not _allow_restore.exists():
            raise RuntimeError("waiting for failure observation")
        _jobs.mkdir(exist_ok=True)
        if not (_jobs / f"{key}.done").exists():
            (_jobs / f"{key}.running").touch(exist_ok=True)
    Path("/data/restored.txt").write_text("restored", encoding="utf-8")


@app.check("restore")
async def check_restore() -> tuple[str, str]:
    if not _first_restore.exists():
        return "ok", "Ожидание сигнала"
    key = _first_restore.read_text(encoding="ascii")
    if (_jobs / f"{key}.done").exists():
        return "ok", "Сверка завершена"
    if (_jobs / f"{key}.running").exists():
        return "degraded", "Идёт сверка"
    return "failing", "Ошибка приёма задания"


@app.rpc("probe.v1", "ping")
async def ping(req: Request) -> dict[str, Any]:
    return {
        "greeting": app.config.get("greeting", ""),
        "by": app.instance.name,
        "restored": Path("/data/restored.txt").exists(),
        "dlq_marker": _dlq_marker,
    }


if ("probe.v1", "secret") in _manifest.provides_rpc:

    @app.rpc("probe.v1", "secret", needs_pass=True)
    async def secret(req: Request) -> dict[str, Any]:
        assert req.pass_ is not None
        req.pass_.require_read(["family"])
        return {
            "sub": req.pass_.sub,
            "kind": req.pass_.kind,
            "read": sorted(req.pass_.read),
        }


if ("channel.v1", "capabilities") in _manifest.provides_rpc:

    @app.rpc("channel.v1", "capabilities")
    async def capabilities(req: Request) -> dict[str, Any]:
        return {"text": True}


if _manifest.owner:

    @app.canary
    async def on_canary(pass_: Pass, foreign: list[str]) -> list[list[str]]:
        if app.config.get("leak"):
            return [foreign[:1] or ["work"]]
        return []


@app.event("probe.pinged.v1")
async def on_pinged(ev: Event) -> None:
    global _peer_event_ok, _peer_file_ok, _dlq_marker
    peer = app.config.get("peer", "")
    if ev.source == peer and ev.body.get("target") == app.instance.name:
        if isinstance(ev.body.get("dlq_marker"), str):
            _dlq_marker = ev.body["dlq_marker"]
        _peer_event_ok = True
        raw_ref = ev.body.get("file")
        if isinstance(raw_ref, dict):
            ref = FileRef.from_json(raw_ref)
            data = await app.files.read(ref)
            if data == f"from:{peer}".encode():
                _peer_file_ok = True
                # A restarted peer needs a fresh file even if our own exchange finished.
                if ev.body.get("request_reply"):
                    await _send_file(peer, request_reply=False)


async def _send_file(peer: str, *, request_reply: bool) -> None:
    ref = await app.files.put(
        f"in-{peer}",
        f"from:{app.instance.name}".encode(),
        content_type="text/plain",
    )
    await app.publish(
        "probe.pinged.v1",
        {"target": peer, "file": ref.to_json(), "request_reply": request_reply},
    )


async def _exchange_loop() -> None:
    while True:
        peer = str(app.config.get("peer", ""))
        if peer and (not _peer_event_ok or not _peer_file_ok):
            try:
                await _send_file(peer, request_reply=True)
            except Exception as exc:
                app.log.info("waiting for peer exchange", extra={"err": str(exc)})
        await asyncio.sleep(2)


@app.check("storage")
async def check_storage() -> tuple[str, str]:
    # Volume write & read
    vol_file = Path("/data/probe.txt")
    vol_file.write_text(app.instance.name, encoding="utf-8")
    if vol_file.read_text(encoding="utf-8") != app.instance.name:
        return "failing", "volume mismatch"

    # Root filesystem must be read-only
    try:
        Path("/ro-should-fail").write_text("x", encoding="utf-8")
        return "failing", "root filesystem is writable"
    except OSError:
        pass

    # Secret file
    if not app.instance.secret("token"):
        return "failing", "missing token secret"

    # Own Postgres database
    db = app.instance.database()
    with psycopg.connect(
        host=db["host"],
        port=db["port"],
        dbname=db["database"],
        user=db["user"],
        password=db["password"],
        connect_timeout=3,
    ) as conn:
        with conn.cursor() as cur:
            cur.execute("CREATE TABLE IF NOT EXISTS probe_kv (k text PRIMARY KEY, v text)")
            cur.execute(
                "INSERT INTO probe_kv (k, v) VALUES ('self', %s) "
                "ON CONFLICT (k) DO UPDATE SET v = EXCLUDED.v",
                (app.instance.name,),
            )
            conn.commit()
            cur.execute("SELECT v FROM probe_kv WHERE k = 'self'")
            row = cur.fetchone()
            if not row or row[0] != app.instance.name:
                return "failing", "postgres read mismatch"

    # Foreign database must reject access
    peer = str(app.config.get("peer", ""))
    peer_db = "mod_" + peer.replace("-", "_")
    try:
        with psycopg.connect(
            host=db["host"],
            port=db["port"],
            dbname=peer_db,
            user=db["user"],
            password=db["password"],
            connect_timeout=2,
        ):
            return "failing", f"accessed foreign database {peer_db}"
    except psycopg.Error:
        pass

    return "ok", "volume, db, secret and isolation verified"


@app.check("bus_and_files")
async def check_bus_and_files() -> tuple[str, str]:
    peer = str(app.config.get("peer", ""))
    # Peer RPC call
    try:
        res = await app.call("probe.v1", "ping", {}, instance=peer, timeout=3.0)
        if res.get("by") != peer:
            return "degraded", f"unexpected rpc reply: {res}"
    except Exception as exc:
        return "degraded", f"waiting for peer rpc: {exc}"

    if not _peer_event_ok or not _peer_file_ok:
        return "degraded", "waiting for peer event/file"

    # Foreign bucket and NATS subjects must be denied on a separate probe connection
    denied_errors: list[str] = []

    async def on_err(exc: Exception) -> None:
        denied_errors.append(str(exc))

    probe_nc = await nats.connect(
        app.instance.nats_url,
        nkeys_seed=str(app.instance.creds),
        allow_reconnect=False,
        error_cb=on_err,
        connect_timeout=3,
    )
    try:
        probe_js = probe_nc.jetstream()
        try:
            foreign_store = await asyncio.wait_for(probe_js.object_store(f"in-{peer}"), timeout=1.5)
            await asyncio.wait_for(foreign_store.get_info("nonexistent"), timeout=1.0)
            return "failing", f"read foreign bucket in-{peer}"
        except (TimeoutError, Exception):
            pass

        await probe_nc.publish(f"evt.probe.pinged.v1.{peer}", b"{}")
        await probe_nc.publish(f"sys.{peer}.health", b"{}")
        with contextlib.suppress(Exception):
            await probe_nc.subscribe(f"_INBOX.{peer}.>")
        with contextlib.suppress(Exception):
            await probe_nc.subscribe(f"rpc.probe.v1.ping.{peer}")
        with contextlib.suppress(Exception):
            await probe_nc.flush(timeout=2)
        await asyncio.sleep(0.1)
    finally:
        with contextlib.suppress(Exception):
            await probe_nc.close()

    if len(denied_errors) < 5:
        return "failing", f"expected 5 NATS denials, got {len(denied_errors)}"

    return "ok", "rpc, events, files and NATS isolation verified"


@app.check("network")
async def check_network() -> tuple[str, str]:
    host = str(app.config["host_addr"])
    port = int(app.config["host_port"])
    expect = bool(app.config.get("expect_internet", False))

    connected = False
    try:
        _, writer = await asyncio.wait_for(asyncio.open_connection(host, port), timeout=2.0)
        writer.close()
        with contextlib.suppress(Exception):
            await writer.wait_closed()
        connected = True
    except OSError:
        connected = False

    if expect and not connected:
        return "failing", f"expected internet access to {host}:{port}"
    if not expect and connected:
        return "failing", f"unexpected internet access to {host}:{port}"
    return "ok", "internet policy enforced"


if __name__ == "__main__":
    app.run()
