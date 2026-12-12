"""Run in the disposable raw container against its own Postgres and volume."""

import asyncio
import hashlib
import sys
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock

from alterme import Denied, Module, instance
from psycopg.conninfo import make_conninfo
from reads import register_reads
from store import Store


async def main(action, *args):
    db = instance.load().database()
    db["dbname"] = db.pop("database")
    store = Store(make_conninfo(**db), Path("/data"))
    if action == "rule":
        collector, sphere = args
        source = next(
            row
            for row in await store.list_sources()
            if row["collector"] == collector and row["key"] == "account"
        )
        await store.set_rule(source["id"], source["revision"], "read", sphere)
    elif action == "open":
        # Exercise the actual reader with the group's scope, without granting
        # records.open to the deployed assistant just for this test.
        link, expected = args
        app = Module()
        app.audit_release = AsyncMock()
        register_reads(app, lambda: store)
        req = SimpleNamespace(
            method="records.open", body={"link": link}, pass_=SimpleNamespace(read={"family"})
        )
        try:
            await app._rpc["raw.v1", "records.open"].fn(req)
        except Denied:
            assert expected == "denied"
        else:
            assert expected == "ok"
    elif action == "verify":
        async with await store.connect() as conn:
            rows = await (
                await conn.execute("""
                SELECT collector, r.id, r.version, r.external_id, r.attachments, r.body
                FROM records r JOIN sources s ON r.source_id=s.id
            """)
            ).fetchall()
        assert len(rows) == len({r["external_id"] for r in rows}) == 44
        seen = set()
        for row in rows:
            assert row["version"] == 1
            if row["attachments"]:
                (meta,) = row["attachments"]
                data = (store.attachments / meta["sha256"]).read_bytes()
                assert hashlib.sha256(data).hexdigest() == meta["sha256"]
                assert len(data) == meta["size"] == 65536
                number = int(row["body"]["subject"].split()[-1])
                assert data == hashlib.shake_256(str(number).encode()).digest(65536)
                seen.add(number)
        assert seen == set(range(42))
    else:
        raise ValueError(action)


asyncio.run(main(*sys.argv[1:]))
