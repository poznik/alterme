"""An incoming conversation is bound to the sending channel and one assistant."""

from unittest.mock import AsyncMock

import pytest
from nats.aio.msg import Msg

from alterme import BadRequest, Internal, Module, envelope
from alterme.instance import Instance, Manifest

BASE = "rpc.assistant.v1.message"


@pytest.fixture
def app(tmp_path):
    module = Module()
    module._instance = Instance("bot", "nats://localhost", 1, tmp_path)
    module._manifest = Manifest(
        "channel-telegram", "none", uses_rpc={"assistant.v1": frozenset({"message"})}
    )
    module._nc = AsyncMock()
    module.nc.request.return_value = Msg(module.nc, headers={"alter-status": "ok"}, data=b"{}")
    return module


async def test_channel_address(app):
    await app.call("assistant.v1", "message", {}, instance="helper")
    assert app.nc.request.await_args.args[0] == BASE + "._from.bot.helper"
    for opts in ({}, {"instance": "helper", "pass_": "token"}, {"instance": "other.bot"}):
        with pytest.raises(BadRequest):
            await app.call("assistant.v1", "message", {}, **opts)
    app.nc.request.assert_awaited_once()


@pytest.mark.parametrize(
    "suffix", ["._from.bot.bot", "._from.other.bot", "._from.bot.other", ".bot"]
)
async def test_sender_and_target_must_match(app, suffix):
    handler = AsyncMock(return_value={})
    app.rpc("assistant.v1", "message")(handler)
    msg = Msg(
        app.nc,
        subject=BASE + suffix,
        reply="_INBOX.bot.token",
        headers=envelope.build(instance="bot", type="assistant.message.v1"),
        data=b"{}",
    )
    await app._handle_request(app._rpc["assistant.v1", "message"], msg)
    status = app.nc.publish.await_args.kwargs["headers"]["alter-status"]
    if suffix == "._from.bot.bot":
        assert status == "ok" and handler.await_args.args[0].addressed
    else:
        handler.assert_not_awaited()
        assert status == "bad_request"


async def test_places_are_fresh(app):
    for places in ([{"id": "pl_test"}], []):
        app.nc.request.return_value.data = envelope.encode_body({"places": places})
        assert await app.places() == places
        assert app.nc.request.await_args.args[0] == "rpc.gate.v1.places.list"
    app.nc.request.return_value.data = b'{"places":["invalid"]}'
    with pytest.raises(Internal):
        await app.places()
