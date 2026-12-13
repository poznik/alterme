"""Only operations declared in uses.ai reach the router, each through its own methods."""

from unittest.mock import AsyncMock

import pytest
from nats.aio.msg import Msg

from alterme import BadRequest, Module, envelope
from alterme.instance import Instance, Manifest

BASE = "rpc.llm.v1.complete._from.chat.assistant.chat"
OP = {"op": "assistant.chat"}


@pytest.fixture
def app(tmp_path):
    module = Module()
    module._instance = Instance("chat", "nats://localhost", 1, tmp_path)
    module._nc = AsyncMock()
    module.nc.request.return_value = Msg(module.nc, headers={"alter-status": "ok"}, data=b"{}")
    module._manifest = Manifest.from_dict(
        {
            "id": "assistant",
            "uses": {
                "ai": [
                    {**OP, "kind": "llm"},
                    {"op": "summary", "kind": "llm", "mode": "job"},
                    {"op": "voice", "kind": "stt"},
                ]
            },
        }
    )
    return module


async def test_operation_scope_and_sender(app):
    await app.call("llm.v1", "complete", OP, spheres=["family"])
    sent = app.nc.request.await_args
    assert sent.args[0] == BASE
    assert sent.kwargs["headers"][envelope.SPHERES] == "family"
    for op in ("other", "summary", "voice", None, ["assistant.chat"]):
        with pytest.raises(PermissionError):
            await app.call("llm.v1", "complete", {"op": op})
    for kwargs in ({"pass_": "token"}, {"instance": "model-a"}):
        with pytest.raises(BadRequest):
            await app.call("llm.v1", "complete", OP, **kwargs)
    app.nc.request.assert_awaited_once()


async def test_connector_requires_router_and_target(app):
    rpc = {"llm-provider.v1": frozenset({"complete"})}
    app._manifest = Manifest("assistant", "none", uses_rpc=rpc)
    with pytest.raises(PermissionError):
        await app.call("llm-provider.v1", "complete", {}, instance="model-a")
    app._manifest = Manifest("ai-router", "none", uses_rpc=rpc)
    for kwargs in ({}, {"instance": "model.a"}, {"instance": "model-a", "pass_": "token"}):
        with pytest.raises(BadRequest):
            await app.call("llm-provider.v1", "complete", {}, **kwargs)
    await app.call("llm-provider.v1", "complete", {}, instance="model-a")
    app.nc.request.assert_awaited_once()
    assert app.nc.request.await_args.args[0] == "rpc.llm-provider.v1.complete.model-a"


async def test_jobs_use_submit_and_result_only(app):
    summary = {"op": "summary", "messages": []}
    await app.call("llm.v1", "submit", summary, spheres=["family"])
    assert app.nc.request.await_args.args[0] == "rpc.llm.v1.submit._from.chat.summary"
    await app.call("llm.v1", "result", {"op": "summary", "job": "x"})
    assert app.nc.request.await_args.args[0] == "rpc.llm.v1.result._from.chat.summary"
    for method, op in (("submit", "assistant.chat"), ("result", "voice"), ("cancel", "summary")):
        with pytest.raises(PermissionError):
            await app.call("llm.v1", method, {"op": op})
    with pytest.raises(PermissionError):
        await app.call("llm.v1", "complete", summary)
    assert app.nc.request.await_count == 2


async def test_submit_subject_names_the_method(app):
    handler = AsyncMock(return_value={})
    app.rpc("llm.v1", "submit")(handler)
    for subject in (
        "rpc.llm.v1.submit._from.chat.summary",
        "rpc.llm.v1.complete._from.chat.summary",
    ):
        msg = Msg(
            app.nc,
            subject=subject,
            reply="_INBOX.chat.token",
            headers=envelope.build(instance="chat", type="llm.submit.v1"),
            data=envelope.encode_body({"op": "summary"}),
        )
        await app._handle_request(app._rpc["llm.v1", "submit"], msg)
        assert handler.await_count == 1
    handler.assert_awaited_once()


@pytest.mark.parametrize("subject", [BASE, BASE + ".other", BASE.replace("chat.", "peer.", 1)])
async def test_match_operation_and_source_on_receipt(app, subject):
    handler = AsyncMock(return_value={})
    app.rpc("llm.v1", "complete")(handler)
    msg = Msg(
        app.nc,
        subject=subject,
        reply="_INBOX.chat.token",
        headers=envelope.build(instance="chat", type="llm.complete.v1"),
        data=envelope.encode_body(OP),
    )
    await app._handle_request(app._rpc["llm.v1", "complete"], msg)
    status = app.nc.publish.await_args.kwargs["headers"]["alter-status"]
    if subject == BASE:
        handler.assert_awaited_once()
        assert status == "ok"
    else:
        handler.assert_not_awaited()
        assert status == "bad_request"
