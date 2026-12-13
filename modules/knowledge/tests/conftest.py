import os
from pathlib import Path
from uuid import uuid4

import jwt
import psycopg
import pytest
import yaml
from alterme import Module, envelope, ulid
from alterme.testing import Bus, Gate, NoTestNats, connect, nats_server, run_module
from psycopg import sql
from psycopg.conninfo import make_conninfo

from app import create_app
from store import Store

MANIFEST = Path(__file__).resolve().parents[1] / "alterme.yaml"
METHODS = yaml.safe_load(MANIFEST.read_text(encoding="utf-8"))["provides"]["rpc"][0]["methods"]


@pytest.fixture
def knowledge_dsn():
    dsn = os.getenv("ALTERME_KNOWLEDGE_TEST_DSN")
    if not dsn:
        pytest.skip("set ALTERME_KNOWLEDGE_TEST_DSN to an isolated test Postgres")
    name = f"knowledge_test_{uuid4().hex}"
    with psycopg.connect(dsn, autocommit=True) as conn:
        conn.execute(sql.SQL("CREATE SCHEMA {}").format(sql.Identifier(name)))
        try:
            yield make_conninfo(dsn, options=f"-c search_path={name}")
        finally:
            conn.execute(sql.SQL("DROP SCHEMA {} CASCADE").format(sql.Identifier(name)))


@pytest.fixture
async def store(knowledge_dsn):
    database = Store(knowledge_dsn)
    await database.migrate()
    return database


class FakeRaw:
    """Answers ``raw.v1 sources.revisions`` from a table the test changes."""

    def __init__(self) -> None:
        self.sources: dict[str, dict] = {}
        self.calls: list[list[str]] = []
        self.kinds: list[str] = []
        self.status = "ok"
        self._sub = None

    def add(self, sphere: str, revision: int = 1) -> str:
        source = ulid.new()
        self.sources[source] = {"revision": revision, "sphere": sphere, "mode": "read"}
        return source

    def relabel(self, source: str, sphere: str | None) -> None:
        current = self.sources[source]
        current["revision"] += 1
        current["sphere"] = sphere
        current["mode"] = "read" if sphere else "skip"

    def ref(self, source: str) -> dict:
        return {
            "record": ulid.new(),
            "version": 1,
            "source": source,
            "revision": self.sources[source]["revision"],
        }

    async def serve(self, nc) -> None:
        async def answer(msg) -> None:
            body = envelope.decode_body(msg.data)
            token = (msg.headers or {}).get(envelope.PASS)
            claims = jwt.decode(token, options={"verify_signature": False}) if token else {}
            self.kinds.append(claims.get("kind", ""))
            read = set(claims.get("read", []))
            self.calls.append(body["ids"])
            if self.status != "ok":
                headers = {"content-type": "application/json", "alter-status": self.status}
                await nc.publish(msg.reply, b'{"code":"x","message":"x"}', headers=headers)
                return
            out = []
            for source in body["ids"]:
                row = self.sources.get(source)
                if row is None:
                    continue
                item = {"id": source, "revision": row["revision"], "mode": "closed"}
                if row["mode"] == "read" and row["sphere"] in read:
                    item.update(mode="read", sphere=row["sphere"])
                out.append(item)
            headers = {"content-type": "application/json", "alter-status": "ok"}
            await nc.publish(msg.reply, envelope.encode_body({"sources": out}), headers=headers)

        self._sub = await nc.subscribe("rpc.raw.v1.sources.revisions", queue="raw.v1", cb=answer)
        await nc.flush()


async def prepare_bus(nc) -> None:
    bus = Bus(nc)
    for event_type in ("knowledge.changed.v1", "knowledge.proposal.v1", "audit.release.v1"):
        await bus.events(event_type)


CALLER = {
    "id": "atlas",
    "data": {"access": "pass"},
    "uses": {
        "rpc": [
            {"interface": "knowledge.v1", "methods": METHODS},
            {"interface": "button.v1", "methods": ["press"]},
        ]
    },
}


@pytest.fixture
async def bus(store):
    try:
        server = nats_server()
    except NoTestNats as exc:
        if os.getenv("ALTERME_REQUIRE_NATS"):
            raise
        pytest.skip(str(exc))
    nc = await connect(server, name="knowledge-tests")
    try:
        await Bus(nc).reset()
        await prepare_bus(nc)
        gate = Gate(proof_seed=server.seed.read_bytes())
        gate.service_spheres["knowledge"] = ["family", "work"]
        await gate.serve(nc)
        raw = FakeRaw()
        await raw.serve(nc)
        app = create_app(dsn=store.dsn)
        async with (
            run_module(app, instance="knowledge", manifest=MANIFEST, server=server),
            run_module(Module(), instance="atlas", manifest=CALLER, server=server) as caller,
        ):
            yield caller, gate, raw
    finally:
        await nc.close()
