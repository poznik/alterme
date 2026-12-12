"""Real channel, assistant, router, raw, NATS and Postgres. No external API."""

import asyncio
import json
import os
from pathlib import Path
from uuid import uuid4

import channel
import llm_fake
import psycopg
import pytest
import yaml
from alterme.testing import Bus, Gate, NoTestNats, connect, nats_server, run_module
from app import create_app as create_raw
from chat_data import seed_mail
from psycopg import sql
from psycopg.conninfo import make_conninfo
from router import create_app as create_router
from store import Store

from assistant import NO_EVIDENCE, create_app

MODULES = Path(__file__).resolve().parents[2]
ALICE = {"id": "m_alice", "accounts": ["101"]}
BOB = {"id": "m_bob", "accounts": ["102"]}
PLACES = [
    dict(id="pl_dm", address="101", members=[ALICE], read=["family", "work"]),
    dict(id="pl_group", address="-201", members=[ALICE, BOB], read=["family"]),
]
POLICY = {
    "providers": [{"instance": "model-a", "spheres": ["family", "work"], "daily_requests": 40}],
    "routes": [
        {
            "op": "assistant.chat",
            "max_tokens": 1024,
            "timeout_ms": 5000,
            "chain": [{"provider": "model-a", "model": "mail-test"}],
        }
    ],
}


class Bot:
    def __init__(self):
        self.updates = asyncio.Queue()
        self.idle = asyncio.Event()
        self.replies = []

    async def __call__(self, method, **params):
        if method == "getMe":
            return {"id": 900, "is_bot": True}
        if method == "getUpdates":
            self.idle.set()
            message = await self.updates.get()
            return [{"update_id": params["offset"] + 1, "message": message}]
        if method == "getChat":
            return {"id": -201, "type": "group"}
        if method == "getChatMember":
            uid = params["user_id"]
            return {
                "user": {"id": uid, "is_bot": uid == 900},
                "status": "administrator" if uid == 900 else "member",
            }
        if method == "getChatMemberCount":
            return 3
        assert method == "sendMessage"
        self.replies.append(params)

    async def ask(self, address, text):
        async with asyncio.timeout(12):
            await self.idle.wait()
            self.idle.clear()
            self.replies.clear()
            await self.updates.put(
                {
                    "chat": {"id": address, "type": "private" if address > 0 else "group"},
                    "from": {"id": 101, "is_bot": False},
                    "text": text,
                }
            )
            await self.idle.wait()
        if not self.replies:
            return None
        (reply,) = self.replies
        assert reply["chat_id"] == address
        return reply["text"]


@pytest.fixture
async def store(tmp_path):
    dsn = os.getenv("ALTERME_RAW_TEST_DSN")
    if not dsn:
        pytest.skip("set ALTERME_RAW_TEST_DSN to an isolated test Postgres")
    schema = f"chat_test_{uuid4().hex}"
    with psycopg.connect(dsn, autocommit=True) as conn:
        conn.execute(sql.SQL("CREATE SCHEMA {}").format(sql.Identifier(schema)))
        try:
            db = Store(make_conninfo(dsn, options=f"-c search_path={schema}"), tmp_path / "raw")
            await db.migrate()
            await seed_mail(db)
            yield db
        finally:
            conn.execute(sql.SQL("DROP SCHEMA {} CASCADE").format(sql.Identifier(schema)))


