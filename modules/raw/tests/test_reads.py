import asyncio
from pathlib import Path
from threading import Event

import pytest
from alterme import BadRequest, Denied, FileRef, Internal, Module, envelope, ulid
from alterme import Event as RawEvent
from alterme.testing import CanaryCall, CanaryRecord, PassCanaries
from conftest import prepare_bus
from nats.aio.client import Client

import reads
from app import create_app
from store import Store


class TestRawPasses(PassCanaries):
    instance = "raw"

    @pytest.fixture(autouse=True)
    def setup(self, store, seed):
        self.store = store
        self.add = seed
        self.ids = {}

    def make_app(self) -> Module:
        return create_app(dsn=self.store.dsn, data_dir=self.store.data_dir, web_port=None)

    def manifest(self) -> Path:
        return Path(__file__).resolve().parents[1] / "alterme.yaml"

    async def prepare_bus(self, nc: Client) -> None:
        await prepare_bus(nc, self.instance)

    async def seed(self, app: Module, records: list[CanaryRecord]) -> None:
        for record in records:
            # Raw has one sphere. Model a mixed probe as a family record moved
            # to work, and the unscoped probe as an existing record under skip.
            spheres = record.spheres
            self.ids[record.id] = await self.add(spheres[0] if spheres else "family", key=record.id)
            if len(spheres) != 1:
                src = next(s for s in await self.store.list_sources() if s["key"] == record.id)
                await self.store.set_rule(
                    src["id"],
                    src["revision"],
                    "read" if spheres else "skip",
                    spheres[-1] if spheres else None,
                    confirm_count=1,
                )

    async def read(self, call: CanaryCall, ids: list[str]) -> list[str]:
        probes = {self.ids[key]: key for key in ids}
        result = await call("raw.v1", "records.get", {"ids": list(probes)}, instance=self.instance)
        return [probes[row["id"]] for row in result["records"]]


@pytest.fixture
def read(raw_bus):
    caller, gate = raw_bus

    async def call(method, body, spheres=("family",)):
        token = gate.issue(bearer="reader", read=spheres)
        return await caller.call("raw.v1", method, body, pass_=token)

    return call


async def test_live_canary_uses_the_source_filter_even_on_empty_storage(raw_bus):
    caller, gate = raw_bus
    token = gate.issue(kind="canary", sub="gate", bearer="gate", read=["family"])
    inbox = f"_INBOX.gate.{ulid.new()}"
    sub = await caller.nc.subscribe(inbox, max_msgs=1)
    await caller.nc.publish(
        "sys.raw.canary",
        envelope.encode_body({"pass": token, "foreign": ["work"]}),
        reply=inbox,
        headers=envelope.build(instance="gate", type="sys.canary.v1"),
    )
    reply = await sub.next_msg(timeout=5)
    assert envelope.decode_body(reply.data) == {"released": [["family"]]}


async def test_current_rule_applies_to_every_version_and_method(store: Store, seed, read, raw_bus):
    rid = await seed(text="Старое письмо", attachment=b"example")
    await seed(text="Новое письмо", external_version="2")
    history = (await read("records.history", {"id": rid}))["records"]
    first, last = history
    assert first["link"] == f"alterme://raw/records/{rid}/1"
    assert last["version"] == 2
    assert (await read("records.get", {"ids": [rid]}))["records"] == [last]
    assert (await read("records.open", {"link": first["link"]}))["record"] == first
    assert (await read("records.search", {"text": "старое"}))["records"] == []

    await store.set_rule(first["source"], first["revision"], "read", "work")
    for method, body in (
        ("records.get", {"ids": [rid]}),
        ("records.history", {"id": rid}),
        ("records.thread", {"id": rid}),
        ("records.open", {"link": first["link"]}),
        ("records.attachment", {"id": rid, "version": 1, "n": 0}),
    ):
        with pytest.raises(Denied):
            await read(method, body)
    for method, body in (("records.search", {"text": "письмо"}), ("records.since", {})):
        assert (await read(method, body))["records"] == []
    assert first["source"] not in [s["id"] for s in (await read("sources.list", {}))["sources"]]
    assert first["source"] not in [s["source"] for s in (await read("stats", {}))["stats"]]
    moved = (await read("records.open", {"link": first["link"]}, ["work"]))["record"]
    assert moved == {**first, "sphere": "work", "revision": first["revision"] + 1}
    await store.set_rule(moved["source"], moved["revision"], "skip", None, confirm_count=1)
    with pytest.raises(Denied):
        await read("records.open", {"link": first["link"]}, ["family", "work"])


