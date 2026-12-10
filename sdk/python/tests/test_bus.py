"""The SDK on a real NATS: requests, events, dead letters, files, health, settings, stop."""

import asyncio
import json
import time

import pytest

import alterme.module as module_mod
from alterme import (
    BadRequest,
    Conflict,
    Denied,
    FileCorrupted,
    FileRef,
    Internal,
    Module,
    NotFound,
    RestartRequired,
    Timeout,
    Unavailable,
    envelope,
)
from alterme.testing import run_module

ECHO = {
    "manifest": 1,
    "id": "echo",
    "provides": {
        "rpc": [{"interface": "echo.v1", "methods": ["say", "fail", "slow", "secret"]}],
        "events": ["echo.said.v1"],
    },
    "uses": {"rpc": [{"interface": "echo.v1", "methods": ["say", "fail", "slow", "secret"]}]},
    "data": {"access": "pass"},
}
INBOX_ONLY = {"manifest": 1, "id": "listener", "data": {"access": "none"}}
LISTENER = {
    "manifest": 1,
    "id": "listener",
    "uses": {"events": ["echo.said.v1"]},
    "data": {"access": "none"},
}

FAILURES = {
    "bad_request": BadRequest,
    "not_found": NotFound,
    "conflict": Conflict,
    "unavailable": Unavailable,
    "timeout": Timeout,
}


def echo_app(schemas_dir=None) -> Module:
    app = Module(schemas_dir=schemas_dir)

    @app.rpc("echo.v1", "say")
    async def say(req):
        return {"said": req.body, "by": req.source}

    @app.rpc("echo.v1", "fail")
    async def fail(req):
        if req.body["status"] == "crash":
            raise RuntimeError("private detail")
        if req.body["status"] == "unavailable":
            raise Unavailable(retry_after=7)
        raise FAILURES[req.body["status"]]("no luck")

    @app.rpc("echo.v1", "slow")
    async def slow(req):
        await asyncio.sleep(2)
        return {}

    @app.rpc("echo.v1", "secret", needs_pass=True)
    async def secret(req):
        req.pass_.require_read(["family"])
        return {"sub": req.pass_.sub}

    return app


async def test_request_reply_by_group_and_by_instance(bus, server):
    async with (
        run_module(echo_app(), instance="echo-a", manifest=ECHO, server=server) as a,
        run_module(echo_app(), instance="echo-b", manifest=ECHO, server=server),
    ):
        got = await a.call("echo.v1", "say", "привет")
        assert got["said"] == "привет"
        assert got["by"] == "echo-a"
        assert (await a.call("echo.v1", "say", 1, instance="echo-b"))["said"] == 1


async def test_error_statuses(bus, server):
    async with run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app:
        for status, cls in FAILURES.items():
            with pytest.raises(cls):
                await app.call("echo.v1", "fail", {"status": status})
        with pytest.raises(Unavailable) as info:
            await app.call("echo.v1", "fail", {"status": "unavailable"})
        assert info.value.retry_after == 7
        with pytest.raises(Internal) as crash:
            await app.call("echo.v1", "fail", {"status": "crash"})
        assert "private" not in crash.value.message
        with pytest.raises(Timeout):
            await app.call("echo.v1", "slow", {}, timeout=0.3)
        with pytest.raises(Unavailable):
            await app.call("echo.v1", "say", {}, instance="nobody")
        with pytest.raises(PermissionError):
            await app.call("raw.v1", "records.get", {})


async def test_bad_request_by_schema_and_envelope(bus, server, nc, tmp_path):
    folder = tmp_path / "echo" / "v1"
    folder.mkdir(parents=True)
    (folder / "say.request.schema.json").write_text(
        json.dumps(
            {"type": "object", "required": ["text"], "properties": {"text": {"type": "string"}}}
        )
    )
    async with run_module(echo_app(tmp_path), instance="echo", manifest=ECHO, server=server) as app:
        assert (await app.call("echo.v1", "say", {"text": "ок"}))["said"] == {"text": "ок"}
        with pytest.raises(BadRequest) as info:
            await app.call("echo.v1", "say", {"text": 5})
        assert "text" in info.value.details["errors"][0]
        reply = await nc.request("rpc.echo.v1.say", b"{}", headers={"x-chat-id": "1"}, timeout=2)
        assert reply.headers["alter-status"] == "bad_request"
        headers = envelope.build(instance="echo", type="echo.fail.v1")
        reply = await nc.request("rpc.echo.v1.say", b"{}", headers=headers, timeout=2)
        assert reply.headers["alter-status"] == "bad_request"


