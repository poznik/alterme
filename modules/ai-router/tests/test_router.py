import asyncio
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock

import pytest
import yaml
from alterme import BadRequest, Denied, Request, Timeout, Unavailable, ulid
from alterme.instance import Manifest
from alterme.schemas import find

import validation
from ledger import Ledger
from router import Router, create_app

TOOL = {"name": "raw.find", "description": "Read mail", "schema": {"type": "object"}}
CALL = {"id": "call_1", "name": "raw.find", "arguments": {}}
ANSWER = {
    "content": "private-answer",
    "tool_calls": [],
    "usage": {"input": 3, "output": 4},
}


def policy(*names, limit=10, timeout=1000):
    return {
        "providers": [
            {"instance": name, "spheres": ["family"], "daily_requests": limit} for name in names
        ],
        "routes": [
            {
                "op": "assistant.chat",
                "max_tokens": 64,
                "timeout_ms": timeout,
                "chain": [{"provider": name, "model": "example-model"} for name in names],
            }
        ],
    }


def request(*spheres, source="alice", previous=None):
    body = {
        "op": "assistant.chat",
        "messages": [{"role": "user", "content": "private-text"}],
    }
    if previous:
        body["continue"] = {key: previous[key] for key in ("provider", "conversation")}
        body["messages"].append(
            {
                "role": "assistant",
                "content": previous["content"],
                "tool_calls": previous["tool_calls"],
            }
        )
    return Request("llm.v1", "complete", body, SimpleNamespace(instance=source, spheres=spheres))


def tool_result():
    return {
        "role": "tool",
        "content": "private-mail",
        "tool_call_id": "call_1",
        "spheres": ["work"],
    }


@pytest.fixture
async def router(tmp_path):
    app = SimpleNamespace(call=AsyncMock(return_value=ANSWER), publish=AsyncMock())
    router = Router(app, Ledger(tmp_path / "usage.sqlite"))
    router.configure(policy("first", "second"))
    yield router
    await router.close()


def test_manifest(tmp_path):
    path = Path(__file__).parents[1] / "alterme.yaml"
    data = yaml.safe_load(path.read_text(encoding="utf-8"))
    find([], "manifest", "v1", "manifest").validate(data)
    manifest = Manifest.from_dict(data)
    app = create_app(data_dir=tmp_path)
    manifest.check(set(app._rpc), set(), has_canary=False)
    assert manifest.provides_events == {"ai.usage.v1", "ai.job-done.v1"}
    assert manifest.uses_rpc == {"llm-provider.v1": {"complete"}}


@pytest.mark.parametrize(
    "key,value",
    [
        ("timeout_ms", 99),
        ("timeout_ms", 120001),
        ("max_tokens", 0),
        ("max_tokens", 8193),
        ("op", "assistant.*"),
        ("chain", []),
        ("chain", [{"provider": "first", "model": "m"}] * 9),
        ("chain", [{"provider": "first", "model": "example\n"}]),
        ("chain", [{"provider": "first", "model": "example/model"}]),
        ("chain", [{"provider": "unknown", "model": "example"}]),
    ],
)
def test_bad_route(key, value):
    config = policy("first")
    config["routes"][0][key] = value
    with pytest.raises(ValueError):
        validation.policy(config)


async def test_invalid_reload_closes_access(router):
    for config in [
        policy("first", limit=0),
        policy("first", limit=1000001),
        policy("first", "first"),
    ]:
        with pytest.raises(ValueError):
            router.configure(config)
        with pytest.raises(Denied):
            await router.complete(request("family"))
    router.app.call.assert_not_called()


async def test_expired_conversation_denied_and_purged(router):
    first = await router.complete(request("family"))
    db = router.ledger.db
    with db:
        db.execute("UPDATE conversations SET expires = unixepoch()")
    with pytest.raises(Denied):
        await router.complete(request("family", previous=first))
    router.app.call.assert_awaited_once()
    await router.complete(request("family"))
    assert db.execute("SELECT COUNT(*) FROM conversations").fetchone()[0] == 1