async def delete_message(store, first):
    headers = envelope.build(instance="mail", type="raw.record.v1", spheres=["family"])
    body = {
        "source_key": "inbox",
        "revision": first["revision"],
        "kind": "message",
        "external_id": first["external_id"],
        "external_version": "deleted",
        "at": "2026-01-03T03:04:05Z",
        "body": {"text": ""},
        "attachments": [],
        "deleted": True,
    }
    await store.ingest(RawEvent("raw.record.v1", body, envelope.parse(headers), 1), None)


async def test_deleted_message_only_visible_in_history_and_since(store, seed, read):
    rid = await seed(text="Hello", attachment=b"example")
    first = (await read("records.get", {"ids": [rid]}))["records"][0]
    assert "deleted" not in first
    await delete_message(store, first)
    history = (await read("records.history", {"id": rid}))["records"]
    assert history[0] == first and history[1]["deleted"] is True
    assert (await read("records.since", {}))["records"] == history
    assert (await read("records.search", {"text": "Hello"}))["records"] == []
    assert sum(s["total"] for s in (await read("stats", {}))["stats"]) == 0
    for method, params in (
        ("records.get", {"ids": [rid]}),
        ("records.thread", {"id": rid}),
        ("records.attachment", {"id": rid, "n": 0}),
    ):
        with pytest.raises(Denied):
            await read(method, params)
    for method, params in (
        ("records.open", {"link": first["link"]}),
        ("records.attachment", {"id": rid, "version": 1, "n": 0}),
    ):
        assert await read(method, params)
        with pytest.raises(Denied):
            await read(method, params, ["work"])


async def test_scope_before_pagination_and_source_local_thread(seed, read, raw_bus):
    foreign = await seed("work", "Книгами", key="work")
    first = await seed(text="Книгами")
    second = await seed(text="Книги", external_id="2")
    await seed("work", "Книга", key="work", external_id="2")
    result = await read("records.get", {"ids": [first, foreign]})
    assert [r["id"] for r in result["records"]] == [first]
    source = result["records"][0]["source"]
    caller, _ = raw_bus
    message = await caller.js.get_last_msg("AUDIT_RELEASE_V1", "evt.audit.release.v1.raw")
    audit = envelope.decode_body(message.data)
    assert audit == {
        "jti": audit["jti"],
        "method": "raw.v1.records.get",
        "released": 1,
        "denied": 1,
    }
    both = ["family", "work"]
    assert len((await read("records.get", {"ids": [first, foreign]}, both))["records"]) == 2
    thread = (await read("records.thread", {"id": first}, both))["records"]
    assert {r["id"] for r in thread} == {first, second}
    filters = {
        "text": "книга",
        "sources": [source],
        "authors": ["alice@example.com"],
        "from": "2026-01-02T03:04:05Z",
        "to": "2026-01-03T03:04:05Z",
        "kinds": ["message"],
    }
    matches = await read("records.search", filters, both)
    assert [row["id"] for row in matches["records"]] == [second, first]
    filters["authors"] = ["mailto:bob@example.com"]
    assert not (await read("records.search", filters))["records"]
    for method, query, expected in (
        ("records.search", {"text": "книга"}, [second, first]),
        ("records.since", {}, [first, second]),
    ):
        page = await read(method, {**query, "limit": 1})
        assert [r["id"] for r in page["records"]] == expected[:1]
        page = await read(method, {**query, "limit": 1, "cursor": page["cursor"]})
        assert [r["id"] for r in page["records"]] == expected[1:]
        if method == "records.since":
            assert await read(method, {"cursor": page["cursor"]}) == {
                "records": [],
                "cursor": page["cursor"],
            }
        else:
            assert page["cursor"] is None
    stats = (await read("stats", {}))["stats"]
    assert sum(item["total"] for item in stats) == 2
    sources = (await read("sources.list", {"collector": "mail", "confirmed": True}))["sources"]
    assert all(s["sphere"] == "family" for s in sources)
    assert source in {s["id"] for s in sources}


