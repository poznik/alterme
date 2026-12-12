"""Collector RPC routing and schema checks without a broker."""

from unittest.mock import AsyncMock

import pytest
from nats.aio.msg import Msg

from alterme import BadRequest, Internal, Module, envelope, ulid
from alterme.instance import Instance, Manifest

CHECK = {"key": "inbox", "kind": "folder"}
RULE = {"mode": "skip", "revision": 1, "ttl_seconds": 10}
BASE = "rpc.raw.v1.sources.check"


@pytest.fixture
def app(tmp_path):
    module = Module()
    module._instance = Instance("mail-a", "nats://localhost", 1, tmp_path)
    module._nc = AsyncMock()
    return module


async def test_subscriptions_only_accept_collector_addresses(app):
    for method in ("sources.check", "receipts.get"):
        app.rpc("raw.v1", method)(AsyncMock())
    await app._serve(app.instance)
    try:
        assert [
            (call.args[0], call.kwargs.get("queue"))
            for call in app.nc.subscribe.await_args_list
            if call.args[0].startswith("rpc.")
        ] == [
            ("rpc.raw.v1.sources.check._from.*", "raw.v1"),
            ("rpc.raw.v1.receipts.get._from.*", "raw.v1"),
        ]
    finally:
        await app.stop()


async def handle_check(app, suffix, body, result=RULE, reply="_INBOX.mail-a.token"):
    handler = AsyncMock(return_value=result)
    app.rpc("raw.v1", "sources.check")(handler)
    msg = Msg(
        app.nc,
        subject=BASE + suffix,
        reply=reply,
        headers=envelope.build(instance="mail-a", type="raw.sources.check.v1"),
        data=envelope.encode_body(body),
    )
    await app._handle_request(app._rpc["raw.v1", "sources.check"], msg)
    sent = app.nc.publish.await_args
    return handler, sent.kwargs["headers"]["alter-status"], sent.args[1]


@pytest.mark.parametrize("suffix", ["._from.mail-b", "", ".raw", ".other.mail-a"])
async def test_matching_source_and_reply_are_not_enough(app, suffix):
    handler, status, _ = await handle_check(app, suffix, CHECK)
    handler.assert_not_awaited()
    assert status == "bad_request"


async def test_reply_must_match_source(app):
    handler, status, _ = await handle_check(app, "._from.mail-a", CHECK, reply="_INBOX.mail-b.x")
    handler.assert_not_awaited()
    assert status == "bad_request"


async def test_valid_check_uses_own_address_without_a_pass(app):
    app._manifest = Manifest("mail", "none", uses_rpc={"raw.v1": frozenset({"sources.check"})})
    handler, status, data = await handle_check(app, "._from.mail-a", CHECK)
    assert handler.await_args.args[0].source == "mail-a"
    assert status == "ok"
    app.nc.request.return_value = Msg(app.nc, headers={"alter-status": status}, data=data)
    assert await app.call("raw.v1", "sources.check", CHECK) == RULE
    sent = app.nc.request.await_args
    assert sent.args[0] == BASE + "._from.mail-a"
    assert envelope.PASS not in sent.kwargs["headers"]


async def test_collector_in_body_rejected_on_both_sides(app):
    body = {**CHECK, "collector": "mail-b"}
    with pytest.raises(BadRequest):
        await app.call("raw.v1", "sources.check", body)
    app.nc.request.assert_not_awaited()
    handler, status, data = await handle_check(app, "._from.mail-a", body)
    handler.assert_not_awaited()
    assert status == "bad_request"
    assert b"mail-b" not in data


async def test_invalid_result_never_sent(app):
    handler, status, data = await handle_check(
        app, "._from.mail-a", CHECK, {**RULE, "record": "private"}
    )
    assert handler.await_args.args[0].source == "mail-a"
    assert status == "internal"
    assert b"private" not in data


async def test_client_rejects_receipt_with_extra_data(app):
    app.nc.request.return_value = Msg(
        app.nc,
        headers={"alter-status": "ok"},
        data=envelope.encode_body({"status": "stored", "record": "private"}),
    )
    with pytest.raises(Internal) as error:
        await app.call("raw.v1", "receipts.get", {"event_id": ulid.new()})
    assert app.nc.request.await_args.args[0] == "rpc.raw.v1.receipts.get._from.mail-a"
    assert "private" not in str(error.value.body())


@pytest.mark.parametrize("kwargs", [{"instance": "raw"}, {"pass_": "test"}])
async def test_collector_client_rejects_instance_and_pass(app, kwargs):
    with pytest.raises(BadRequest):
        await app.call("raw.v1", "sources.check", CHECK, **kwargs)
    app.nc.request.assert_not_awaited()


@pytest.mark.parametrize("method", ["records.get", "sources.list", "records.attachment"])
async def test_raw_reads_require_data_access_even_if_declared(app, method):
    app._manifest = Manifest("mail", "none", uses_rpc={"raw.v1": frozenset({method})})
    with pytest.raises(PermissionError):
        await app.call("raw.v1", method, {}, pass_="test")
    app.nc.request.assert_not_awaited()
