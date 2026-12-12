"""Exercise IMAPS through JetStream, raw receipts and authorized reads."""

import asyncio
import imaplib
import json
import os
import ssl
import time
from contextlib import ExitStack, closing
from email import policy
from email.message import EmailMessage
from pathlib import Path
from unittest.mock import Mock, patch

import pytest
from alterme import Denied, FileRef, Module
from alterme.testing import Bus, Gate, connect, nats_server, run_module
from app import create_app as create_raw
from store import Store

import sync_mail
from collector import create_app
from mailbox_client import Mailbox
from sync_mail import Sync

HERE = Path(__file__).resolve().parents[1]
MANIFEST = HERE / "alterme.yaml"
HOST = "127.0.0.1"


@pytest.fixture
def greenmail(monkeypatch):
    if not os.getenv("ALTERME_TEST_IMAP_PORT"):
        if os.getenv("ALTERME_REQUIRE_NATS"):
            pytest.fail("start the IMAP test server with tools/test-module.sh collector-imap")
        pytest.skip("requires a disposable GreenMail server")
    monkeypatch.setenv("SSL_CERT_FILE", os.environ["ALTERME_TEST_IMAP_CA"])
    port = int(os.environ["ALTERME_TEST_IMAP_PORT"])
    password = os.environ["ALTERME_TEST_IMAP_PASSWORD"]
    with ExitStack() as stack:

        def writer(login):
            deadline = time.monotonic() + 15
            while True:
                try:
                    client = imaplib.IMAP4_SSL(
                        HOST, port, ssl_context=ssl.create_default_context(), timeout=5
                    )
                    break
                except (OSError, imaplib.IMAP4.error):
                    if time.monotonic() >= deadline:
                        raise
                    time.sleep(0.1)
            stack.enter_context(client)
            client.login(login, password)
            return client

        def mailbox(login):
            box = Mailbox.connect(
                HOST,
                port,
                login,
                password,
                max_bytes=1 << 20,
            )
            return stack.enter_context(closing(box))

        yield writer("alice"), writer("bob"), mailbox, port


def append(client, title, folder="INBOX"):
    msg = EmailMessage()
    msg["From"] = "Alice <alice@example.com>"
    msg["Date"] = "Fri, 02 Jan 2026 10:10:00 +0000"
    msg["Subject"] = title
    msg["Message-ID"] = "<same@example.com>"
    msg.set_content(f"Letter {title}")
    msg.add_attachment(
        b"example", maintype="application", subtype="octet-stream", filename="note.bin"
    )
    assert client.append(folder, None, None, msg.as_bytes(policy=policy.SMTP))[0] == "OK"


@pytest.fixture
async def archive(greenmail, tmp_path):
    server = nats_server()
    nc = await connect(server, name="imap-test")
    try:
        bus = Bus(nc)
        await bus.reset()
        await bus.dead_letters()
        await bus.inbox("raw")
        await bus.inbox("reader")
        stream = await bus.events("raw.record.v1")
        await bus.consumer(stream, "raw", "raw.record.v1")
        for event in ("raw.stored.v1", "raw.relabeled.v1", "audit.release.v1"):
            await bus.events(event)
        gate = Gate(proof_seed=server.seed.read_bytes())
        await gate.serve(nc)
        store = Store(os.environ["ALTERME_RAW_TEST_DSN"], tmp_path / "raw")
        raw = create_raw(dsn=store.dsn, data_dir=store.data_dir, web_port=None)
        reader = {
            "id": "reader",
            "data": {"access": "pass"},
            "storage": {"inbox": True},
            "uses": {
                "rpc": [
                    {
                        "interface": "raw.v1",
                        "methods": ["records.since", "records.attachment", "records.get"],
                    }
                ]
            },
        }
        async with (
            run_module(
                raw, instance="raw", manifest=HERE.parent / "raw/alterme.yaml", server=server
            ),
            run_module(Module(), instance="reader", manifest=reader, server=server) as caller,
        ):

            async def read(sphere="family", method="records.since", **params):
                token = gate.issue(bearer="reader", read=[sphere])
                result = await caller.call("raw.v1", method, params, pass_=token)
                if method == "records.attachment":
                    return await caller.files.read(FileRef.from_json(result))
                return result["records"]

            async def events():
                return (await bus.js.stream_info(stream)).state.messages

            yield store, read, events, nc, server
    finally:
        await nc.close()


async def set_rule(store, name, sphere):
    account = next(
        r for r in await store.list_sources() if r["collector"] == name and r["key"] == "account"
    )
    await store.set_rule(
        account["id"],
        account["revision"],
        "read" if sphere else "skip",
        sphere,
        confirm_count=account["affected"],
    )