async def test_pages_keep_full_versions_in_commit_order(seed, read):
    assert await read("records.since", {}) == {"records": [], "cursor": "0"}
    first = await seed()
    second = await seed(external_id="2")
    await seed(text="Updated", external_version="2")
    for method, query, expected in (
        ("records.history", {"id": first}, [(first, 1), (first, 2)]),
        ("records.thread", {"id": first}, [(second, 1), (first, 2)]),
        ("records.since", {}, [(first, 1), (second, 1), (first, 2)]),
    ):
        for rid, version in expected:
            page = await read(method, {**query, "limit": 1})
            assert [(r["id"], r["version"]) for r in page["records"]] == [(rid, version)]
            query["cursor"] = page["cursor"]
        assert page["cursor"] == (f"{first}/2" if method == "records.since" else None)

    for cursor in (f"{first}/2", f"{ulid.new()}/2"):
        with pytest.raises(Denied):
            await read("records.since", {"cursor": cursor}, ["work"])


async def test_byte_limit_returns_whole_records_or_fails(seed, read):
    text = "Книга " + "я" * 70000
    first = await seed(text=text)
    second = await seed(text=text, external_id="2")
    page = await read("records.search", {"text": "книга"})
    assert page["cursor"] == f"{second}/1"
    assert [r["body"]["text"] for r in page["records"]] == [text]
    tail = await read("records.search", {"text": "книга", "cursor": page["cursor"]})
    assert tail["cursor"] is None
    assert [r["id"] for r in tail["records"]] == [first]
    with pytest.raises(BadRequest):
        await read("records.get", {"ids": [first, second]})
    await seed(text=text * 2, external_id="3")
    with pytest.raises(BadRequest):
        await read("records.search", {"text": "книга"})


async def test_attachment_version_integrity_and_fresh_copy(store, seed, read, raw_bus, monkeypatch):
    read_bytes = Path.read_bytes

    def forbid_read_bytes(path):
        if path.parent == store.attachments:
            raise AssertionError("Attachments must be streamed")
        return read_bytes(path)

    monkeypatch.setattr(Path, "read_bytes", forbid_read_bytes)
    caller, _ = raw_bus
    rid = await seed(attachment=b"example")
    await seed(text="Updated", external_version="2")
    body = {"id": rid, "n": 0}
    with pytest.raises(Denied):
        await read("records.attachment", body)
    body["version"] = 1
    ref = FileRef.from_json(await read("records.attachment", body))
    assert ref.bucket == "in-reader"
    assert await caller.files.read(ref) == b"example"
    assert FileRef.from_json(await read("records.attachment", body)).key != ref.key
    (store.attachments / ref.sha256).write_bytes(b"corrupt")
    with pytest.raises(Internal):
        await read("records.attachment", body)
    with pytest.raises(Denied):
        await read("records.attachment", body, ["work"])


@pytest.mark.parametrize("reason", ["skip", "deleted"])
async def test_attachment_revoked_during_digest_check(store, seed, read, monkeypatch, reason):
    rid = await seed(attachment=b"example")
    first = (await read("records.get", {"ids": [rid]}))["records"][0]
    checking, resume = Event(), Event()
    verify = reads._verify

    def delayed(content, meta):
        checking.set()
        assert resume.wait(5)
        verify(content, meta)

    monkeypatch.setattr(reads, "_verify", delayed)
    pending = asyncio.create_task(read("records.attachment", {"id": rid, "n": 0}))
    try:
        assert await asyncio.to_thread(checking.wait, 5)
        if reason == "deleted":
            await delete_message(store, first)
        else:
            await store.set_rule(first["source"], first["revision"], "skip", None, confirm_count=1)
    finally:
        resume.set()
    with pytest.raises(Denied):
        await pending


