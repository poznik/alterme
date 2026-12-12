from contextlib import closing
from hashlib import sha256
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest
from alterme import FileRef, ulid

from mailbox_client import Mail
from sync_mail import Sync

pytestmark = pytest.mark.asyncio


@pytest.fixture
def box(tmp_path):
    class Raw:
        mode = "read"
        result = "stored"
        lost_reply = False

        async def call(self, service, method, body):
            if method == "receipts.get":
                return {"status": self.receipts.get(body["event_id"], "pending")}
            assert method == "sources.check"
            return {"mode": self.mode, "revision": 1, "sphere": "home", "ttl_seconds": 30}

        async def publish(self, topic, body, *, spheres, event_id):
            self.events.append(body)
            self.receipts[event_id] = self.result
            if self.lost_reply:
                raise TimeoutError
            return event_id

    raw = Raw()
    raw.instance = SimpleNamespace(name="mail-a")
    raw._source_checks = {}
    raw.receipts = {}
    raw.events = []
    ref = FileRef("in-raw", ulid.new(), 4, "0" * 64, "text/plain")
    raw.files = SimpleNamespace(put=AsyncMock(return_value=ref))
    mailbox = Mock()
    mailbox.status.return_value = None
    mailbox.folders.return_value = ["Work/Reports"]
    mailbox.select.return_value = (27, [53])
    mailbox.fetch.return_value = Mail(
        "2026-01-01T00:00:00Z", {"text": "test-letter"}, (("text/plain", b"file"),)
    )
    path = tmp_path / "sync.db"

    def reopen(identity="a"):
        return Sync(raw, path, bucket="in-raw", identity=identity)

    sync = reopen()
    yield sync, mailbox, raw, reopen
    sync.close()
    assert b"test-letter" not in path.read_bytes()


async def test_rules_checked_for_each_message(box):
    sync, mailbox, raw, _ = box
    for raw.mode in ("pending", "skip"):
        assert not await sync.poll(mailbox)
    mailbox.select.assert_not_called()
    mailbox.status.assert_not_called()
    mailbox.fetch.assert_not_called()
    raw.files.put.assert_not_awaited()
    raw.mode = "read"
    mailbox.status.return_value = (27, 55, 2)
    mailbox.select.return_value = (27, [53, 54])

    def revoke(*args, **kwargs):
        raw.mode = "skip"
        return raw.files.put.return_value

    raw.files.put.side_effect = revoke
    await sync.poll(mailbox)
    assert mailbox.fetch.call_count == raw.files.put.await_count == 1
    assert not raw.events
    raw.mode = "read"
    raw.files.put.side_effect = None
    assert not await sync.poll(mailbox)
    assert len(raw.events) == 2


async def test_cache_expires_and_resets_on_restart_and_revocation(box, monkeypatch):
    sync, mailbox, raw, reopen = box
    now = 0
    monkeypatch.setattr("sync_mail.monotonic", lambda: now)
    mailbox.status.return_value = (27, 54, 1)
    assert not await sync.poll(mailbox)
    assert not await sync.poll(mailbox)
    mailbox.select.assert_called_once()
    now += 601
    assert not await sync.poll(mailbox)
    assert mailbox.select.call_count == 2
    raw.mode = "skip"
    assert not await sync.poll(mailbox)
    raw.mode = "read"
    assert not await sync.poll(mailbox)
    assert mailbox.select.call_count == 3
    sync.close()
    sync = reopen()
    try:
        assert not await sync.poll(mailbox)
        assert mailbox.select.call_count == 4
        mailbox.fetch.assert_called_once()
    finally:
        sync.close()


async def test_cache_tracks_replacement_and_retries_after_restore(box):
    sync, mailbox, raw, _ = box
    mailbox.status.return_value = (27, 54, 1)
    assert not await sync.poll(mailbox)
    mailbox.status.return_value = (27, 55, 1)
    mailbox.select.return_value = (27, [54])
    assert not await sync.poll(mailbox)
    assert raw.events[1]["deleted"]
    assert raw.events[2]["external_id"].endswith(":54")
    raw.receipts[next(reversed(raw.receipts))] = "missing"
    sync.request_restore("first")
    raw.result = "missing"
    assert await sync.poll(mailbox)
    raw.result = "stored"
    assert not await sync.poll(mailbox)
    assert mailbox.select.call_count == 4
    assert len(raw.events) == 5