async def test_pass_on_requests(bus, server, gate):
    async with run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app:
        token = gate.issue(bearer="echo", read=["family"], sub="m_bob")
        assert await app.call("echo.v1", "secret", {}, pass_=token) == {"sub": "m_bob"}
        with pytest.raises(Denied):
            await app.call("echo.v1", "secret", {})
        with pytest.raises(Denied):
            await app.call("echo.v1", "secret", {}, pass_=gate.issue(bearer="echo", read=["work"]))
        with pytest.raises(Denied):
            await app.call(
                "echo.v1", "secret", {}, pass_=gate.issue(bearer="other", read=["family"])
            )


async def test_gate_down_is_unavailable(bus, server, gate):
    await gate.down()
    async with run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app:
        with pytest.raises(Unavailable):
            await app.call("echo.v1", "secret", {}, pass_=gate.issue(bearer="echo"))


async def test_publish_dedup_and_handle(bus, server):
    stream = await bus.events("echo.said.v1")
    await bus.consumer(stream, "listener", "echo.said.v1")
    seen = []
    listener = Module()

    @listener.event("echo.said.v1")
    async def on_said(evt):
        seen.append((evt.id, evt.body, evt.source, evt.spheres))

    async with (
        run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app,
        run_module(listener, instance="listener", manifest=LISTENER, server=server),
    ):
        event_id = await app.publish("echo.said.v1", {"text": "раз"}, spheres=["family"])
        headers = envelope.build(instance="echo", type="echo.said.v1", id=event_id, msg_id=True)
        await bus.js.publish("evt.echo.said.v1.echo", b"{}", headers=headers)  # duplicate
        with pytest.raises(PermissionError):
            await app.publish("echo.other.v1", {})
        await wait_for(lambda: seen)
        await asyncio.sleep(0.3)
    assert seen == [(event_id, {"text": "раз"}, "echo", ("family",))]
    info = await bus.js.stream_info(stream)
    assert info.state.messages == 1


async def test_retries_then_dead_letter(bus, server, monkeypatch):
    monkeypatch.setattr(module_mod, "RETRY_DELAYS", (0.05, 0.05, 0.05, 0.05))
    stream = await bus.events("echo.said.v1")
    await bus.dead_letters()
    await bus.consumer(stream, "listener", "echo.said.v1")
    deliveries = []
    listener = Module()

    @listener.event("echo.said.v1")
    async def on_said(evt):
        deliveries.append(evt.delivery)
        raise ValueError("cannot")

    async with (
        run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app,
        run_module(listener, instance="listener", manifest=LISTENER, server=server),
    ):
        event_id = await app.publish("echo.said.v1", {"text": "раз"}, spheres=["family"])
        await wait_for(lambda: len(deliveries) >= 5)
        dead = await wait_dead_letter(bus)
    assert deliveries == [1, 2, 3, 4, 5]
    assert dead.subject == "evt.sys.dead-letter.v1.listener"
    assert dead.headers["ce-id"] == event_id
    assert dead.headers["alter-dl-reason"] == "handler"
    assert dead.headers["alter-dl-error"] == "ValueError"
    assert dead.headers["alter-dl-deliveries"] == "5"
    assert dead.headers["alter-dl-consumer"] == "listener--echo-said-v1"
    assert dead.headers["alter-dl-subject"] == "evt.echo.said.v1.echo"
    assert json.loads(dead.data) == {"text": "раз"}


async def test_broken_envelope_goes_to_dead_letters_at_once(bus, server):
    stream = await bus.events("echo.said.v1")
    await bus.dead_letters()
    await bus.consumer(stream, "listener", "echo.said.v1")
    calls = []
    listener = Module()

    @listener.event("echo.said.v1")
    async def on_said(evt):
        calls.append(evt)

    async with run_module(listener, instance="listener", manifest=LISTENER, server=server):
        await bus.js.publish("evt.echo.said.v1.echo", b"{}", headers={"ce-id": "nope"})
        dead = await wait_dead_letter(bus)
    assert dead.headers["alter-dl-reason"] == "envelope"
    assert dead.headers["alter-dl-deliveries"] == "1"
    assert not calls