async def test_cancelled_attempt_debited_and_recorded(router):
    started = asyncio.Event()

    async def hang(*args, **kwargs):
        started.set()
        await asyncio.Event().wait()

    router.configure(policy("first", "second", limit=1))
    router.app.call.side_effect = hang
    task = asyncio.create_task(router.complete(request("family")))
    await asyncio.wait_for(started.wait(), 1)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    router.app.call.side_effect = None
    result = await router.complete(request("family"))
    assert result["fallback"] == [{"provider": "first", "reason": "quota"}]
    await router.close()
    events = [call.args[1] for call in router.app.publish.await_args_list]
    assert [event["outcome"] for event in events] == ["timeout", "ok"]


async def test_default_and_unknown_denied(router):
    with pytest.raises(Denied):
        await router.complete(request())
    with pytest.raises(Denied):
        await router.complete(request("family", "work"))
    unknown = request("family")
    unknown.body["op"] = "other.chat"
    with pytest.raises(Denied):
        await router.complete(unknown)
    router.configure({})
    with pytest.raises(Denied):
        await router.complete(request("family"))
    router.app.call.assert_not_called()
    router.app.publish.assert_not_called()


async def test_tool_labels_and_continuation_across_restart(router, tmp_path):
    config = policy("first", "second")
    config["providers"][1]["spheres"].append("work")
    router.configure(config)
    router.app.call.side_effect = [{**ANSWER, "tool_calls": [CALL]}, ANSWER]
    req = request("family")
    req.body["tools"] = [TOOL]
    first = await router.complete(req)
    assert first["provider"] == "first"
    follow = request("family", previous=first)
    follow.body["messages"].append(tool_result())
    second = await router.complete(follow)
    assert second["provider"] == "second"
    assert second["fallback"] == [{"provider": "first", "reason": "policy"}]
    wire = router.app.call.await_args
    assert wire.args[:2] == ("llm-provider.v1", "complete")
    assert wire.kwargs["instance"] == "second"
    body = wire.args[2]
    assert set(body) == {"model", "messages", "tools", "max_tokens", "timeout_ms"}
    assert "spheres" not in body["messages"][-1]
    assert body["max_tokens"] == 64
    await router.close()
    assert b"private-" not in (tmp_path / "usage.sqlite").read_bytes()
    router.ledger = Ledger(tmp_path / "usage.sqlite")
    with pytest.raises(Denied):
        await router.complete(request("family", source="bob", previous=second))
    router.configure(policy("first", "second"))
    with pytest.raises(Denied):
        await router.complete(request("family", previous=second))
    assert router.app.call.await_count == 2


@pytest.mark.parametrize("labels", [None, [], ["Bad"], "work"])
async def test_invalid_tool_labels(router, labels):
    req = request("family")
    tool = tool_result()
    if labels is None:
        del tool["spheres"]
    else:
        tool["spheres"] = labels
    req.body["messages"].extend([{"role": "assistant", "content": "", "tool_calls": [CALL]}, tool])
    with pytest.raises(BadRequest):
        await router.complete(req)
    router.app.call.assert_not_called()


async def test_reject_unsupported_options(router):
    for option in [
        {"tools": [dict(TOOL, kind="write")]},
        {"stream": True},
        {"model": "other"},
    ]:
        req = request("family")
        req.body.update(option)
        with pytest.raises(BadRequest):
            await router.complete(req)
    router.app.call.assert_not_called()


async def test_permissions_can_change_during_attempt(router):
    async def revoke(*args, **kwargs):
        config = policy("first", "second")
        config["providers"][1]["spheres"] = []
        router.configure(config)
        raise Timeout()

    router.app.call.side_effect = revoke
    with pytest.raises(Unavailable) as error:
        await router.complete(request("family"))
    assert error.value.code == "timeout"
    router.app.call.assert_awaited_once()