async def test_expired_rule_between_size_and_body(box, monkeypatch):
    sync, mailbox, raw, _ = box
    now = 0
    monkeypatch.setattr("alterme.ingest.monotonic", lambda: now)

    def fetch(uid, *, before_body):
        nonlocal now
        now += 31
        before_body()
        pytest.fail("read permission expired")

    mailbox.fetch.side_effect = fetch
    await sync.poll(mailbox)
    mailbox.fetch.assert_called_once()
    raw.files.put.assert_not_awaited()
    assert not raw.events


async def test_oversized_text_does_not_upload_files_or_block_other_messages(box):
    sync, mailbox, raw, _ = box
    small = mailbox.fetch.return_value
    big = Mail(small.at, {"text": "я" * 140000}, small.attachments)
    mailbox.select.return_value = (27, [53, 54])
    mailbox.fetch.side_effect = [big, small]
    problems = await sync.poll(mailbox)
    assert len(problems) == 1 and "Work/Reports" in problems[0] and "UID 53" in problems[0]
    assert "яя" not in problems[0]
    raw.files.put.assert_awaited_once()
    assert len(raw.events) == 1 and raw.events[0]["external_id"].endswith(":54")


async def test_restore_with_lost_original_does_not_reset_other_folder(box):
    sync, mailbox, raw, _ = box
    mailbox.folders.return_value = ["INBOX", "Archive"]
    assert not await sync.poll(mailbox)
    del raw.receipts[next(iter(raw.receipts))]
    sync.request_restore("restore")
    mailbox.select.side_effect = [(27, []), (27, [53, 54])]
    problems = await sync.poll(mailbox)
    assert len(problems) == 1 and "потеря" in problems[0]
    assert len(raw.events) == 3
    assert raw.events[-1]["external_id"] == "imap:mail-a:Archive:27:54"


async def test_lost_reply_and_restore_survive_restart(box):
    sync, mailbox, raw, reopen = box
    raw.lost_reply = True
    with pytest.raises(TimeoutError):
        await sync.poll(mailbox)
    sync.close()
    raw.lost_reply = False
    with pytest.raises(ValueError):
        reopen("b")
    sync = reopen()
    try:
        assert not await sync.poll(mailbox)
        assert mailbox.fetch.call_count == 1
        sync.request_restore("first")
    finally:
        sync.close()
    raw.receipts.clear()
    sync = reopen()
    try:
        assert not await sync.poll(mailbox)
        assert raw.events[0] == raw.events[1]
        assert raw.events[0]["external_id"] == "imap:mail-a:Work%2FReports:27:53"
        raw.receipts.clear()
        sync.request_restore("first")
        assert not await sync.poll(mailbox)
        assert mailbox.fetch.call_count == 2
        sync.request_restore("second")
        mailbox.folders.return_value = []
        assert "потеря" in (await sync.poll(mailbox))[0]
        assert len(raw.events) == 2
    finally:
        sync.close()


async def test_only_complete_same_epoch_can_delete(box):
    sync, mailbox, raw, _ = box
    assert not await sync.poll(mailbox)
    mailbox.select.side_effect = ConnectionError
    with pytest.raises(ConnectionError):
        await sync.poll(mailbox)
    mailbox.select.side_effect = None
    mailbox.select.return_value = (28, [53])
    assert not await sync.poll(mailbox)
    assert [event["external_version"] for event in raw.events] == ["1", "1"]
    mailbox.select.return_value = (28, [])
    raw.result = "stale"
    assert await sync.poll(mailbox)
    raw.result = "stored"
    assert not await sync.poll(mailbox)
    assert not await sync.poll(mailbox)
    assert len(raw.events) == 4
    assert raw.events[2] == raw.events[3]
    deleted = raw.events[-1]
    assert deleted["external_id"].endswith(":28:53")
    assert deleted["deleted"] and deleted["body"] == {"text": ""} and not deleted["attachments"]


