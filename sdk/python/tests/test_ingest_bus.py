"""Exercise the collector contract against an in-memory raw receiver on JetStream."""

import asyncio

import pytest

from alterme import FileCorrupted, FileRef, Module, ulid
from alterme.ingest import (
    Message,
    accepts_record,
    check_source,
    content_hash,
    get_receipt,
    publish_message,
    version_key,
)
from alterme.testing import run_module

RPC = {"interface": "raw.v1", "methods": ["sources.check", "receipts.get"]}
RAW = {
    "id": "raw",
    "kind": "storage",
    "instances": "one",
    "data": {"access": "none", "owner": True},
    "storage": {"inbox": True},
    "provides": {"rpc": [RPC]},
    "uses": {"events": ["raw.record.v1"]},
}
MAIL = {
    "id": "mail",
    "kind": "collector",
    "data": {"access": "none"},
    "provides": {"events": ["raw.record.v1"]},
    "uses": {"rpc": [RPC]},
}


async def test_collector_isolation_and_recovery(bus, nc, server, tmp_path):
    stream = await bus.events("raw.record.v1")
    await bus.consumer(stream, "raw", "raw.record.v1")
    bucket = await bus.inbox("raw")
    objects = await nc.jetstream().object_store(bucket)
    raw = Module()
    rules = {
        ("mail-a", "inbox"): dict(mode="read", revision=1, sphere="family"),
        ("mail-b", "inbox"): dict(mode="read", revision=2, sphere="work"),
    }
    receipts = {}
    versions = {}
    notifications = []
    allow_commit = asyncio.Event()
    completed = asyncio.Queue()

    @raw.canary
    async def canary(pass_, foreign):
        return []

    @raw.rpc("raw.v1", "sources.check")
    async def check(req):
        return {**rules[req.source, req.body["key"]], "ttl_seconds": 60}

    @raw.rpc("raw.v1", "receipts.get")
    async def receipt(req):
        return receipts.get((req.source, req.body["event_id"]), {"status": "pending"})

    async def store(event):
        paths = []
        missing = []
        for i, item in enumerate(event.body["attachments"]):
            ref = FileRef.from_json(item["ref"])
            try:
                paths.append(await raw.files.save(ref, tmp_path / f"{event.id}-{i}"))
            except (FileNotFoundError, FileCorrupted):
                missing.append(i)
        if missing:
            return {"status": "missing", "missing": missing}
        if not accepts_record(event, **rules[event.source, event.body["source_key"]]):
            return {"status": "stale"}
        digest = content_hash(event)
        key = version_key(event)
        if key not in versions:
            versions[key] = (digest, paths)
            notifications.append(key)
        return {"status": "stored" if versions[key][0] == digest else "conflict"}

    @raw.event("raw.record.v1")
    async def record(event):
        await allow_commit.wait()
        receipts[event.source, event.id] = await store(event)
        completed.put_nowait(event.id)

    async def attempt(app, *, expire=False, change=None, text="Hello", version="1"):
        rule = await check_source(app, "inbox", "folder")
        event_id = ulid.new()

        async def load():
            ref = await app.files.put(bucket, b"file", content_type="text/plain")
            if expire:
                # Simulate the object expiring while its event is still in the stream.
                await objects.delete(ref.key)
            if change:
                rules[app.instance.name, "inbox"].update(change)
            return Message("2026-01-01T00:00:00Z", {"text": text}, (ref,))

        allow_commit.clear()
        sent = await publish_message(
            app, rule, event_id=event_id, external_id="42", external_version=version, load=load
        )
        try:
            assert sent == event_id
            assert (await get_receipt(app, event_id)).status == "pending"
        finally:
            allow_commit.set()
        assert await asyncio.wait_for(completed.get(), 5) == event_id
        return event_id, await get_receipt(app, event_id)

    async with (
        run_module(raw, instance="raw", manifest=RAW, server=server),
        run_module(Module(), instance="mail-a", manifest=MAIL, server=server) as a,
        run_module(Module(), instance="mail-b", manifest=MAIL, server=server) as b,
    ):
        assert (await check_source(a, "inbox", "folder")).sphere == "family"
        assert (await check_source(b, "inbox", "folder")).sphere == "work"
        with pytest.raises(PermissionError, match=r"not in uses\.rpc"):
            await a.call("raw.v1", "records.get", {"ids": []})

        for change in ({"revision": 3}, {"sphere": "personal"}):
            _, stale = await attempt(a, change=change)
            assert stale.status == "stale" and not stale.stored
        lost, missing = await attempt(a, expire=True)
        assert missing.status == "missing" and missing.missing == (0,)
        assert not missing.stored and not versions

        saved, stored = await attempt(a)
        assert saved != lost and stored.stored
        assert (await get_receipt(a, saved)).stored
        assert (await get_receipt(b, saved)).status == "pending"
        assert (await get_receipt(b, ulid.new())).status == "pending"
        key = ("mail-a", "inbox", "42", "1")
        original = versions[key]
        assert original[1][0].read_bytes() == b"file"
        _, repeat = await attempt(a)
        assert repeat.stored
        assert notifications == [key]
        assert (await get_receipt(a, lost)) == missing
        _, conflict = await attempt(a, text="Edited")
        assert conflict.status == "conflict" and not conflict.stored
        assert versions == {key: original}
        _, edited = await attempt(a, text="Edited", version="2")
        assert edited.stored and ("mail-a", "inbox", "42", "2") in versions
        other, own = await attempt(b)
        assert own.stored and ("mail-b", "inbox", "42", "1") in versions
        assert (await get_receipt(a, other)).status == "pending"