async def test_shared_time_and_sticky_fallback(router):
    async def answer(*args, instance, **kwargs):
        if instance == "first":
            await asyncio.sleep(0.02)
            raise Unavailable("private-error", code="rate")
        return ANSWER

    router.app.call.side_effect = answer
    first = await router.complete(request("family"))
    assert first["fallback"] == [{"provider": "first", "reason": "rate"}]
    calls = router.app.call.await_args_list
    assert 0 < calls[0].kwargs["timeout"] <= 0.5
    assert 0.5 < calls[1].kwargs["timeout"] <= 0.99
    second = await router.complete(request("family", previous=first))
    assert second["provider"] == "second" and second["fallback"] == []
    await router.close()
    events = [call.args[1] for call in router.app.publish.await_args_list]
    assert [event["outcome"] for event in events] == ["rate", "ok", "ok"]
    assert [event["input"] for event in events] == [None, 3, 3]
    assert "private-" not in str(events)


async def test_timeout_leaves_time_for_fallback(router):
    async def hang(*args, instance, **kwargs):
        if instance == "second":
            return ANSWER
        await asyncio.Event().wait()

    router.configure(policy("first", "second", timeout=300))
    router.app.call.side_effect = hang
    result = await asyncio.wait_for(router.complete(request("family")), 1)
    assert result["provider"] == "second"
    assert result["fallback"] == [{"provider": "first", "reason": "timeout"}]
    assert router.app.call.await_args_list[0].args[2]["timeout_ms"] <= 150
    assert 0 < router.app.call.await_args_list[1].args[2]["timeout_ms"] <= 150


async def test_failed_attempt_debited_before_concurrent_call_and_restart(router, tmp_path):
    router.configure(policy("first", limit=1))
    started = asyncio.Event()
    release = asyncio.Event()

    async def block(*args, **kwargs):
        started.set()
        await release.wait()
        raise Unavailable(code="quota")

    router.app.call.side_effect = block
    task = asyncio.create_task(router.complete(request("family")))
    await asyncio.wait_for(started.wait(), 1)
    with pytest.raises(Unavailable) as error:
        await router.complete(request("family"))
    assert error.value.code == "quota"
    release.set()
    with pytest.raises(Unavailable):
        await task
    await router.close()
    router.app.call.assert_awaited_once()
    router.app.publish.assert_awaited_once()
    router.ledger = Ledger(tmp_path / "usage.sqlite")
    assert not router.ledger.reserve("first", 1, "assistant.chat", "example-model")
    with router.ledger.db:
        router.ledger.db.execute("UPDATE attempts SET day = date('now', '-1 day')")
    assert router.ledger.reserve("first", 1, "assistant.chat", "example-model")


async def test_reservation_expired_before_dispatch(router, monkeypatch):
    router.configure(policy("first", limit=1))
    clock = iter([0, 0, 1])
    with monkeypatch.context() as patch:
        patch.setattr("router.monotonic", lambda: next(clock))
        with pytest.raises(Unavailable) as error:
            await router.complete(request("family"))
    assert error.value.code == "timeout"
    router.app.call.assert_not_called()
    assert not router.ledger.db.execute("SELECT id FROM usage_outbox").fetchall()
    assert (await router.complete(request("family")))["provider"] == "first"


async def test_slow_ack_neither_blocks_requests_nor_spawns_more_publishers(router):
    publishing, release = asyncio.Event(), asyncio.Event()

    async def hold(*args, **kwargs):
        publishing.set()
        await release.wait()

    router.app.publish.side_effect = hold
    try:
        async with asyncio.timeout(1):
            await router.complete(request("family"))
            await publishing.wait()
            await asyncio.gather(*(router.complete(request("family")) for _ in range(3)))
        router.app.publish.assert_awaited_once()
        assert router.ledger.next_event()[0] == router.app.publish.await_args.kwargs["event_id"]
    finally:
        release.set()
    await router.close()
    assert router.app.publish.await_count == 4


async def test_unacknowledged_usage_replayed_after_restart(router, tmp_path, caplog):
    failed = asyncio.Event()

    async def fail(*args, **kwargs):
        failed.set()
        raise RuntimeError("private-error")

    router.app.publish.side_effect = fail
    result = await router.complete(request("family"))
    assert result["content"] == ANSWER["content"]
    await asyncio.wait_for(failed.wait(), 1)
    await router.close()
    first = router.app.publish.await_args
    assert ulid.PATTERN.fullmatch(first.kwargs["event_id"])
    path = tmp_path / "usage.sqlite"
    assert b"private-" not in path.read_bytes()
    assert "private-" not in str((first, caplog.text))
    router.app.publish.side_effect = None
    restarted = Router(router.app, Ledger(path))
    await restarted.close()
    assert router.app.publish.await_args_list == [first, first]
    router.app.call.assert_awaited_once()
    ledger = Ledger(path)
    assert ledger.next_event() is None
    ledger.close()


