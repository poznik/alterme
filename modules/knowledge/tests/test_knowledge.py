"""Knowledge: pass canaries, raw revisions before every release, people over machines."""

from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from alterme import BadRequest, Conflict, Denied, Module, Unavailable, envelope, ulid
from alterme.testing import CanaryCall, CanaryRecord, PassCanaries
from conftest import MANIFEST, FakeRaw, prepare_bus
from nats.aio.client import Client

from app import create_app
from store import ensure_sphere

FAMILY = ("family",)


def later(hours: int = 1) -> str:
    return (datetime.now(UTC) + timedelta(hours=hours)).isoformat().replace("+00:00", "Z")


class TestKnowledgePasses(PassCanaries):
    instance = "knowledge"
    act_name = "knowledge.curate"

    @pytest.fixture(autouse=True)
    def setup(self, store):
        self.store = store
        self.ids: dict[str, str] = {}

    def make_app(self) -> Module:
        return create_app(dsn=self.store.dsn)

    def manifest(self) -> Path:
        return MANIFEST

    async def prepare_bus(self, nc: Client) -> None:
        await prepare_bus(nc)

    async def seed(self, app: Module, records: list[CanaryRecord]) -> None:
        async with await self.store.connect() as conn:
            for record in records:
                self.ids[record.id] = ulid.new()
                if not record.spheres:
                    continue  # an item always has spheres: the probe asks for an absent one
                node = await ensure_sphere(conn, record.spheres[0])
                await conn.execute(
                    """INSERT INTO items (id, kind, text, node, spheres, produced_by, key)
                       VALUES (%s, 'note', 'Пробная запись', %s, %s, 'seed', %s)""",
                    (self.ids[record.id], node, list(record.spheres), record.id),
                )

    async def read(self, call: CanaryCall, ids: list[str]) -> list[str]:
        probes = {self.ids[key]: key for key in ids}
        result = await call("knowledge.v1", "items.get", {"ids": list(probes)})
        return [probes[row["id"]] for row in result["items"]]

    async def act(self, call: CanaryCall) -> None:
        # A pending proposal of the allowed sphere; deciding it needs the curate action.
        parent = (await call("knowledge.v1", "nodes.tree", {"depth": 0}))["nodes"][0]["id"]
        created = await call(
            "knowledge.v1",
            "proposals.create",
            {
                "op": "create-node",
                "payload": {"parent": parent, "kind": "topic", "title": ulid.new()},
                "reason": "Проверка действия",
            },
        )
        await call("knowledge.v1", "proposals.decide", {"id": created["id"], "decision": "reject"})

    async def write(self, call: CanaryCall, spheres: list[str]) -> None:
        await call(
            "knowledge.v1",
            "items.upsert",
            {"key": ulid.new(), "kind": "note", "text": "Новая запись", "spheres": spheres},
        )


@pytest.fixture
def api(bus):
    caller, gate, _ = bus

    async def call(method, body, *, read=FAMILY, write=None, acts=(), kind="member", sub="m_alice"):
        token = gate.issue(
            kind=kind,
            sub=sub if kind != "service" else "atlas",
            place="pl_test" if kind == "member" else None,
            bearer="atlas",
            read=read,
            write=read if write is None else write,
            acts=acts,
        )
        return await caller.call("knowledge.v1", method, body, pass_=token)

    return call


async def produce(api, raw: FakeRaw, *, sphere="family", key="task-1", **fields):
    source = raw.add(sphere)
    body = {"key": key, "kind": "task", "text": "Отправить отчёт", "sources": [raw.ref(source)]}
    body.update(fields)
    reply = await api("items.upsert", body, kind="service", read=("family", "work"))
    return reply["id"], source


async def test_live_canary_uses_the_sphere_filter(bus):
    caller, gate, _ = bus
    token = gate.issue(kind="canary", sub="gate", place=None, bearer="gate", read=["family"])
    inbox = f"_INBOX.gate.{ulid.new()}"
    sub = await caller.nc.subscribe(inbox, max_msgs=1)
    await caller.nc.publish(
        "sys.knowledge.canary",
        envelope.encode_body({"pass": token, "foreign": ["work"]}),
        reply=inbox,
        headers=envelope.build(instance="gate", type="sys.canary.v1"),
    )
    reply = await sub.next_msg(timeout=5)
    assert envelope.decode_body(reply.data) == {"released": [["family"]]}


async def test_relabeled_source_closes_the_item_at_once(bus, api):
    _, _, raw = bus
    item_id, source = await produce(api, raw)
    got = (await api("items.get", {"ids": [item_id]}))["items"][0]
    assert got["spheres"] == ["family"] and got["text"] == "Отправить отчёт"
    assert raw.kinds[-1] == "service"
    assert [i["id"] for i in (await api("items.query", {"kinds": ["task"]}))["items"]] == [item_id]

    # The rule changes in raw; no relabel event reached knowledge yet.
    raw.relabel(source, "work")
    with pytest.raises(Denied):
        await api("items.get", {"ids": [item_id]})
    with pytest.raises(Denied):
        await api("items.get", {"ids": [item_id]}, read=("family", "work"))
    assert (await api("items.query", {}))["items"] == []

    # Back to the old sphere: still closed until the producer recomputes the item.
    raw.relabel(source, "family")
    with pytest.raises(Denied):
        await api("items.get", {"ids": [item_id]})
    await api(
        "items.upsert",
        {"key": "task-1", "sources": [raw.ref(source)]},
        kind="service",
        read=("family", "work"),
    )
    assert (await api("items.get", {"ids": [item_id]}))["items"][0]["id"] == item_id

    raw.relabel(source, None)
    with pytest.raises(Denied):
        await api("items.get", {"ids": [item_id]}, read=("family", "work"))


