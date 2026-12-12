import asyncio
import hashlib
from unittest.mock import AsyncMock

import pytest
from alterme import BadRequest, Conflict, Event, FileRef, Module, envelope, ulid
from alterme.files import Files

FOLDER = {"key": "folder:INBOX", "kind": "folder"}


async def allow(store):
    await store.check_source("mail", FOLDER)
    root = (await store.list_sources())[0]
    await store.set_rule(root["id"], root["revision"], "read", "work")
    return (await store.list_sources())[1]


def message(source, *, version="1", text="Hello", refs=(), spheres=None):
    headers = envelope.build(
        instance=source["collector"],
        type="raw.record.v1",
        spheres=[source["sphere"]] if spheres is None else spheres,
    )
    body = {
        "source_key": source["key"],
        "revision": source["revision"],
        "external_id": "mail-1",
        "external_version": version,
        "kind": "message",
        "at": "2026-01-02T03:04:05Z",
        "body": {"text": text},
        "attachments": [r.to_json() for r in refs],
    }
    return Event("raw.record.v1", body, envelope.parse(headers), 1)


@pytest.mark.parametrize("original_first", [False, True])
async def test_tombstone_survives_replay_and_snapshot_reordering(store, original_first):
    source = await allow(store)
    if original_first:
        await store.ingest(message(source), None)
    for day in ("03", "04"):
        tombstone = message(source, version="deleted", text="")
        tombstone.body["deleted"] = True
        tombstone.body["at"] = f"2026-01-{day}T03:04:05Z"
        await store.ingest(tombstone, None)
        assert await store.get_receipt("mail", tombstone.id) == {"status": "stored"}
    replay = message(source)
    await store.ingest(replay, None)
    assert await store.get_receipt("mail", replay.id) == {
        "status": "stored" if original_first else "conflict"
    }
    async with await store.connect() as conn:
        rows = await (await conn.execute("SELECT deleted, at FROM records ORDER BY seq")).fetchall()
    assert [r["deleted"] for r in rows] == ([False, True] if original_first else [True])
    assert rows[-1]["at"].day == 3


async def test_migration_preserves_existing_messages(store):
    source = await allow(store)
    await store.ingest(message(source), None)
    async with await store.connect() as conn:
        await conn.execute("ALTER TABLE records DROP COLUMN deleted")
    await store.migrate()
    await store.migrate()
    async with await store.connect() as conn:
        row = await (await conn.execute("SELECT deleted, body FROM records")).fetchone()
    assert row == {"deleted": False, "body": {"text": "Hello"}}


async def test_rules_and_confirmations(store):
    with pytest.raises(BadRequest):
        await store.check_source("mail", dict(FOLDER, collector="other"))
    with pytest.raises(BadRequest):
        await store.check_source("mail", {"key": "another", "kind": "account"})
    assert (await store.check_source("mail", FOLDER))["mode"] == "pending"
    folder = await allow(store)
    root = (await store.list_sources())[0]
    assert folder["parent_id"] == root["id"]
    assert folder["parent_mode"] == folder["mode"] == "read"
    assert folder["revision"] == 2
    rule = await store.check_source("mail", dict(FOLDER, key="folder:Other"))
    assert rule["sphere"] == "work"
    other = (await store.list_sources())[2]
    await store.set_rule(other["id"], other["revision"], "read", "home")
    other = (await store.list_sources())[2]
    for source in [folder, other]:
        for version in ["1", "2"]:
            await store.ingest(message(source, version=version), None)
    assert [s["affected"] for s in await store.list_sources()] == [1, 1, 1]
    for count in (None, 0, 2):
        with pytest.raises(Conflict):
            await store.set_rule(root["id"], root["revision"], "skip", None, confirm_count=count)
    await store.set_rule(root["id"], root["revision"], "skip", None, confirm_count=1)
    assert (await store.check_source("mail", FOLDER))["mode"] == "skip"
    assert (await store.list_sources())[2]["revision"] == other["revision"]
    with pytest.raises(Conflict):
        await store.set_rule(folder["id"], folder["revision"], "read", "home")
    with pytest.raises(Conflict):
        await store.set_rule(other["id"], other["revision"], "inherit", None)
    await store.set_rule(
        other["id"],
        other["revision"],
        "inherit",
        None,
        confirm_count=1,
        parent_revision=root["revision"] + 1,
    )
    root, folder, other = await store.list_sources()
    assert root["affected"] == 2
    assert not other["explicit"] and other["mode"] == "skip"
    assert (await store.check_source("second", FOLDER))["mode"] == "pending"