async def test_missing_retries_with_new_attempt_but_conflict_stops(box):
    sync, mailbox, raw, _ = box
    raw.result = "missing"
    assert await sync.poll(mailbox)
    raw.result = "conflict"
    for _ in range(2):
        assert "конфликт" in (await sync.poll(mailbox))[0]
    assert len(raw.receipts) == raw.files.put.await_count == 2


@pytest.mark.parametrize("original_available", [True, False])
async def test_delivery_after_25_hours(box, monkeypatch, original_available):
    sync, mailbox, raw, reopen = box
    now = 0
    monkeypatch.setattr("sync_mail.monotonic", lambda: now)
    monkeypatch.setattr("alterme.ingest.monotonic", lambda: now)
    expires = {}
    publish = raw.publish

    async def upload(bucket, data, *, content_type):
        key = ulid.new()
        expires[key] = now + 24 * 3600
        return FileRef(bucket, key, len(data), sha256(data).hexdigest(), content_type)

    async def deliver(topic, body, **kwargs):
        nonlocal now
        if not raw.events:
            now += 25 * 3600
        (attachment,) = body["attachments"]
        ref = FileRef.from_json(attachment)
        raw.result = "stored" if now < expires[ref.key] else "missing"
        return await publish(topic, body, **kwargs)

    raw.files.put.side_effect = upload
    raw.publish = deliver
    assert await sync.poll(mailbox) == ["Work/Reports · UID 53 — нет подтверждения (missing)"]
    assert list(raw.receipts.values()) == ["missing"]
    sync.close()
    with closing(reopen()) as resumed:
        if not original_available:
            mailbox.select.return_value = (27, [])
            for _ in range(2):
                assert await resumed.poll(mailbox) == [
                    "Work/Reports · UID 53 — возможна потеря письма, оригинал недоступен"
                ]
            assert list(raw.receipts.values()) == ["missing"]
            assert raw.files.put.await_count == len(raw.events) == 1
            return

        assert not await resumed.poll(mailbox)
        assert not await resumed.poll(mailbox)
    assert list(raw.receipts.values()) == ["missing", "stored"]
    assert mailbox.fetch.call_count == raw.files.put.await_count == 2
    first, retry = raw.events
    assert first["attachments"] != retry["attachments"]
    assert first | {"attachments": retry["attachments"]} == retry
    assert FileRef.from_json(retry["attachments"][0]).sha256 == sha256(b"file").hexdigest()


async def test_interrupted_reconciliation_after_48_hours(box, monkeypatch):
    sync, mailbox, raw, reopen = box
    now = 0
    monkeypatch.setattr("sync_mail.monotonic", lambda: now)
    monkeypatch.setattr("alterme.ingest.monotonic", lambda: now)
    arrivals = {53: 0, 54: 24 * 3600, 55: 48 * 3600}
    mailbox.select.side_effect = lambda folder: (27, [u for u, at in arrivals.items() if at <= now])
    assert not await sync.poll(mailbox)
    sync.close()

    now += 48 * 3600
    mailbox.fetch.side_effect = [mailbox.fetch.return_value, ConnectionError]
    with closing(reopen()) as restored:
        restored.request_restore("snapshot")
        with pytest.raises(ConnectionError):
            await restored.poll(mailbox)
    assert len(raw.events) == 2

    mailbox.fetch.side_effect = None
    with closing(reopen()) as resumed:
        resumed.request_restore("snapshot")
        assert not await resumed.poll(mailbox)
        assert not await resumed.poll(mailbox)
    assert [event["external_id"] for event in raw.events] == [
        f"imap:mail-a:Work%2FReports:27:{uid}" for uid in arrivals
    ]
    assert list(raw.receipts.values()) == ["stored"] * 3
    assert all(len(event["attachments"]) == 1 for event in raw.events)
    assert raw.files.put.await_count == 3