async def test_default_placed_item_follows_its_sources_to_another_sphere(bus, api):
    _, _, raw = bus
    item_id, source = await produce(api, raw)
    raw.relabel(source, "work")
    reply = await api(
        "items.upsert",
        {"key": "task-1", "sources": [raw.ref(source)]},
        kind="service",
        read=("family", "work"),
    )
    assert reply["changed"] == ["node", "sources", "spheres"]
    got = (await api("items.get", {"ids": [item_id]}, read=("work",)))["items"][0]
    assert got["spheres"] == ["work"]
    node = (await api("nodes.get", {"ids": [got["node"]]}, read=("work",)))["nodes"][0]
    assert (node["kind"], node["sphere"]) == ("other", "work")
    with pytest.raises(Denied):
        await api("items.get", {"ids": [item_id]})


async def test_raw_refusal_refuses_the_release(bus, api):
    _, _, raw = bus
    item_id, _ = await produce(api, raw)
    for status in ("unavailable", "denied"):
        raw.status = status
        with pytest.raises(Unavailable):
            await api("items.get", {"ids": [item_id]})
        with pytest.raises(Unavailable):
            await api("items.query", {})
    raw.status = "ok"
    assert (await api("items.get", {"ids": [item_id]}))["items"]


async def test_producer_cannot_cite_a_stale_source_or_widen_spheres(bus, api):
    _, _, raw = bus
    source = raw.add("work")
    stale = raw.ref(source)
    raw.relabel(source, "work")
    with pytest.raises(Conflict):
        await api(
            "items.upsert",
            {"key": "k", "kind": "task", "text": "x", "sources": [stale]},
            kind="service",
            read=("family", "work"),
        )
    # The spheres of the item come from raw, not from the producer.
    with pytest.raises(Denied):
        await api(
            "items.upsert",
            {"key": "k", "kind": "task", "text": "x", "sources": [raw.ref(source)]},
            kind="service",
            read=("family",),
        )


async def test_human_edit_is_not_overwritten_by_the_producer(bus, api):
    _, _, raw = bus
    item_id, _ = await produce(api, raw, due="2026-12-20T09:00:00Z")
    edited = await api(
        "items.edit", {"id": item_id, "fields": {"due": "2026-12-21T09:00:00+01:00"}}
    )
    assert edited["item"]["due"] == "2026-12-21T08:00:00Z"
    assert edited["item"]["human_fields"] == ["due"]

    cited = (await api("items.get", {"ids": [item_id]}))["items"][0]["sources"]
    again = {"key": "task-1", "sources": cited, "kind": "task"}
    with pytest.raises(Conflict) as caught:
        await api(
            "items.upsert",
            {**again, "due": "2026-12-22T09:00:00Z"},
            kind="service",
            read=("family", "work"),
        )
    assert caught.value.details == {"fields": ["due"]}
    reply = await api(
        "items.upsert",
        {**again, "text": "Отправить отчёт до обеда"},
        kind="service",
        read=("family", "work"),
    )
    assert reply == {"id": item_id, "created": False, "changed": ["text"]}
    item = (await api("items.get", {"ids": [item_id]}))["items"][0]
    assert item["due"] == "2026-12-21T08:00:00Z" and item["text"] == "Отправить отчёт до обеда"

    entries = (await api("log", {"entity": "item", "id": item_id}))["entries"]
    assert [(e["actor_kind"], e["actor"], e["field"]) for e in entries[:2]] == [
        ("instance", "atlas", "text"),
        ("member", "m_alice", "due"),
    ]
    # A member without write to the item sphere cannot edit it.
    with pytest.raises(Denied):
        await api("items.edit", {"id": item_id, "fields": {"status": "done"}}, write=())