async def test_versions_attempts_and_outbox_retry(store):
    source = await allow(store)
    events = [message(source) for _ in range(3)]
    await asyncio.gather(*(store.ingest(e, None) for e in [*events, events[0]]))
    for event in events:
        assert await store.get_receipt("mail", event.id) == {"status": "stored"}
        assert await store.get_receipt("second", event.id) == {"status": "pending"}
    changed = message(source, text="Different")
    await store.ingest(changed, None)
    assert await store.get_receipt("mail", changed.id) == {"status": "conflict"}
    await store.ingest(message(source, version="2", text="Different"), None)
    await store.migrate()
    async with await store.connect() as conn:
        rows = await (await conn.execute("SELECT id, version FROM records ORDER BY seq")).fetchall()
    assert len(rows) == 2 and rows[0]["id"] == rows[1]["id"]
    assert [r["version"] for r in rows] == [1, 2]
    app = AsyncMock(spec=Module)
    app.publish.side_effect = TimeoutError
    with pytest.raises(TimeoutError):
        await store.flush_outbox(app)
    failed = app.publish.await_args
    app.publish.side_effect = None
    assert await store.flush_outbox(app) == 4
    assert app.publish.await_args_list[1] == failed
    sent = [
        call.args[1] for call in app.publish.await_args_list[1:] if call.args[0] == "raw.stored.v1"
    ]
    assert sorted(sent, key=lambda b: b["version"]) == [
        dict(r, source_id=source["id"]) for r in rows
    ]
    assert await store.flush_outbox(app) == 0


async def test_revocation_during_file_copy(store):
    source = await allow(store)
    ref = FileRef("in-raw", ulid.new(), 1, hashlib.sha256(b"a").hexdigest(), "text/plain")
    files = AsyncMock(spec=Files)

    async def revoke(ref, path):
        path.write_bytes(b"a")
        await store.set_rule(source["id"], source["revision"], "read", "home")

    files.save.side_effect = revoke
    event = message(source, refs=[ref])
    await store.ingest(event, files)
    assert await store.get_receipt("mail", event.id) == {"status": "stale"}
    assert not list(store.attachments.iterdir())
    current = (await store.list_sources())[1]
    for spheres in ([], ["work"], ["home", "work"]):
        event = message(current, spheres=spheres)
        await store.ingest(event, files)
        assert await store.get_receipt("mail", event.id) == {"status": "stale"}
    assert current["affected"] == 0


async def test_missing_and_repair(store):
    source = await allow(store)
    files = AsyncMock(spec=Files)
    ref = FileRef("in-raw", ulid.new(), 1, hashlib.sha256(b"a").hexdigest(), "text/plain")
    lost = message(source, refs=[ref])
    files.save.side_effect = FileNotFoundError
    await store.ingest(lost, files)
    assert await store.get_receipt("mail", lost.id) == {
        "status": "missing",
        "missing": [0],
    }
    assert (await store.list_sources())[1]["affected"] == 0
    files.save.side_effect = lambda ref, path: path.write_bytes(b"x")
    corrupt = message(source, refs=[ref])
    await store.ingest(corrupt, files)
    assert await store.get_receipt("mail", corrupt.id) == {
        "status": "missing",
        "missing": [0],
    }
    assert not list(store.attachments.iterdir())
    files.save.side_effect = lambda ref, path: path.write_bytes(b"a")
    target = store.attachments / ref.sha256
    for action in ("remove", "corrupt", "keep"):
        fresh = FileRef("in-raw", ulid.new(), ref.size, ref.sha256, ref.content_type)
        event = message(source, refs=[fresh])
        await store.ingest(event, files)
        assert target.read_bytes() == b"a"
        assert await store.get_receipt("mail", event.id) == {"status": "stored"}
        if action == "remove":
            target.unlink()
        elif action == "corrupt":
            target.write_bytes(b"x")
    files.save.side_effect = FileNotFoundError
    duplicate = message(source, refs=[ref])
    await store.ingest(duplicate, files)
    assert await store.get_receipt("mail", duplicate.id) == {"status": "stored"}
    await store.ingest(lost, files)
    assert (await store.get_receipt("mail", lost.id))["status"] == "missing"
    assert await store.flush_outbox(AsyncMock(spec=Module)) == 3
