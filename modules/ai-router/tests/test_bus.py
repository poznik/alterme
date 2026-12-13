"""Exercise two separately addressed connectors and the real JetStream usage stream."""

import asyncio
import json
import os
import sqlite3
from contextlib import closing
from pathlib import Path

import llm_fake
import pytest
from alterme import Denied, Module, Unavailable
from alterme.testing import Bus, NoTestNats, connect, nats_server, run_module

from ledger import Ledger
from router import create_app

MANIFEST = Path(__file__).resolve().parents[1] / "alterme.yaml"
CLIENT = {
    "id": "assistant",
    "uses": {"ai": [{"op": "assistant.chat", "kind": "llm", "mode": "sync"}]},
}
QUESTION = {
    "op": "assistant.chat",
    "messages": [{"role": "user", "content": "synthetic-question"}],
    "tools": [{"name": "raw.find", "description": "Find a message", "schema": {"type": "object"}}],
}


def policy(primary="test", backup="test", *, limit=10):
    return {
        "providers": [
            {"instance": name, "spheres": ["family"], "daily_requests": limit}
            for name in ("model-a", "model-b")
        ],
        "routes": [
            {
                "op": "assistant.chat",
                "max_tokens": 128,
                "timeout_ms": 1500,
                "chain": [
                    {"provider": "model-a", "model": primary},
                    {"provider": "model-b", "model": backup},
                ],
            }
        ],
    }


def with_mail(answer):
    return {
        **QUESTION,
        "messages": [
            *QUESTION["messages"],
            {"role": "assistant", "content": "", "tool_calls": answer["tool_calls"]},
            {
                "role": "tool",
                "content": "synthetic-work-message",
                "tool_call_id": "call_1",
                "spheres": ["work"],
            },
        ],
        "continue": {k: answer[k] for k in ("conversation", "provider")},
    }


@pytest.fixture
async def stream():
    try:
        server = nats_server()
    except NoTestNats as exc:
        if os.getenv("ALTERME_REQUIRE_NATS"):
            raise
        pytest.skip(str(exc))
    nc = await connect(server, name="ai-test")
    try:
        bus = Bus(nc)
        await bus.reset()
        await bus.events("ai.usage.v1")
        events = await nc.subscribe("evt.ai.usage.v1.router")
        yield server, nc, events
    finally:
        await nc.close()


@pytest.fixture
async def models(tmp_path, stream):
    server, nc, events = stream
    seen_a, seen_b = [], []
    async with (
        run_module(
            llm_fake.create_app(seen_a),
            instance="model-a",
            manifest=llm_fake.MANIFEST,
            server=server,
        ),
        run_module(
            llm_fake.create_app(seen_b),
            instance="model-b",
            manifest=llm_fake.MANIFEST,
            server=server,
        ),
        run_module(
            create_app(data_dir=tmp_path),
            instance="router",
            manifest=MANIFEST,
            server=server,
            config=policy(),
        ) as router,
        run_module(Module(), instance="chat", manifest=CLIENT, server=server) as client,
    ):

        async def configure(config):
            router.instance.config_file.write_text(json.dumps(config))
            reply = await nc.request("sys.router.config.changed", b"{}", timeout=3)
            assert json.loads(reply.data) == {"restart": False}

        async def ask(body=QUESTION):
            return await client.call("llm.v1", "complete", body, spheres=["family"])

        yield ask, configure, seen_a, seen_b, events


async def test_continuation_checks_tool_spheres_and_each_fallback(models, tmp_path, caplog):
    ask, configure, primary, backup, events = models
    answer = await ask()
    assert answer["provider"] == "model-a"
    assert answer["tool_calls"][0]["name"] == "raw.find"
    followup = with_mail(answer)
    with pytest.raises(Denied):
        await ask(followup)
    assert len(primary) == 1 and not backup

    # Only the preferred model may see the mail. When it fails, do not send
    # a retry to the family-only connector.
    config = policy(primary="offline")
    config["providers"][0]["spheres"].append("work")
    await configure(config)
    with pytest.raises(Unavailable):
        await ask(followup)
    assert len(primary) == 2 and not backup

    # Revoke the original provider and permit only the second one.
    config = policy()
    config["providers"][1]["spheres"].append("work")
    await configure(config)
    result = await ask(followup)
    assert result["provider"] == "model-b"
    assert result["fallback"] == [{"provider": "model-a", "reason": "policy"}]
    assert len(primary) == 2 and len(backup) == 1
    assert backup[0]["messages"][-1] == {
        "role": "tool",
        "content": "synthetic-work-message",
        "tool_call_id": "call_1",
    }
    for outcome in ("ok", "provider_error", "ok"):
        event = await events.next_msg(timeout=3)
        assert b"synthetic-" not in event.data
        usage = json.loads(event.data)
        assert set(usage) == {"kind", "op", "provider", "model", "input", "output", "ms", "outcome"}
        assert usage["outcome"] == outcome
    assert "synthetic-" not in caplog.text
    for path in tmp_path.glob("usage.sqlite*"):
        assert b"synthetic-" not in path.read_bytes()