async def test_interrupted_usage_retries_until_ack_and_recovers_health(tmp_path):
    path = tmp_path / "usage.sqlite"
    ledger = Ledger(path)
    event_id = ledger.reserve("first", 1, "assistant.chat", "example-model")
    assert ledger.next_event() is None
    ledger.close()
    failed, delivered = asyncio.Event(), asyncio.Event()

    async def flaky(*args, **kwargs):
        if not failed.is_set():
            failed.set()
            raise TimeoutError
        delivered.set()

    app = create_app(data_dir=tmp_path)
    app.publish = AsyncMock(side_effect=flaky)
    app.call = AsyncMock()
    await app._on_start[0]()
    try:
        await asyncio.wait_for(failed.wait(), 1)
        assert (await app.health())["status"] == "degraded"
        await asyncio.wait_for(delivered.wait(), 2)
        assert (await app.health())["status"] == "ok"
    finally:
        await app._on_stop[0]()
    app.call.assert_not_called()
    first, second = app.publish.await_args_list
    assert first == second
    assert first.kwargs == {"event_id": event_id}
    assert first.args == (
        "ai.usage.v1",
        {
            "kind": "llm",
            "op": "assistant.chat",
            "provider": "first",
            "model": "example-model",
            "input": None,
            "output": None,
            "ms": 0,
            "outcome": "interrupted",
        },
    )
    ledger = Ledger(path)
    assert not ledger.reserve("first", 1, "assistant.chat", "example-model")
    assert ledger.next_event() is None
    ledger.close()


@pytest.mark.parametrize(
    "usage,expected",
    [
        ({"input": 0, "output": 7, "extra": "private-text"}, (0, 7)),
        ({"input": True, "output": 7}, (None, None)),
        ({"input": 5, "output": -1}, (None, None)),
        ({"input": 1.0, "output": 7}, (None, None)),
        ({"output": 7}, (None, None)),
        ("private-text", (None, None)),
    ],
)
async def test_only_valid_error_counters_are_recorded(router, usage, expected, tmp_path):
    router.configure(policy("first"))
    router.app.call.side_effect = Unavailable(
        code="bad_output", details={"usage": usage, "text": "private-text"}
    )
    with pytest.raises(Unavailable) as error:
        await router.complete(request("family"))
    await router.close()
    event = router.app.publish.await_args.args[1]
    assert (event["input"], event["output"]) == expected
    assert "private-" not in str((event, error.value.body()))
    assert b"private-" not in (tmp_path / "usage.sqlite").read_bytes()


@pytest.mark.parametrize(
    "result,reason",
    [
        (
            Unavailable("private-error", code="private-secret", details={"text": "private-text"}),
            "provider_error",
        ),
        (ValueError("private-error"), "provider_error"),
        (dict(ANSWER, headers="private-secret"), "bad_output"),
        (dict(ANSWER, usage={**ANSWER["usage"], "text": "private-text"}), "bad_output"),
        (dict(ANSWER, usage={"input": "private-text", "output": 0}), "bad_output"),
        (dict(ANSWER, tool_calls=[CALL]), "bad_output"),
    ],
)
async def test_errors_are_sanitized(router, result, reason, caplog):
    router.configure(policy("first"))
    router.app.call.side_effect = [result]
    with pytest.raises(Unavailable) as error:
        await router.complete(request("family"))
    await router.close()
    assert error.value.code == reason and error.value.retry_after
    router.app.publish.assert_awaited_once()
    event_type, event = router.app.publish.await_args.args
    assert event_type == "ai.usage.v1" and event["outcome"] == reason
    assert "private-" not in str((event, error.value.body(), caplog.text))
