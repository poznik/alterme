"""Real raw, knowledge, router and builder on NATS and Postgres; the model is llm-fake."""

import asyncio
import importlib
import os
import sys
from contextlib import AsyncExitStack
from datetime import UTC, datetime
from pathlib import Path
from uuid import uuid4

import llm_fake
import psycopg
import pytest
from alterme import envelope
from alterme.testing import Bus, Gate, NoTestNats, connect, nats_server, run_module
from psycopg import sql
from psycopg.conninfo import make_conninfo
from psycopg.rows import dict_row

MODULES = Path(__file__).resolve().parents[2]
BUILDER = MODULES / "knowledge-builder" / "alterme.yaml"


def _knowledge():
    """Import the knowledge module beside raw: both name their files app and store."""
    saved = {name: sys.modules.pop(name) for name in ("app", "store") if name in sys.modules}
    sys.path.insert(0, str(MODULES / "knowledge"))
    try:
        return importlib.import_module("app")
    finally:
        sys.path.remove(str(MODULES / "knowledge"))
        sys.modules.pop("app", None)
        sys.modules.pop("store", None)
        sys.modules.update(saved)


knowledge_app = _knowledge()
import app as raw_app  # noqa: E402
import store as raw_store  # noqa: E402
from router import create_app as create_router  # noqa: E402

from builder import create_app as create_builder  # noqa: E402

POLICY = {
    "providers": [
        {
            "instance": "model-a",
            "spheres": ["family", "work"],
            "daily_requests": 100,
            "daily_jobs": 20,
        }
    ],
    "routes": [
        {
            "op": op,
            "max_tokens": 512,
            "timeout_ms": 3000,
            "chain": [{"provider": "model-a", "model": "extract-test"}],
        }
        for op in ("knowledge.extract", "knowledge.import")
    ],
}


@pytest.fixture
def dsn():
    base = os.getenv("ALTERME_BUILDER_TEST_DSN")
    if not base:
        pytest.skip("set ALTERME_BUILDER_TEST_DSN to an isolated test Postgres")
    names = {part: f"builder_{part}_{uuid4().hex}" for part in ("raw", "knowledge")}
    with psycopg.connect(base, autocommit=True) as conn:
        for name in names.values():
            conn.execute(sql.SQL("CREATE SCHEMA {}").format(sql.Identifier(name)))
        try:
            yield {
                part: make_conninfo(base, options=f"-c search_path={name}")
                for part, name in names.items()
            }
        finally:
            for name in names.values():
                conn.execute(sql.SQL("DROP SCHEMA {} CASCADE").format(sql.Identifier(name)))


class Mail:
    """Letters stored in the real raw store, as a collector would deliver them."""

    def __init__(self, store, nc):
        self.store = store
        self.nc = nc
        self.n = 0

    async def source(self, key, sphere="family"):
        rule = await self.store.check_source("mail", {"key": key, "kind": "folder"})
        row = next(r for r in await self.store.list_sources() if r["key"] == key)
        if rule.get("sphere") != sphere:
            await self.store.set_rule(row["id"], row["revision"], "read", sphere)
            rule = await self.store.check_source("mail", {"key": key, "kind": "folder"})
        return row["id"], rule

    async def send(self, text, *, thread="t1", key="inbox", sphere="family", at=None, ext=None):
        self.n += 1
        external_id = ext or f"m{self.n}"
        return await self._store(
            key, sphere, external_id, "1", at, {"text": text, "thread": thread}
        )

    async def delete(self, external_id, *, key="inbox", sphere="family", kind="message"):
        return await self._store(
            key, sphere, external_id, "deleted", None, {"text": ""}, True, kind=kind
        )

    async def event(self, external_id, version, body, *, key="calendar", sphere="family"):
        """A calendar event as collector-caldav stores it."""
        return await self._store(key, sphere, external_id, version, None, body, kind="event")

    async def _store(
        self, key, sphere, external_id, version, at, body, deleted=False, *, kind="message"
    ):
        _, rule = await self.source(key, sphere)
        headers = envelope.build(
            instance="mail", type="raw.record.v1", spheres=[sphere], msg_id=True
        )
        # A tombstone carries exactly {"text": ""}.
        extra = {"deleted": True} if deleted else {}
        if not deleted and kind == "message":
            body = {**body, "author": {"address": "alice@example.com", "name": "Алиса"}}
        await self.nc.jetstream().publish(
            "evt.raw.record.v1.mail",
            envelope.encode_body(
                {
                    **extra,
                    "source_key": key,
                    "revision": rule["revision"],
                    "kind": kind,
                    "external_id": external_id,
                    "external_version": version,
                    "at": at or datetime.now(UTC).isoformat().replace("+00:00", "Z"),
                    "body": body,
                    "attachments": [],
                }
            ),
            headers=headers,
        )
        # Raw stores the letter from the bus, as from a collector, and wakes its readers.
        event_id = headers[envelope.ID]
        receipt = await until(lambda: self._receipt(event_id))
        assert receipt == {"status": "stored"}
        async with await self.store.connect() as conn:
            row = await (
                await conn.execute(
                    """SELECT r.id FROM records r JOIN sources s ON s.id = r.source_id
                       WHERE s.key = %s AND r.external_id = %s""",
                    (key, external_id),
                )
            ).fetchone()
        return row["id"]

    async def _receipt(self, event_id):
        receipt = await self.store.get_receipt("mail", event_id)
        return receipt if receipt["status"] != "pending" else None

    async def relabel(self, key, sphere):
        """Move a folder to another sphere; outside the builder's spheres it is closed."""
        row = next(r for r in await self.store.list_sources() if r["key"] == key)
        await self.store.set_rule(row["id"], row["revision"], "read", sphere)


