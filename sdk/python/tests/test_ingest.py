"""Fail closed at the boundary between source discovery and reading message bodies."""

from unittest.mock import AsyncMock, Mock

import pytest

from alterme import Event, Module, envelope, ingest, ulid
from alterme.ingest import Message, accepts_record, check_source, content_hash, publish_message

READ = {"mode": "read", "sphere": "family", "revision": 7, "ttl_seconds": 10}
MESSAGE = Message("2026-01-01T00:00:00Z", {"text": "Hello"})


@pytest.fixture
def app(monkeypatch):
    module = Module()
    monkeypatch.setattr(module, "call", AsyncMock(return_value=READ))
    monkeypatch.setattr(module, "publish", AsyncMock())
    return module


async def send(app, rule, load):
    await publish_message(
        app, rule, external_id="42", external_version="1", event_id=ulid.new(), load=load
    )


@pytest.mark.parametrize("mode", ["pending", "skip"])
async def test_only_discovery_metadata_before_permission(app, mode):
    app.call.return_value = {"mode": mode, "revision": 1, "ttl_seconds": 10}
    rule = await check_source(app, "inbox", "folder", title="Inbox")
    app.call.assert_awaited_once_with(
        "raw.v1", "sources.check", {"key": "inbox", "kind": "folder", "title": "Inbox"}
    )
    load = AsyncMock()
    with pytest.raises(PermissionError):
        await send(app, rule, load)
    load.assert_not_awaited()
    app.publish.assert_not_awaited()


@pytest.mark.parametrize("expires_during_load", [False, True])
async def test_expiry_counts_request_and_loading_time(app, monkeypatch, expires_during_load):
    clock = Mock(return_value=100)
    monkeypatch.setattr(ingest, "monotonic", clock)

    async def check(*args):
        clock.return_value = 109 if expires_during_load else 110
        return READ

    async def fetch():
        clock.return_value = 110
        return MESSAGE

    app.call.side_effect = check
    rule = await check_source(app, "inbox", "folder")
    load = AsyncMock(side_effect=fetch)
    with pytest.raises(PermissionError):
        await send(app, rule, load)
    assert load.await_count == int(expires_during_load)
    app.publish.assert_not_awaited()


async def test_rule_is_bound_to_source_and_instance_and_invalidated_on_error(app):
    first = await check_source(app, "inbox", "folder")
    other = await check_source(app, "other", "folder")
    with pytest.raises(PermissionError):
        first.require_read(Module())
    assert first.require_read(app) == "family"
    app.call.side_effect = TimeoutError
    with pytest.raises(TimeoutError):
        await check_source(app, "inbox", "folder")
    with pytest.raises(PermissionError):
        first.require_read(app)
    assert other.require_read(app) == "family"


async def test_recheck_while_loading_cancels_publication(app):
    rule = await check_source(app, "inbox", "folder")

    async def fetch():
        app.call.return_value = {**READ, "revision": 8, "sphere": "work"}
        await check_source(app, "inbox", "folder")
        return MESSAGE

    with pytest.raises(PermissionError):
        await send(app, rule, fetch)
    app.publish.assert_not_awaited()


async def test_invalid_message_not_published(app):
    rule = await check_source(app, "inbox", "folder")
    for msg in (Message("2026-02-29T00:00:00Z", MESSAGE.body), Message(MESSAGE.at, {})):
        with pytest.raises(ValueError, match=r"invalid raw\.record"):
            await send(app, rule, AsyncMock(return_value=msg))
    app.publish.assert_not_awaited()


async def test_tombstone_is_distinct_from_an_empty_message(app):
    rule = await check_source(app, "inbox", "folder")
    headers = envelope.build(instance="mail", type="raw.record.v1", spheres=["family"])
    hashes = []
    for deleted in (False, True):
        msg = Message(MESSAGE.at, {"text": ""}, deleted=deleted)
        await send(app, rule, AsyncMock(return_value=msg))
        record = app.publish.await_args.args[1]
        assert ("deleted" in record) == deleted
        assert record.get("deleted", False) is deleted
        assert record["body"] == {"text": ""} and record["attachments"] == []
        hashes.append(content_hash(Event("raw.record.v1", record, envelope.parse(headers), 1)))
    assert hashes[0] == "312eefbc18df29b0cf04a8c6350ba37066650a6e31e8f303361fe94015565f2a"
    assert hashes[1] != hashes[0]


async def test_tombstone_cannot_publish_content(app):
    rule = await check_source(app, "inbox", "folder")
    for body in (MESSAGE.body, {"text": "", "subject": "Hello"}):
        with pytest.raises(ValueError, match=r"invalid raw\.record"):
            await send(app, rule, AsyncMock(return_value=Message(MESSAGE.at, body, deleted=True)))
    app.publish.assert_not_awaited()


def test_current_rule_must_cover_the_whole_record():
    rule = {"mode": "read", "revision": 7, "sphere": "family"}
    for scopes in ([], ["family"], ["work"], ["family", "work"]):
        headers = envelope.build(instance="mail", type="raw.record.v1", spheres=scopes)
        event = Event("raw.record.v1", {"revision": 7}, envelope.parse(headers), 1)
        assert accepts_record(event, **rule) == (scopes == ["family"])
        for update in ({"mode": "skip"}, {"mode": "pending"}, {"revision": 9}):
            assert not accepts_record(event, **(rule | update))


def test_fingerprint_covers_file_contents_type_and_order():
    headers = envelope.build(instance="mail", type="raw.record.v1", spheres=["family"])
    refs = [
        {"ref": {"size": 1, "sha256": digit * 64, "content_type": "text/plain"}} for digit in "12"
    ]
    body = {"at": MESSAGE.at, "kind": "message", "body": MESSAGE.body, "attachments": refs}
    event = Event("raw.record.v1", body, envelope.parse(headers), 1)
    original = content_hash(event)
    refs.reverse()
    assert content_hash(event) != original
    refs.reverse()
    for key, changed in (("size", 2), ("sha256", "0" * 64), ("content_type", "audio/ogg")):
        before = refs[0]["ref"][key]
        refs[0]["ref"][key] = changed
        assert content_hash(event) != original
        refs[0]["ref"][key] = before
    refs[0]["ref"]["key"] = ulid.new()
    assert content_hash(event) == original