async def test_timeout_and_quota_limit_real_attempts(models):
    ask, configure, primary, backup, _ = models
    await configure(policy(primary="slow", limit=1))
    result = await ask()
    assert result["provider"] == "model-b"
    assert result["fallback"] == [{"provider": "model-a", "reason": "timeout"}]
    with pytest.raises(Unavailable) as error:
        await ask()
    assert error.value.code == "quota"
    assert len(primary) == len(backup) == 1


async def test_usage_ack_lost_then_replayed_once_on_jetstream(tmp_path, stream, monkeypatch):
    server, nc, _ = stream
    path = tmp_path / "usage.sqlite"
    ledger = Ledger(path)
    event_id = ledger.reserve("model-a", 3, "assistant.chat", "test")
    ledger.finish(event_id, "ok", 12, {"input": 1, "output": 2})
    ledger.close()
    first = create_app(data_dir=tmp_path)
    publish = first.publish

    async def lose_ack(*args, **kwargs):
        await publish(*args, **kwargs)
        raise TimeoutError

    monkeypatch.setattr(first, "publish", lose_ack)
    async with run_module(first, instance="router", manifest=MANIFEST, server=server):
        async with asyncio.timeout(5):
            while (await first.health())["status"] != "degraded":
                await asyncio.sleep(0.01)

    second = create_app(data_dir=tmp_path)
    async with run_module(second, instance="router", manifest=MANIFEST, server=server):
        with closing(sqlite3.connect(path)) as db:
            async with asyncio.timeout(5):
                while db.execute("SELECT count(*) FROM usage_outbox").fetchone()[0]:
                    await asyncio.sleep(0.01)
            assert db.execute("SELECT count FROM attempts").fetchone() == (1,)
        assert (await second.health())["status"] == "ok"
        info = await nc.jetstream().stream_info("AI_USAGE_V1")
        assert info.state.messages == 1
        msg = await nc.jetstream().get_msg("AI_USAGE_V1", seq=1)
        assert msg.headers["Nats-Msg-Id"] == event_id


async def test_background_job_over_the_bus(tmp_path, stream):
    server, nc, _ = stream
    await Bus(nc).events("ai.job-done.v1")
    done = await nc.subscribe("evt.ai.job-done.v1.router")
    config = policy()
    config["providers"][0]["daily_jobs"] = 1
    config["routes"].append({**config["routes"][0], "op": "assistant.summary"})
    caller = {
        "id": "assistant",
        "uses": {"ai": [{"op": "assistant.summary", "kind": "llm", "mode": "job"}]},
    }
    job_body = {
        "op": "assistant.summary",
        "messages": [{"role": "user", "content": "synthetic-thread"}],
        "key": "thread-1",
    }
    seen = []
    async with (
        run_module(
            llm_fake.create_app(seen), instance="model-a", manifest=llm_fake.MANIFEST, server=server
        ),
        run_module(
            create_app(data_dir=tmp_path),
            instance="router",
            manifest=MANIFEST,
            server=server,
            config=config,
        ),
        run_module(Module(), instance="digest", manifest=caller, server=server) as client,
    ):
        # A job-only caller has no synchronous access, and the policy still applies.
        with pytest.raises(PermissionError):
            await client.call("llm.v1", "complete", QUESTION, spheres=["family"])
        with pytest.raises(Denied):
            await client.call("llm.v1", "submit", job_body, spheres=["work"])
        reply = await client.call("llm.v1", "submit", job_body, spheres=["family"])
        assert await client.call("llm.v1", "submit", job_body, spheres=["family"]) == reply
        event = await done.next_msg(timeout=5)
        assert b"synthetic-" not in event.data
        assert json.loads(event.data) == {
            "job": reply["job"],
            "op": "assistant.summary",
            "status": "done",
        }
        assert event.headers["ce-alterspheres"] == "family"
        answer = await client.call(
            "llm.v1", "result", {"op": "assistant.summary", "job": reply["job"]}
        )
        assert answer["status"] == "done"
        assert answer["result"]["content"] == "Example"
        assert seen[0]["tools"] == []
        assert len(seen) == 1