async def items(dsn):
    async with await psycopg.AsyncConnection.connect(dsn, row_factory=dict_row) as conn:
        rows = await conn.execute(
            """SELECT key, kind, text, due, status, sources, spheres
               FROM items ORDER BY created_at, key"""
        )
        return await rows.fetchall()


async def until(check, timeout=15.0):
    async with asyncio.timeout(timeout):
        while True:
            result = await check()
            if result:
                return result
            await asyncio.sleep(0.05)


class Stand:
    def __init__(self, server, dsn, mail, seen, tmp_path):
        self.server = server
        self.dsn = dsn
        self.mail = mail
        self.seen = seen
        self.data = tmp_path / "builder"
        self.builder = None
        self._stack = None

    async def start_builder(self):
        self._stack = AsyncExitStack()
        self.builder = await self._stack.enter_async_context(
            run_module(
                create_builder(data_dir=self.data, window=0.2),
                instance="builder",
                manifest=BUILDER,
                server=self.server,
            )
        )

    async def stop_builder(self):
        await self._stack.aclose()
        self._stack = None

    async def items(self):
        return await items(self.dsn["knowledge"])

    async def settle(self, calls, count=None):
        """Wait until the model saw ``calls`` requests and the builder queue is empty."""
        await until(lambda: _ready(self, calls, count))


async def _ready(stand, calls, count):
    if len(stand.seen) < calls:
        return False
    if count is not None and len(await stand.items()) != count:
        return False
    await asyncio.sleep(0.4)
    return len(stand.seen) == calls


@pytest.fixture
async def stand(dsn, tmp_path):
    try:
        server = nats_server()
    except NoTestNats as exc:
        if os.getenv("ALTERME_REQUIRE_NATS"):
            raise
        pytest.skip(str(exc))
    raw_db = raw_store.Store(dsn["raw"], tmp_path / "raw")
    await raw_db.migrate()
    knowledge_db = knowledge_app.Store(dsn["knowledge"])
    await knowledge_db.migrate()
    nc = await connect(server, name="builder-tests")
    try:
        bus = Bus(nc)
        await bus.reset()
        await bus.inbox("raw")
        await bus.dead_letters()
        stream = await bus.events("raw.record.v1")
        await bus.consumer(stream, "raw", "raw.record.v1")
        streams = {}
        for event_type in (
            "raw.stored.v1",
            "raw.relabeled.v1",
            "audit.release.v1",
            "knowledge.changed.v1",
            "knowledge.proposal.v1",
            "ai.usage.v1",
            "ai.job-done.v1",
        ):
            streams[event_type] = await bus.events(event_type)
        for event_type in ("raw.stored.v1", "raw.relabeled.v1", "ai.job-done.v1"):
            await bus.consumer(streams[event_type], "builder", event_type)
        gate = Gate(proof_seed=server.seed.read_bytes())
        gate.service_spheres.update(knowledge=["family", "work"], builder=["family", "work"])
        await gate.serve(nc)
        seen = []
        async with (
            run_module(
                raw_app.create_app(data_dir=raw_db.data_dir, dsn=raw_db.dsn, web_port=None),
                instance="raw",
                manifest=MODULES / "raw" / "alterme.yaml",
                server=server,
            ),
            run_module(
                knowledge_app.create_app(dsn=knowledge_db.dsn),
                instance="knowledge",
                manifest=MODULES / "knowledge" / "alterme.yaml",
                server=server,
            ),
            run_module(
                llm_fake.create_app(seen),
                instance="model-a",
                manifest=llm_fake.MANIFEST,
                server=server,
            ),
            run_module(
                create_router(data_dir=tmp_path / "router"),
                instance="router",
                manifest=MODULES / "ai-router" / "alterme.yaml",
                server=server,
                config=POLICY,
            ),
        ):
            stand = Stand(server, dsn, Mail(raw_db, nc), seen, tmp_path)
            try:
                yield stand
            finally:
                if stand._stack is not None:
                    await stand.stop_builder()
    finally:
        await nc.close()