async def test_two_mailboxes(greenmail, archive, tmp_path):
    alice, bob, mailbox, port = greenmail
    store, read, events, nc, server = archive
    append(alice, "First")
    append(bob, "Second")
    box = mailbox("alice")
    other = mailbox("bob")
    async with (
        run_module(Module(), instance="mail-a", manifest=MANIFEST, server=server) as a,
        run_module(Module(), instance="mail-b", manifest=MANIFEST, server=server) as b,
    ):

        def reopen():
            return Sync(a, tmp_path / "a.sqlite", bucket="in-raw", identity="a")

        with (
            closing(reopen()) as sync,
            closing(Sync(b, tmp_path / "b.sqlite", bucket="in-raw", identity="b")) as second,
        ):
            with (
                patch.object(box, "fetch", wraps=box.fetch) as fetch,
                patch.object(a.files, "put", wraps=a.files.put) as put,
            ):
                assert not await sync.poll(box)
                assert not await second.poll(other)
                await set_rule(store, "mail-a", None)
                assert not await sync.poll(box)
                fetch.assert_not_called()
                put.assert_not_awaited()
                assert await events() == 0

            await set_rule(store, "mail-a", "family")
            await set_rule(store, "mail-b", "work")
            assert not await second.poll(other)
            original = sync_mail.get_receipt

            async def drop_reply(*args):
                receipt = await original(*args)
                if receipt.status == "stored":
                    raise TimeoutError
                return receipt

            with patch.object(sync_mail, "get_receipt", drop_reply), pytest.raises(TimeoutError):
                await sync.poll(box)
            assert await events() == 2

        with closing(reopen()) as sync:
            with patch.object(box, "fetch", Mock(side_effect=AssertionError)):
                assert not await sync.poll(box)
                with patch.object(box, "select", Mock(side_effect=AssertionError)):
                    assert not await sync.poll(box)
            assert await events() == 2
            (first,) = await read()
            (second_record,) = await read("work")
            assert first["external_id"].startswith("imap:mail-a:INBOX:")
            assert second_record["external_id"].startswith("imap:mail-b:INBOX:")
            assert first["body"]["subject"] == "First"
            assert await read(method="records.attachment", id=first["id"], n=0) == b"example"
            alice.select("INBOX")
            assert alice.search(None, "UNSEEN") == ("OK", [b"1"])

            box.client.shutdown()
            with pytest.raises((OSError, imaplib.IMAP4.error)):
                await sync.poll(box)
            assert await read() == [first]
            append(alice, "After outage")
            box = mailbox("alice")
            upload = a.files.put

            async def expire_file(*args, **kwargs):
                ref = await upload(*args, **kwargs)
                bucket = await nc.jetstream().object_store(ref.bucket)
                await bucket.delete(ref.key)
                return ref

            with patch("mailbox_client._PAGE", 1):
                with patch.object(a.files, "put", expire_file):
                    issues = await sync.poll(box)
                assert len(issues) == 1 and "missing" in issues[0]
                assert await read() == [first]
                assert not await sync.poll(box)
            assert len(await read()) == 2

            assert alice.uid("STORE", "1", "+FLAGS", r"(\Deleted)")[0] == "OK"
            assert alice.expunge()[0] == "OK"
            assert not await sync.poll(box)
            assert not await sync.poll(box)
            records = await read()
            assert len(records) == 3
            assert records[-1]["id"] == first["id"] and records[-1]["deleted"]
            with pytest.raises(Denied):
                await read(method="records.get", ids=[first["id"]])

            assert alice.create("Trial")[0] == "OK"
            append(alice, "Old epoch", "Trial")
            assert not await sync.poll(box)
            box.close()
            assert alice.delete("Trial")[0] == "OK"
            await asyncio.sleep(1.05)  # GreenMail uses second resolution for UIDVALIDITY.
            assert alice.create("Trial")[0] == "OK"
            append(alice, "New epoch", "Trial")
            assert not await sync.poll(mailbox("alice"))
            records = await read()
            assert len(records) == 5
            old, new = (r["external_id"] for r in records[-2:])
            assert old.endswith(":1") and new.endswith(":1") and old != new
            assert await events() == 7

    # Start with a collector snapshot older than raw, then wake the worker on restore.
    app = create_app(data_dir=tmp_path)
    password = os.environ["ALTERME_TEST_IMAP_PASSWORD"]
    async with run_module(
        app,
        instance="mail-b",
        manifest=MANIFEST,
        server=server,
        config={"host": HOST, "port": port},
        secrets={"login": "bob", "password": password},
    ):

        async def healthy():
            async with asyncio.timeout(10):
                while (await app.health())["status"] != "ok":
                    await asyncio.sleep(0.05)

        await healthy()
        assert len(await read("work")) == 1
        append(bob, "After restore")
        msg = json.dumps({"restore_id": "a" * 32}).encode()
        reply = await nc.request("sys.mail-b.restored", msg, timeout=5)
        assert reply.headers["alter-status"] == "ok"
        await healthy()
        assert len(await read("work")) == 2
    state = (tmp_path / "mail.sqlite").read_bytes()
    assert b"Letter Second" not in state and password.encode() not in state