async def test_done_button_changes_the_task_once(bus, api):
    caller, gate, raw = bus
    item_id, _ = await produce(api, raw)
    offer = await api(
        "items.offer",
        {"id": item_id, "action": "done", "members": ["m_alice", "m_bob"], "expires": later()},
        kind="service",
        read=("family", "work"),
    )

    def press_pass(sub="m_alice", write=FAMILY, executor="knowledge"):
        return gate.issue(
            kind="press", sub=sub, bearer="atlas", read=(), write=write, executor=executor
        )

    async def press(token=offer["token"], pass_=None):
        return await caller.call(
            "button.v1",
            "press",
            {"token": token},
            instance="knowledge",
            pass_=pass_ or press_pass(),
        )

    with pytest.raises(Denied):
        await press(pass_=press_pass(sub="m_carol"))
    with pytest.raises(Denied):
        await press(pass_=press_pass(write=("work",)))
    with pytest.raises(Denied):
        await press(pass_=press_pass(executor="other"))
    with pytest.raises(Denied):
        await press(token="x" * 43)
    with pytest.raises(Denied):
        member = gate.issue(bearer="atlas", read=FAMILY, write=FAMILY)
        await caller.call(
            "button.v1", "press", {"token": offer["token"]}, instance="knowledge", pass_=member
        )

    assert await press() == {"label": "✅ Сделано", "done": True}
    assert await press(pass_=press_pass(sub="m_bob")) == {"label": "✅ Сделано", "done": True}
    item = (await api("items.get", {"ids": [item_id]}))["items"][0]
    assert item["status"] == "done" and item["human_fields"] == ["status"]
    entries = (await api("log", {"entity": "item", "id": item_id}))["entries"]
    assert [e["field"] for e in entries].count("status") == 1
    assert entries[0]["actor"] == "m_alice"

    with pytest.raises(BadRequest):
        await api(
            "items.offer",
            {"id": item_id, "action": "done", "members": ["m_alice"], "expires": later(24 * 8)},
            kind="service",
            read=("family", "work"),
        )


async def test_people_show_only_facts_of_pass_spheres(bus, api):
    _, _, raw = bus
    source = raw.add("work")
    person = await api(
        "people.upsert",
        {
            "facts": [
                {"kind": "name", "value": "Боб", "sphere": "work"},
                {
                    "kind": "address",
                    "value": "mailto:bob@example.com",
                    "sphere": "work",
                    "sources": [raw.ref(source)],
                },
                {"kind": "role", "value": "сосед", "sphere": "family"},
            ]
        },
        kind="service",
        read=("family", "work"),
    )
    family = (await api("people.get", {"ids": [person["id"]]}))["people"][0]
    assert family["names"] == [] and family["role"] == [{"value": "сосед", "sphere": "family"}]
    with pytest.raises(Denied):
        await api("people.resolve", {"address": "mailto:bob@example.com"})
    work = await api("people.resolve", {"address": "mailto:bob@example.com"}, read=("work",))
    assert work["person"]["role"] == [] and work["person"]["names"][0]["value"] == "Боб"
    raw.relabel(source, "family")
    with pytest.raises(Denied):
        await api("people.resolve", {"address": "mailto:bob@example.com"}, read=("family", "work"))
    found = await api("people.search", {"text": "БОБ".lower()}, read=("work",))
    assert [p["id"] for p in found["people"]] == [person["id"]]


async def test_structure_changes_through_proposals(bus, api, store):
    _, _, raw = bus
    async with await store.connect() as conn:
        other = await ensure_sphere(conn, "family")
        root = (
            await (
                await conn.execute("SELECT parent FROM nodes WHERE id = %s", (other,))
            ).fetchone()
        )["parent"]
    with pytest.raises(BadRequest):
        await api("nodes.upsert", {"parent": root, "kind": "topic", "title": "Музыка"})
    proposal = {
        "op": "create-node",
        "payload": {"parent": root, "kind": "topic", "title": "Музыка"},
        "reason": "Пять писем про концерты",
    }
    created = await api("proposals.create", proposal, kind="service", read=("family",))
    assert created["status"] == "pending"
    with pytest.raises(Denied):
        await api("proposals.decide", {"id": created["id"], "decision": "reject"})
    await api(
        "proposals.decide", {"id": created["id"], "decision": "reject"}, acts=["knowledge.curate"]
    )
    # A rejected proposal is remembered and not offered again.
    assert await api("proposals.create", proposal, kind="service", read=("family",)) == {
        "id": created["id"],
        "status": "rejected",
    }

    renamed = dict(proposal, payload={**proposal["payload"], "title": "Концерты"})
    second = await api("proposals.create", renamed, kind="service", read=("family",))
    decided = await api(
        "proposals.decide", {"id": second["id"], "decision": "accept"}, acts=["knowledge.curate"]
    )
    tree = (await api("nodes.tree", {"root": root}))["nodes"]
    assert {"Другое", "Концерты"} <= {n["title"] for n in tree}
    assert decided["node"] in {n["id"] for n in tree}
    assert (await api("nodes.tree", {}, read=("work",)))["nodes"] == []

    first, _ = await produce(api, raw, key="a")
    second_item, _ = await produce(api, raw, key="b")
    merge = await api(
        "proposals.create",
        {
            "op": "merge",
            "targets": [first, second_item],
            "payload": {"into": first},
            "reason": "Одна задача",
        },
        kind="service",
        read=("family",),
    )
    await api(
        "proposals.decide", {"id": merge["id"], "decision": "accept"}, acts=["knowledge.curate"]
    )
    assert [i["id"] for i in (await api("items.query", {}))["items"]] == [first]
    merged = (await api("items.get", {"ids": [second_item]}))["items"][0]
    assert merged["merged_into"] == first