async def test_forged_source_on_event_goes_to_dead_letters(bus, server):
    stream = await bus.events("echo.said.v1")
    await bus.dead_letters()
    await bus.consumer(stream, "listener", "echo.said.v1")
    calls = []
    listener = Module()

    @listener.event("echo.said.v1")
    async def on_said(evt):
        calls.append(evt)

    async with run_module(listener, instance="listener", manifest=LISTENER, server=server):
        headers = envelope.build(instance="raw", type="echo.said.v1", msg_id=True)
        await bus.js.publish("evt.echo.said.v1.echo", b"{}", headers=headers)
        dead = await wait_dead_letter(bus)
    assert dead.headers["alter-dl-reason"] == "envelope"
    assert not calls


async def test_forged_source_on_request(server, nc):
    async with run_module(echo_app(), instance="echo", manifest=ECHO, server=server):
        headers = envelope.build(instance="raw", type="echo.say.v1")
        sub = await nc.subscribe("_INBOX.echo.forged", max_msgs=1)
        await nc.publish("rpc.echo.v1.say", b"{}", reply="_INBOX.echo.forged", headers=headers)
        reply = await sub.next_msg(timeout=2)
        assert reply.headers["alter-status"] == "bad_request"
        sub = await nc.subscribe("_INBOX.raw.honest", max_msgs=1)
        await nc.publish("rpc.echo.v1.say", b"{}", reply="_INBOX.raw.honest", headers=headers)
        reply = await sub.next_msg(timeout=2)
        assert reply.headers["alter-status"] == "ok"


async def test_long_handler_keeps_its_message(bus, server, monkeypatch):
    monkeypatch.setattr(module_mod, "IN_PROGRESS_EVERY", 0.3)
    stream = await bus.events("echo.said.v1")
    await bus.consumer(stream, "listener", "echo.said.v1", ack_wait=1.0)
    deliveries = []
    listener = Module()

    @listener.event("echo.said.v1")
    async def on_said(evt):
        deliveries.append(evt.delivery)
        await asyncio.sleep(2.5)

    async with (
        run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app,
        run_module(listener, instance="listener", manifest=LISTENER, server=server),
    ):
        await app.publish("echo.said.v1", {}, spheres=["family"])
        await wait_for(lambda: deliveries)
        await asyncio.sleep(3)
    assert deliveries == [1]


async def test_stop_finishes_started_and_returns_the_rest(bus, server):
    stream = await bus.events("echo.said.v1")
    consumer = await bus.consumer(stream, "listener", "echo.said.v1")
    done = []
    listener = Module()

    @listener.event("echo.said.v1")
    async def on_said(evt):
        await asyncio.sleep(0.5)
        done.append(evt.body["n"])

    async with run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app:
        for n in range(3):
            await app.publish("echo.said.v1", {"n": n}, spheres=["family"])
        async with run_module(listener, instance="listener", manifest=LISTENER, server=server):
            await asyncio.sleep(0.2)  # the first one is being handled
    assert done == [0]
    info = await bus.js.consumer_info(stream, consumer)
    assert info.num_ack_pending == 0
    assert info.num_pending == 2


async def test_stop_gives_back_unfinished(bus, server):
    stream = await bus.events("echo.said.v1")
    await bus.consumer(stream, "listener", "echo.said.v1")
    deliveries = []

    def listener_app(sleep: float) -> Module:
        listener = Module()

        @listener.event("echo.said.v1")
        async def on_said(evt):
            deliveries.append(evt.delivery)
            await asyncio.sleep(sleep)

        return listener

    async with run_module(echo_app(), instance="echo", manifest=ECHO, server=server) as app:
        await app.publish("echo.said.v1", {}, spheres=["family"])
        async with run_module(
            listener_app(30), instance="listener", manifest=LISTENER, server=server, grace=0.5
        ):
            await wait_for(lambda: deliveries)
        # Given back with nak: the next start gets it at once, not after ack_wait.
        async with run_module(
            listener_app(0), instance="listener", manifest=LISTENER, server=server
        ):
            await wait_for(lambda: len(deliveries) == 2, timeout=5)
    assert deliveries == [1, 2]