async def test_invalid_queries_and_indistinguishable_denials(seed, read):
    rid = await seed()
    for method, body in (
        ("records.since", {"cursor": str(2**63)}),
        ("records.since", {"cursor": "-1"}),
        ("records.since", {"limit": 101}),
        ("records.history", {"id": rid, "limit": 101}),
        ("records.thread", {"id": rid, "limit": 0}),
        ("records.search", {"text": "x", "from": "2026-02-31T00:00:00Z"}),
        ("records.search", {"text": " "}),
        ("records.open", {"link": f"alterme://raw/records/{rid}/9999999999"}),
        ("records.attachment", {"id": rid, "n": -1}),
        ("sources.list", {"sphere": "family"}),
    ):
        with pytest.raises(BadRequest):
            await read(method, body)
    with pytest.raises(Denied) as hidden:
        await read("records.get", {"ids": [rid]}, [])
    with pytest.raises(Denied) as missing:
        await read("records.get", {"ids": [ulid.new()]})
    assert hidden.value.body() == missing.value.body()


async def test_source_revisions_follow_the_current_rule(store, seed, raw_bus):
    caller, gate = raw_bus
    await seed(text="Письмо")
    source = next(s for s in await store.list_sources() if s["key"] == "inbox")

    async def revisions(ids, spheres=("family",), kind="service"):
        token = gate.issue(kind=kind, sub="reader", place=None, bearer="reader", read=spheres)
        return (await caller.call("raw.v1", "sources.revisions", {"ids": ids}, pass_=token))[
            "sources"
        ]

    unknown = ulid.new()
    first = await revisions([unknown, source["id"]])
    assert first == [
        {"id": source["id"], "revision": source["revision"], "mode": "read", "sphere": "family"}
    ]
    assert await revisions([source["id"]], ("work",)) == [
        {"id": source["id"], "revision": source["revision"], "mode": "closed"}
    ]
    with pytest.raises(Denied):
        await caller.call(
            "raw.v1",
            "sources.revisions",
            {"ids": [source["id"]]},
            pass_=gate.issue(bearer="reader", read=["family"]),
        )

    await store.set_rule(source["id"], source["revision"], "read", "work")
    assert await revisions([source["id"]]) == [
        {"id": source["id"], "revision": source["revision"] + 1, "mode": "closed"}
    ]
    await store.set_rule(source["id"], source["revision"] + 1, "read", "family")
    assert await revisions([source["id"]]) == [
        {"id": source["id"], "revision": source["revision"] + 2, "mode": "read", "sphere": "family"}
    ]
    await store.set_rule(source["id"], source["revision"] + 2, "skip", None, confirm_count=1)
    assert (await revisions([source["id"]]))[0]["mode"] == "closed"


async def test_events_are_records_of_their_own_kind(store, seed, read):
    mail = await seed(text="Письмо")
    source = next(s for s in await store.list_sources() if s["key"] == "inbox")
    body = {
        "uid": "standup@example.com",
        "title": "Планёрка",
        "text": "Обсудить релиз",
        "start": "2026-03-29T10:00:00+02:00",
        "end": "2026-03-29T10:30:00+02:00",
        "tz": "Europe/Berlin",
        "all_day": False,
        "status": "confirmed",
    }
    headers = envelope.build(instance="mail", type="raw.record.v1", spheres=["family"])
    event = RawEvent(
        "raw.record.v1",
        {
            "source_key": "inbox",
            "revision": source["revision"],
            "kind": "event",
            "external_id": "standup",
            "external_version": "a1",
            "at": "2026-03-01T00:00:00Z",
            "body": body,
            "attachments": [],
        },
        envelope.parse(headers),
        1,
    )
    await store.ingest(event, None)
    assert await store.get_receipt("mail", event.id) == {"status": "stored"}
    assert [r["id"] for r in (await read("records.since", {}))["records"]] == [mail]
    both = (await read("records.since", {"kinds": ["message", "event"]}))["records"]
    assert [r["kind"] for r in both] == ["message", "event"]
    assert both[1]["body"] == body
    found = await read("records.search", {"text": "релиз", "kinds": ["event"]})
    assert [r["kind"] for r in found["records"]] == ["event"]

    local = {**event.body, "external_id": "local", "body": {**body, "start": "2026-03-29T10:00:00"}}
    with pytest.raises(BadRequest):
        await store.ingest(RawEvent("raw.record.v1", local, envelope.parse(headers), 1), None)
