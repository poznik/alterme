import hashlib
import os
from pathlib import Path
from unittest.mock import AsyncMock
from uuid import uuid4

import psycopg
import pytest
import yaml
from alterme import Event, FileRef, Module, envelope, ulid
from alterme.testing import Bus, Gate, NoTestNats, connect, nats_server, run_module
from psycopg import sql
from psycopg.conninfo import make_conninfo

from app import create_app
from store import Store

RAW_DIR = Path(__file__).resolve().parents[1]
MANIFEST = RAW_DIR / "alterme.yaml"


@pytest.fixture
def raw_dsn():
    dsn = os.getenv("ALTERME_RAW_TEST_DSN")
    if not dsn:
        pytest.skip("set ALTERME_RAW_TEST_DSN to an isolated test Postgres")
    name = f"raw_test_{uuid4().hex}"
    with psycopg.connect(dsn, autocommit=True) as conn:
        conn.execute(sql.SQL("CREATE SCHEMA {}").format(sql.Identifier(name)))
        try:
            yield make_conninfo(dsn, options=f"-c search_path={name}")
        finally:
            conn.execute(sql.SQL("DROP SCHEMA {} CASCADE").format(sql.Identifier(name)))


@pytest.fixture
async def store(raw_dsn, tmp_path):
    database = Store(raw_dsn, tmp_path)
    await database.migrate()
    return database


@pytest.fixture
def seed(store):
    async def insert(
        sphere="family",
        text="Hello",
        *,
        thread="thread",
        external_id="1",
        external_version="1",
        collector="mail",
        key="inbox",
        attachment=None,
    ):
        rule = await store.check_source(collector, {"key": key, "kind": "folder"})
        row = next(
            r for r in await store.list_sources() if r["collector"] == collector and r["key"] == key
        )
        if rule.get("sphere") != sphere:
            await store.set_rule(row["id"], row["revision"], "read", sphere)
            rule = await store.check_source(collector, {"key": key, "kind": "folder"})
        headers = envelope.build(instance=collector, type="raw.record.v1", spheres=[sphere])
        files = AsyncMock()
        refs = []
        if attachment is not None:
            digest = hashlib.sha256(attachment).hexdigest()
            refs.append(
                FileRef("in-raw", ulid.new(), len(attachment), digest, "text/plain").to_json()
            )
            files.save.side_effect = lambda ref, path: path.write_bytes(attachment)
        body = {
            "source_key": key,
            "revision": rule["revision"],
            "kind": "message",
            "external_id": external_id,
            "external_version": external_version,
            "at": "2026-01-02T03:04:05Z",
            "body": {"text": text, "thread": thread, "author": {"address": "alice@example.com"}},
            "attachments": refs,
        }
        event = Event("raw.record.v1", body, envelope.parse(headers), 1)
        await store.ingest(event, files)
        assert await store.get_receipt(collector, event.id) == {"status": "stored"}
        async with await store.connect() as conn:
            query = await conn.execute(
                """SELECT id FROM records WHERE source_id=%s AND external_id=%s
                   AND external_version=%s""",
                (row["id"], external_id, external_version),
            )
            return (await query.fetchone())["id"]

    return insert


async def prepare_bus(nc, instance="raw"):
    bus = Bus(nc)
    await bus.inbox(instance)
    await bus.dead_letters()
    stream = await bus.events("raw.record.v1")
    await bus.consumer(stream, instance, "raw.record.v1")
    for event_type in ("raw.stored.v1", "raw.relabeled.v1", "audit.release.v1"):
        await bus.events(event_type)


@pytest.fixture
async def raw_bus(store):
    try:
        server = nats_server()
    except NoTestNats as exc:
        if os.getenv("ALTERME_REQUIRE_NATS"):
            raise
        pytest.skip(str(exc))
    nc = await connect(server, name="raw-tests")
    try:
        bus = Bus(nc)
        await bus.reset()
        await prepare_bus(nc)
        await bus.inbox("reader")
        gate = Gate(proof_seed=server.seed.read_bytes())
        await gate.serve(nc)
        raw = create_app(data_dir=store.data_dir, dsn=store.dsn, web_port=None)
        methods = [
            method
            for method in yaml.safe_load(MANIFEST.read_text())["provides"]["rpc"][0]["methods"]
            if method not in {"sources.check", "receipts.get"}
        ]
        reader = {
            "id": "reader",
            "data": {"access": "pass"},
            "storage": {"inbox": True},
            "uses": {"rpc": [{"interface": "raw.v1", "methods": methods}]},
        }
        async with (
            run_module(raw, instance="raw", manifest=MANIFEST, server=server),
            run_module(Module(), instance="reader", manifest=reader, server=server) as caller,
        ):
            yield caller, gate
    finally:
        await nc.close()