async def test_files(bus, server, tmp_path):
    await bus.inbox("listener")
    listener = Module()
    sender = echo_app()
    async with (
        run_module(sender, instance="echo", manifest=ECHO, server=server),
        run_module(listener, instance="listener", manifest=INBOX_ONLY, server=server),
    ):
        data = bytes(range(256)) * 2000  # several chunks
        ref = await sender.files.put("in-listener", data, content_type="application/octet-stream")
        assert ref.size == len(data)
        assert FileRef.from_json(ref.to_json()) == ref
        assert await listener.files.read(ref) == data
        target = await listener.files.save(ref, tmp_path / "file")
        assert target.read_bytes() == data
        with pytest.raises(PermissionError):
            await sender.files.read(ref)
        broken = FileRef(ref.bucket, ref.key, ref.size, "0" * 64, ref.content_type)
        with pytest.raises(FileCorrupted):
            await listener.files.read(broken)
        with pytest.raises(FileCorrupted):
            await listener.files.save(broken, tmp_path / "broken")
        assert not (tmp_path / "broken").exists()
        assert not (tmp_path / "broken.partial").exists()


async def test_health(bus, server, nc, monkeypatch):
    monkeypatch.setattr(module_mod, "CHECK_TIMEOUT", 0.5)
    beats = []

    async def beat(msg):
        beats.append(msg)

    sub = await nc.subscribe("sys.echo.health", cb=beat)
    app = echo_app()

    @app.check("database")
    async def database():
        return "ok"

    @app.check("telegram")
    async def telegram():
        return "degraded", "no link for 2 min"

    @app.check("hung")
    async def hung():
        await asyncio.sleep(10)

    async with run_module(app, instance="echo", manifest=ECHO, server=server):
        await wait_for(lambda: beats, timeout=8)
    await sub.unsubscribe()
    body = json.loads(beats[0].data)
    assert body["status"] == "failing"
    by_name = {c["name"]: c for c in body["checks"]}
    assert by_name["database"]["status"] == "ok"
    assert by_name["telegram"] == {
        "name": "telegram",
        "status": "degraded",
        "message": "no link for 2 min",
    }
    assert by_name["hung"]["status"] == "failing"


async def test_config_changed(bus, server, nc):
    app = echo_app()
    applied = []

    @app.on_config
    async def reconfigure(cfg):
        if cfg.get("mode") == "restart":
            raise RestartRequired
        applied.append(cfg)

    async with run_module(
        app, instance="echo", manifest=ECHO, server=server, config={"mode": "a"}
    ) as running:
        assert running.config == {"mode": "a"}
        (running.instance.config_file).write_text(json.dumps({"mode": "b"}))
        reply = await nc.request("sys.echo.config.changed", b"", timeout=2)
        assert json.loads(reply.data) == {"restart": False}
        assert running.config == {"mode": "b"}
        (running.instance.config_file).write_text(json.dumps({"mode": "restart"}))
        reply = await nc.request("sys.echo.config.changed", b"", timeout=2)
        assert json.loads(reply.data) == {"restart": True}
        assert running.config == {"mode": "b"}
    assert applied == [{"mode": "b"}]

    plain = echo_app()
    async with run_module(plain, instance="echo", manifest=ECHO, server=server):
        reply = await nc.request("sys.echo.config.changed", b"", timeout=2)
        assert json.loads(reply.data) == {"restart": True}


async def test_restored(bus, server, nc):
    app = echo_app()
    calls = []

    @app.on_restored
    async def restored():
        calls.append(True)

    async with run_module(app, instance="echo", manifest=ECHO, server=server):
        reply = await nc.request("sys.echo.restored", b"", timeout=2)
        assert reply.headers["alter-status"] == "ok"
    assert calls == [True]


async def test_manifest_mismatch_stops_start(bus, server):
    from alterme import ManifestMismatch

    app = echo_app()

    @app.event("echo.said.v1")
    async def on_said(evt):
        pass

    with pytest.raises(ManifestMismatch):
        async with run_module(app, instance="echo", manifest=ECHO, server=server):
            pass