@pytest.fixture
async def bus():
    try:
        server = nats_server()
    except NoTestNats as exc:
        if os.getenv("ALTERME_REQUIRE_NATS"):
            raise
        pytest.skip(str(exc))
    nc = await connect(server, name="chat-tests")
    try:
        bus = Bus(nc)
        await bus.reset()
        await bus.dead_letters()
        await bus.inbox("raw")
        stream = await bus.events("raw.record.v1")
        await bus.consumer(stream, "raw", "raw.record.v1")
        for event in (
            "raw.stored.v1",
            "raw.relabeled.v1",
            "audit.release.v1",
            "ai.usage.v1",
            "audit.tool.v1",
        ):
            await bus.events(event)
        gate = Gate(proof_seed=server.seed.read_bytes())
        await gate.serve(nc)
        places = [dict(p, assistant="helper", channel="bot", write=["family"]) for p in PLACES]
        raw = yaml.safe_load((MODULES / "raw/alterme.yaml").read_text(encoding="utf-8"))

        async def rpc(msg):
            if msg.subject.endswith("places.list"):
                body = {"places": places}
            elif msg.subject.endswith("tools.list"):
                body = {"tools": [dict(t, instance="raw") for t in raw["provides"]["tools"]]}
            else:
                req = json.loads(msg.data)
                place = next(p for p in places if p["id"] == req["place"])
                claims = gate.claims(
                    bearer="helper",
                    read=place["read"],
                    write=place["write"],
                    place=place["id"],
                    sub=req["member"],
                )
                body = {
                    "pass": gate.sign(claims),
                    "exp": claims["exp"],
                    "read": claims["read"],
                    "write": claims["write"],
                    "acts": [],
                }
            await nc.publish(msg.reply, json.dumps(body).encode(), headers={"alter-status": "ok"})

        await nc.subscribe("rpc.gate.v1.places.list", cb=rpc)
        await nc.subscribe("rpc.gate.v1.pass.issue", cb=rpc)
        await nc.subscribe("rpc.core.v1.tools.list", cb=rpc)
        audit = await nc.subscribe("evt.audit.tool.v1.helper")
        await nc.flush()
        yield server, audit
    finally:
        await nc.close()


async def test_chat(tmp_path, monkeypatch, bus, store):
    server, audit = bus
    seen = []
    bot = Bot()
    monkeypatch.setattr(channel, "BotAPI", lambda client, token: bot)
    async with (
        run_module(
            create_raw(dsn=store.dsn, data_dir=store.data_dir, web_port=None),
            instance="raw",
            manifest=MODULES / "raw/alterme.yaml",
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
            manifest=MODULES / "ai-router/alterme.yaml",
            server=server,
            config=POLICY,
        ),
        run_module(
            create_app(data_dir=tmp_path / "helper"),
            instance="helper",
            manifest=MODULES / "assistant/alterme.yaml",
            server=server,
        ),
        run_module(
            channel.create_app(data_dir=tmp_path),
            instance="bot",
            manifest=MODULES / "channel-telegram/alterme.yaml",
            server=server,
            secrets={"bot_token": "900:example"},
        ),
    ):
        assert await bot.ask(-999, "Когда отчёт?") is None
        assert not seen
        personal = await bot.ask(101, "Когда сдавать отчёт?")
        assert "пятницу" in personal and "alterme://raw/records/" in personal
        assert await bot.ask(101, "Покажи ветку") == personal
        seen.clear()
        assert await bot.ask(-201, "Когда отчёт?") == NO_EVIDENCE
        family = await bot.ask(-201, "Когда поездка?")
        assert "субботу" in family and "alterme://raw/records/" in family
        assert "records.delete" not in family
        requests = json.dumps(seen, ensure_ascii=False)
        assert "пятницу" not in requests and "сдавать" not in requests
        assert personal.splitlines()[-1] not in requests
        assert "records.delete" in requests and not seen[-1]["tools"]

        # Even a direct follow-up cannot carry an old citation across a relabel.
        seen.clear()
        source = next(
            row
            for row in await store.list_sources()
            if row["collector"] == "mail-family" and row["key"] == "folder:INBOX"
        )
        await store.set_rule(source["id"], source["revision"], "read", "work")
        assert await bot.ask(-201, "Покажи ветку поездки") == NO_EVIDENCE
        assert len(seen) == 1
        assert family.splitlines()[-1] not in json.dumps(seen)
        assert "субботу" not in json.dumps(seen, ensure_ascii=False)
        calls = [json.loads((await audit.next_msg(timeout=2)).data) for _ in range(5)]
        assert [c["tool"] for c in calls] == [
            "records.search",
            "records.thread",
            "records.search",
            "records.search",
            "records.search",
        ]
        assert all(c["outcome"] == "ok" for c in calls)
        assert "отчёт" not in json.dumps(calls, ensure_ascii=False)
