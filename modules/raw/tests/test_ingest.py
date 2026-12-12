import asyncio

import pytest
from alterme import Denied, FileRef, Module, ulid
from alterme.ingest import Message, check_source, get_receipt, publish_message
from alterme.testing import connect, nats_server, run_module

from store import Store

MAIL = {
    "id": "mail",
    "kind": "collector",
    "data": {"access": "none"},
    "uses": {"rpc": [{"interface": "raw.v1", "methods": ["sources.check", "receipts.get"]}]},
    "provides": {"events": ["raw.record.v1"]},
}


async def test_real_receipts_retries_and_revocation(store, raw_bus):
    reader, gate = raw_bus
    token = gate.issue(bearer="reader", read=["family"])
    async with (
        run_module(Module(), instance="alpha", manifest=MAIL, server=nats_server()) as a,
        run_module(Module(), instance="beta", manifest=MAIL, server=nats_server()) as b,
    ):
        assert (await check_source(a, "inbox", "folder")).mode == "pending"
        root, _ = await store.list_sources()
        await store.set_rule(root["id"], root["revision"], "read", "family")
        assert (await check_source(b, "inbox", "folder")).mode == "pending"
        rule = await check_source(a, "inbox", "folder")
        content = b"example attachment"

        async def send(*, expire=False):
            async def load():
                ref = await a.files.put("in-raw", content, content_type="text/plain")
                if expire:
                    # The isolated broker expires the object, not the reading module.
                    admin = await connect(nats_server(), name="expiry")
                    try:
                        objects = await admin.jetstream().object_store("in-raw")
                        await objects.delete(ref.key)
                    finally:
                        await admin.close()
                return Message("2026-01-02T03:04:05Z", {"text": "Книгами"}, (ref,))

            attempt = ulid.new()
            await publish_message(
                a, rule, event_id=attempt, external_id="1", external_version="1", load=load
            )
            async with asyncio.timeout(5):
                while (receipt := await get_receipt(a, attempt)).status == "pending":
                    await asyncio.sleep(0.02)
            assert (await get_receipt(b, attempt)).status == "pending"
            return attempt, receipt

        _, lost = await send(expire=True)
        assert lost.status == "missing" and lost.missing == (0,)
        attempt, saved = await send()
        assert saved.stored
        assert (await send())[1].stored
        reopened = Store(store.dsn, store.data_dir)
        await reopened.migrate()
        assert await reopened.get_receipt("alpha", attempt) == {"status": "stored"}
        hits = await reader.call("raw.v1", "records.search", {"text": "книга"}, pass_=token)
        (record,) = hits["records"]
        assert record["version"] == 1
        result = await reader.call(
            "raw.v1", "records.attachment", {"id": record["id"], "n": 0}, pass_=token
        )
        assert await reader.files.read(FileRef.from_json(result)) == content
        await store.set_rule(record["source"], record["revision"], "read", "work")
        assert (await send())[1].status == "stale"
        with pytest.raises(Denied):
            await reader.call("raw.v1", "records.open", {"link": record["link"]}, pass_=token)