# -- helpers -----------------------------------------------------------------------------


async def wait_for(predicate, timeout: float = 10.0) -> None:
    deadline = time.monotonic() + timeout
    while not predicate():
        if time.monotonic() > deadline:
            raise AssertionError("timed out waiting")
        await asyncio.sleep(0.05)


async def wait_dead_letter(bus, timeout: float = 10.0):
    sub = await bus.js.pull_subscribe("evt.sys.dead-letter.v1.*", stream="DEAD_LETTER")
    msgs = await sub.fetch(1, timeout=timeout)
    await sub.unsubscribe()
    return msgs[0]


async def test_failed_start_closes_the_connection(bus, server):
    """No consumer for the event: start fails and leaves nothing behind."""
    listener = Module()

    @listener.event("echo.said.v1")
    async def on_said(evt):
        pass

    with pytest.raises(RuntimeError, match="no stream or consumer listener--echo-said-v1"):
        async with run_module(listener, instance="listener", manifest=LISTENER, server=server):
            pass
    assert listener._nc is None


async def test_gate_issue_service_and_canary_handler(bus, server, nc, gate):
    owner_manifest = {
        "manifest": 1,
        "id": "owner-mod",
        "data": {"access": "pass", "owner": True},
    }
    missing_canary = Module()
    with pytest.raises(Exception, match="@canary"):
        async with run_module(
            missing_canary, instance="owner-mod", manifest=owner_manifest, server=server
        ):
            pass

    app = Module()

    @app.canary
    async def on_canary(pass_, foreign):
        assert pass_.kind == "canary"
        return [["family"]]

    # Fake gate responder on NATS for pass.issue & pass.service
    async def on_issue(msg):
        tok = gate.issue(bearer="owner-mod", read=["family"])
        body = {
            "pass": tok,
            "exp": int(time.time()) + 300,
            "read": ["family"],
            "write": [],
            "acts": [],
        }
        await nc.publish(msg.reply, json.dumps(body).encode(), headers={"alter-status": "ok"})

    async def on_service(msg):
        tok = gate.issue(
            kind="service", place=None, bearer="owner-mod", read=["work"], write=["work"]
        )
        body = {
            "pass": tok,
            "exp": int(time.time()) + 300,
            "read": ["work"],
            "write": ["work"],
            "acts": [],
        }
        await nc.publish(msg.reply, json.dumps(body).encode(), headers={"alter-status": "ok"})

    s1 = await nc.subscribe("rpc.gate.v1.pass.issue", cb=on_issue)
    s2 = await nc.subscribe("rpc.gate.v1.pass.service", cb=on_service)
    try:
        async with run_module(app, instance="owner-mod", manifest=owner_manifest, server=server):
            issued = await app.passes.issue("pl_test", "m_alice")
            assert issued.read == {"family"}
            svc_pass = await app.passes.service()
            assert svc_pass.read == {"work"}

            # Gate sends a canary check -> ok
            ctok = gate.issue(kind="canary", sub="gate", place=None, bearer="gate", read=["family"])
            headers = envelope.build(instance="gate", type="sys.canary.v1")
            sub = await nc.subscribe("_INBOX.gate.c1", max_msgs=1)
            await nc.publish(
                "sys.owner-mod.canary",
                json.dumps({"pass": ctok, "foreign": ["work"]}).encode(),
                reply="_INBOX.gate.c1",
                headers=headers,
            )
            rep = await sub.next_msg(timeout=2)
            assert rep.headers["alter-status"] == "ok"
            assert json.loads(rep.data) == {"released": [["family"]]}

            # Impostor cannot trigger canary
            bad_headers = envelope.build(instance="evil", type="sys.canary.v1")
            sub2 = await nc.subscribe("_INBOX.evil.c2", max_msgs=1)
            await nc.publish(
                "sys.owner-mod.canary",
                json.dumps({"pass": ctok, "foreign": ["work"]}).encode(),
                reply="_INBOX.evil.c2",
                headers=bad_headers,
            )
            rep2 = await sub2.next_msg(timeout=2)
            assert rep2.headers["alter-status"] == "denied"
    finally:
        await s1.unsubscribe()
        await s2.unsubscribe()
