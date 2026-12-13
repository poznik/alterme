"""Knowledge: topics, people and items derived from raw, with human edits above machine ones.

Every release checks the pass spheres in SQL and then asks raw whether all sources of
the page keep their revisions (decision 131). A refusal or silence of raw refuses the
release. An event about relabeling only starts recomputation; it never opens access.
"""

from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import secrets
from collections.abc import Iterable
from contextlib import suppress
from datetime import UTC, datetime, timedelta
from typing import Any

from alterme import (
    BadRequest,
    BusError,
    Conflict,
    Denied,
    Module,
    Pass,
    Request,
    Unavailable,
    ulid,
)
from psycopg import AsyncConnection
from psycopg.conninfo import make_conninfo
from psycopg.sql import SQL, Composable, Identifier, Placeholder
from psycopg.types.json import Jsonb

from store import (
    EDITABLE,
    ITEM_FIELDS,
    NODE_EDITABLE,
    Store,
    ensure_sphere,
    item_json,
    log_edit,
    must,
    node_json,
    notify,
    one,
    parse_time,
    utc,
)

log = logging.getLogger(__name__)

VISIBLE = SQL("cardinality(i.spheres) > 0 AND i.spheres <@ %(read)s::text[]")


def assignments(columns: dict[str, str]) -> Composable:
    """``column = %(param)s`` for whitelisted columns, keyed by parameter name."""
    return SQL(", ").join(
        SQL("{} = {}").format(Identifier(column), Placeholder(param))
        for param, column in columns.items()
    )


REVISIONS_BATCH = 500
OFFER_TTL = timedelta(days=7)
DONE = {"label": "✅ Сделано", "done": True}
CURATE = "knowledge.curate"
FACT_LISTS = {
    "name": "names",
    "address": "addresses",
    "org": "org",
    "role": "role",
    "relation": "relations",
    "participation": "participation",
}


def actor(req: Request) -> tuple[str, str]:
    """A member presses and edits; a service pass speaks for its instance."""
    if req.pass_ is None:
        raise Denied()
    if req.pass_.kind in ("member", "press"):
        return "member", req.pass_.sub
    return "instance", req.source


def require_write(pass_: Pass | None, spheres: Iterable[str]) -> None:
    if pass_ is None:
        raise Denied()
    pass_.require_write(spheres)


def times(body: dict[str, Any], *names: str) -> dict[str, datetime | None]:
    try:
        return {name: parse_time(body.get(name)) for name in names}
    except ValueError as exc:
        raise BadRequest("time needs an offset") from exc


def same(field: str, old: Any, new: Any) -> bool:
    if field == "people":
        return sorted(old or []) == sorted(new or [])
    return old == new


class Raw:
    """Current revisions of raw sources, asked with the service pass of this instance."""

    def __init__(self, app: Module):
        self.app = app

    async def state(self, ids: Iterable[str]) -> dict[str, dict[str, Any]]:
        wanted = sorted(set(ids))
        if not wanted:
            return {}
        found: dict[str, dict[str, Any]] = {}
        try:
            service = await self.app.passes.service()
            for start in range(0, len(wanted), REVISIONS_BATCH):
                reply = await self.app.call(
                    "raw.v1",
                    "sources.revisions",
                    {"ids": wanted[start : start + REVISIONS_BATCH]},
                    pass_=service,
                )
                for source in reply["sources"]:
                    found[source["id"]] = source
        except (BusError, KeyError, TypeError) as exc:
            log.warning("raw did not confirm sources (%s)", type(exc).__name__)
            raise Unavailable("raw does not confirm sources", retry_after=5) from exc
        return found

    @staticmethod
    def fresh(sources: list[dict[str, Any]], state: dict[str, dict[str, Any]]) -> bool:
        for source in sources:
            current = state.get(source["source"])
            if (
                current is None
                or current.get("mode") != "read"
                or current.get("revision") != source["revision"]
            ):
                return False
        return True

    async def released(self, rows: list[dict[str, Any]]) -> list[dict[str, Any]]:
        state = await self.state(s["source"] for r in rows for s in r["sources"])
        return [r for r in rows if self.fresh(r["sources"], state)]

    async def spheres(self, sources: list[dict[str, Any]]) -> set[str]:
        """Spheres of sources a producer cites; a stale or closed one is a conflict."""
        state = await self.state(s["source"] for s in sources)
        if not self.fresh(sources, state):
            raise Conflict("a source changed its rule", code="stale_source")
        return {state[s["source"]]["sphere"] for s in sources}


def create_app(*, dsn: str | None = None) -> Module:
    app = Module()
    raw = Raw(app)
    store: Store
    ready = asyncio.Event()
    worker: asyncio.Task[None] | None = None
    delayed = False

    async def publish_pending() -> None:
        nonlocal delayed
        while True:
            ready.clear()
            try:
                count = await store.flush_outbox(app)
                delayed = False
                if count:
                    continue
            except Exception as exc:
                delayed = True
                log.warning("outbox delayed (%s)", type(exc).__name__)
            with suppress(TimeoutError):
                await asyncio.wait_for(ready.wait(), timeout=5 if delayed else 60)

    @app.on_start
    async def start() -> None:
        nonlocal store, worker
        connection = dsn
        if connection is None:
            fields = app.instance.database()
            connection = make_conninfo(
                host=fields["host"],
                port=fields["port"],
                dbname=fields["database"],
                user=fields["user"],
                password=fields["password"],
                connect_timeout=5,
            )
        store = Store(connection)
        await store.migrate()
        worker = asyncio.create_task(publish_pending())

    @app.on_stop
    async def stop() -> None:
        if worker is not None:
            worker.cancel()
            with suppress(asyncio.CancelledError):
                await worker

    @app.on_restored
    async def restored() -> None:
        ready.set()

    def read_of(req: Request) -> list[str]:
        if req.pass_ is None:
            raise Denied()
        return sorted(req.pass_.read)

    async def visible_items(
        conn: AsyncConnection, req: Request, ids: list[str], *, lock: bool = False
    ) -> list[dict[str, Any]]:
        query = SQL("SELECT * FROM items i WHERE i.id = ANY(%(ids)s) AND {}{}").format(
            VISIBLE, SQL(" FOR UPDATE") if lock else SQL("")
        )
        rows = await (await conn.execute(query, {"ids": ids, "read": read_of(req)})).fetchall()
        return list(rows)

    async def released_item(req: Request, item_id: str) -> dict[str, Any]:
        async with await store.connect() as conn:
            rows = await visible_items(conn, req, [item_id])
        rows = await raw.released(rows)
        if not rows or rows[0]["merged_into"]:
            raise Denied()
        return rows[0]

    # -- items ---------------------------------------------------------------------------

    @app.rpc("knowledge.v1", "items.get", needs_pass=True)
    async def items_get(req: Request) -> dict[str, Any]:
        ids = req.body["ids"]
        async with await store.connect() as conn:
            rows = await visible_items(conn, req, ids)
        rows = await raw.released(rows)
        await app.audit_release(req, released=len(rows), denied=len(ids) - len(rows))
        if not rows:
            raise Denied()
        order = {item_id: n for n, item_id in enumerate(ids)}
        return {"items": [item_json(r) for r in sorted(rows, key=lambda r: order[r["id"]])]}

    @app.rpc("knowledge.v1", "items.query", needs_pass=True)
    async def items_query(req: Request) -> dict[str, Any]:
        body = req.body
        bounds = times(body, "due_from", "due_to", "since")
        limit = body.get("limit", 50)
        cursor = body.get("cursor")
        if cursor is not None and not cursor.isdigit():
            raise BadRequest("bad cursor")
        params: dict[str, Any] = {
            "read": read_of(req),
            "kinds": body.get("kinds"),
            "nodes": body.get("nodes"),
            "people": body.get("people"),
            "owner": body.get("owner"),
            "status": body.get("status", ["open", "done"]),
            "text": body.get("text"),
            "after": int(cursor) if cursor else 0,
            "count": limit + 1,
            **bounds,
        }
        query = SQL("""
            SELECT * FROM items i WHERE {} AND i.merged_into IS NULL
              AND i.seq > %(after)s AND i.status = ANY(%(status)s::text[])
              AND (%(kinds)s::text[] IS NULL OR i.kind = ANY(%(kinds)s::text[]))
              AND (%(nodes)s::text[] IS NULL OR i.node IN (
                    WITH RECURSIVE sub AS (
                        SELECT id FROM nodes WHERE id = ANY(%(nodes)s::text[])
                        UNION ALL SELECT n.id FROM nodes n JOIN sub ON n.parent = sub.id
                    ) SELECT id FROM sub))
              AND (%(people)s::text[] IS NULL OR i.people && %(people)s::text[])
              AND (%(owner)s::text IS NULL OR i.owner = %(owner)s)
              AND (%(due_from)s::timestamptz IS NULL OR i.due >= %(due_from)s)
              AND (%(due_to)s::timestamptz IS NULL OR i.due < %(due_to)s)
              AND (%(since)s::timestamptz IS NULL OR i.updated_at >= %(since)s)
              AND (%(text)s::text IS NULL
                   OR strpos(lower(i.text || ' ' || i.details), lower(%(text)s)) > 0)
            ORDER BY i.seq LIMIT %(count)s
        """).format(VISIBLE)
        async with await store.connect() as conn:
            rows = list(await (await conn.execute(query, params)).fetchall())
        more = len(rows) > limit
        rows = rows[:limit]
        next_cursor = str(rows[-1]["seq"]) if more else None
        released = await raw.released(rows)
        await app.audit_release(req, released=len(released), denied=len(rows) - len(released))
        return {"items": [item_json(r) for r in released], "cursor": next_cursor}

    @app.rpc("knowledge.v1", "items.upsert", needs_pass=True)
    async def items_upsert(req: Request) -> dict[str, Any]:
        body = req.body
        producer = req.source
        if body.get("produced_by", producer) != producer:
            raise BadRequest("produced_by is the calling instance")
        values: dict[str, Any] = {f: body[f] for f in ITEM_FIELDS if f in body}
        if "due" in values:
            values["due"] = times(body, "due")["due"]
        spheres = await raw.spheres(body["sources"]) if "sources" in body else set()
        spheres |= set(body.get("spheres", []))
        who = actor(req)
        async with await store.connect() as conn, conn.transaction():
            old = await one(
                conn,
                "SELECT * FROM items WHERE produced_by = %s AND key = %s FOR UPDATE",
                (producer, body["key"]),
            )
            if old is None and not {"kind", "text"} <= values.keys():
                raise BadRequest("a new item needs kind and text")
            if old is not None and "sources" not in body:
                # Without new sources the item keeps the spheres they gave it.
                spheres |= set(old["spheres"])
            node_id = values.get("node") or (old["node"] if old else None)
            if node_id:
                node = await one(conn, "SELECT sphere, kind FROM nodes WHERE id = %s", (node_id,))
                if node is None:
                    raise Denied("unknown node")
                if (
                    old is not None
                    and "node" not in values
                    and "sources" in body
                    and spheres
                    and node["kind"] == "other"
                    and node["sphere"] not in spheres
                    and "node" not in old["human_fields"]
                ):
                    # Placed in "Other" by default and its sources moved: follow them.
                    node_id = None
                else:
                    spheres.add(node["sphere"])
            if not spheres:
                raise BadRequest("an item needs sources, spheres or a node")
            require_write(req.pass_, spheres | set(old["spheres"] if old else ()))
            if not node_id:
                node_id = await ensure_sphere(conn, min(spheres))
            values["node"] = node_id
            new_sources = body.get("sources", old["sources"] if old else [])
            if old is None:
                item_id = ulid.new()
                row = await one(
                    conn,
                    """INSERT INTO items (id, kind, text, details, node, people, owner, due,
                           status, importance, sources, spheres, produced_by, key)
                       VALUES (%(id)s, %(kind)s, %(text)s, %(details)s, %(node)s, %(people)s,
                           %(owner)s, %(due)s, %(status)s, %(importance)s, %(sources)s,
                           %(spheres)s, %(producer)s, %(key)s) RETURNING *""",
                    {
                        "id": item_id,
                        "kind": values["kind"],
                        "text": values["text"],
                        "details": values.get("details", ""),
                        "node": node_id,
                        "people": values.get("people", []),
                        "owner": values.get("owner"),
                        "due": values.get("due"),
                        "status": values.get("status", "open"),
                        "importance": values.get("importance"),
                        "sources": Jsonb(new_sources),
                        "spheres": sorted(spheres),
                        "producer": producer,
                        "key": body["key"],
                    },
                )
                row = must(row)
                await log_edit(conn, "item", item_id, who, "created", None, item_json(row))
                await notify(
                    conn,
                    "knowledge.changed.v1",
                    {"entity": "item", "id": item_id, "op": "created"},
                    sorted(spheres),
                )
                ready.set()
                return {"id": item_id, "created": True, "changed": []}

            changes = {f: v for f, v in values.items() if not same(f, old[f], v)}
            locked = sorted(f for f in changes if f in old["human_fields"])
            if who[0] == "instance" and locked:
                raise Conflict(
                    "a person edited these fields", code="human_edit", details={"fields": locked}
                )
            if new_sources != old["sources"]:
                changes["sources"] = new_sources
            if sorted(spheres) != sorted(old["spheres"]):
                changes["spheres"] = sorted(spheres)
            if changes:
                await write_item(conn, old, changes, who)
                ready.set()
            return {"id": old["id"], "created": False, "changed": sorted(changes)}

    async def write_item(
        conn: AsyncConnection, old: dict[str, Any], changes: dict[str, Any], who: tuple[str, str]
    ) -> dict[str, Any]:
        params = {f: Jsonb(v) if f == "sources" else v for f, v in changes.items()}
        columns = {f: f for f in changes}
        if who[0] == "member":
            params["human_fields"] = sorted(
                set(old["human_fields"]) | (set(changes) & set(EDITABLE))
            )
            columns["human_fields"] = "human_fields"
        params["id"] = old["id"]
        row = await one(
            conn,
            SQL("UPDATE items SET {}, updated_at = now() WHERE id = %(id)s RETURNING *").format(
                assignments(columns)
            ),
            params,
        )
        row = must(row)
        for field, value in changes.items():
            await log_edit(conn, "item", old["id"], who, field, old[field], value)
        spheres = sorted(set(row["spheres"]) | set(old["spheres"]))
        await notify(
            conn,
            "knowledge.changed.v1",
            {"entity": "item", "id": old["id"], "op": "updated"},
            spheres,
        )
        return dict(row)

    @app.rpc("knowledge.v1", "items.edit", needs_pass=True)
    async def items_edit(req: Request) -> dict[str, Any]:
        fields = dict(req.body["fields"])
        if "due" in fields:
            fields["due"] = times(fields, "due")["due"]
        seen = await released_item(req, req.body["id"])
        require_write(req.pass_, seen["spheres"])
        who = actor(req)
        async with await store.connect() as conn, conn.transaction():
            rows = await visible_items(conn, req, [seen["id"]], lock=True)
            if not rows or rows[0]["sources"] != seen["sources"] or rows[0]["merged_into"]:
                raise Conflict("the item changed, read it again")
            old = rows[0]
            if "node" in fields:
                node = await one(conn, "SELECT sphere FROM nodes WHERE id = %s", (fields["node"],))
                if node is None or node["sphere"] not in old["spheres"]:
                    raise Denied("node outside the item spheres")
            changes = {f: v for f, v in fields.items() if not same(f, old[f], v)}
            locked = sorted(f for f in changes if f in old["human_fields"])
            if who[0] == "instance" and locked:
                raise Conflict(
                    "a person edited these fields", code="human_edit", details={"fields": locked}
                )
            row = await write_item(conn, old, changes, who) if changes else old
        ready.set()
        return {"item": item_json(row)}

    @app.rpc("knowledge.v1", "items.offer", needs_pass=True)
    async def items_offer(req: Request) -> dict[str, Any]:
        expires = times(req.body, "expires")["expires"]
        now = datetime.now(UTC)
        if expires is None or not now < expires <= now + OFFER_TTL:
            raise BadRequest("expires must be within seven days")
        item = await released_item(req, req.body["id"])
        require_write(req.pass_, item["spheres"])
        token = secrets.token_urlsafe(32)
        async with await store.connect() as conn:
            await conn.execute(
                """INSERT INTO offers (token_hash, item, action, members, expires, created_by)
                   VALUES (%s, %s, %s, %s, %s, %s)""",
                (
                    hashlib.sha256(token.encode()).hexdigest(),
                    item["id"],
                    req.body["action"],
                    sorted(set(req.body["members"])),
                    expires,
                    req.source,
                ),
            )
        return {"token": token, "expires": utc(expires)}

    @app.rpc("button.v1", "press", needs_pass=True)
    async def press(req: Request) -> dict[str, Any]:
        # The SDK has checked kind: press, this executor and the addressed subject.
        if req.pass_ is None:
            raise Denied()
        digest = hashlib.sha256(req.body["token"].encode()).hexdigest()
        async with await store.connect() as conn:
            offer = await one(conn, "SELECT * FROM offers WHERE token_hash = %s", (digest,))
            if offer is None or req.pass_.sub not in offer["members"]:
                raise Denied("unknown token or member")
            if offer["result"] is not None:
                return dict(offer["result"])
            if offer["expires"] <= datetime.now(UTC):
                raise Denied("token expired")
            item = await one(conn, "SELECT * FROM items WHERE id = %s", (offer["item"],))
        item = must(item)
        require_write(req.pass_, item["spheres"])
        if item["merged_into"] or not await raw.released([item]):
            raise Denied("item is closed")
        who = actor(req)
        async with await store.connect() as conn, conn.transaction():
            offer = await one(
                conn, "SELECT * FROM offers WHERE token_hash = %s FOR UPDATE", (digest,)
            )
            offer = must(offer)
            if offer["result"] is not None:
                return dict(offer["result"])
            old = await one(conn, "SELECT * FROM items WHERE id = %s FOR UPDATE", (offer["item"],))
            old = must(old)
            if old["sources"] != item["sources"] or old["spheres"] != item["spheres"]:
                raise Conflict("the item changed, press again")
            if old["status"] != "done":
                await write_item(conn, old, {"status": "done"}, who)
            await conn.execute(
                """UPDATE offers SET used_by = %s, used_at = now(), result = %s
                   WHERE token_hash = %s""",
                (who[1], Jsonb(DONE), digest),
            )
        ready.set()
        return dict(DONE)

    # -- nodes ---------------------------------------------------------------------------

    @app.rpc("knowledge.v1", "nodes.tree", needs_pass=True)
    async def nodes_tree(req: Request) -> dict[str, Any]:
        body = req.body
        params = {
            "read": read_of(req),
            "root": body.get("root"),
            "depth": body.get("depth", 3),
            "status": body.get("status", ["candidate", "active", "closed"]),
        }
        async with await store.connect() as conn:
            rows = await (
                await conn.execute(
                    """WITH RECURSIVE t AS (
                           SELECT n.*, 0 AS level FROM nodes n
                           WHERE n.sphere = ANY(%(read)s::text[])
                             AND (n.id = %(root)s OR (%(root)s::text IS NULL AND n.parent IS NULL))
                           UNION ALL
                           SELECT c.*, t.level + 1 FROM nodes c JOIN t ON c.parent = t.id
                           WHERE t.level < %(depth)s AND c.sphere = ANY(%(read)s::text[])
                       ) SELECT * FROM t WHERE status = ANY(%(status)s::text[])
                       ORDER BY level, sphere, title, id""",
                    params,
                )
            ).fetchall()
        if body.get("root") and not rows:
            await app.audit_release(req, released=0, denied=1)
            raise Denied()
        await app.audit_release(req, released=len(rows), denied=0)
        return {"nodes": [node_json(r) for r in rows]}

    @app.rpc("knowledge.v1", "nodes.get", needs_pass=True)
    async def nodes_get(req: Request) -> dict[str, Any]:
        ids = req.body["ids"]
        async with await store.connect() as conn:
            rows = await (
                await conn.execute(
                    """SELECT * FROM nodes
                       WHERE id = ANY(%(ids)s) AND sphere = ANY(%(read)s::text[])
                       ORDER BY array_position(%(ids)s::text[], id)""",
                    {"ids": ids, "read": read_of(req)},
                )
            ).fetchall()
        await app.audit_release(req, released=len(rows), denied=len(ids) - len(rows))
        if not rows:
            raise Denied()
        return {"nodes": [node_json(r) for r in rows]}

    @app.rpc("knowledge.v1", "nodes.upsert", needs_pass=True)
    async def nodes_upsert(req: Request) -> dict[str, Any]:
        body = req.body
        bounds = times(body, "start", "end")
        who = actor(req)
        async with await store.connect() as conn, conn.transaction():
            if "id" not in body:
                if body.get("kind") not in ("series", "instance"):
                    raise BadRequest("upper levels are created through a proposal")
                if "title" not in body or "parent" not in body:
                    raise BadRequest("a new node needs parent and title")
                parent = await one(conn, "SELECT * FROM nodes WHERE id = %s", (body["parent"],))
                if parent is None:
                    raise Denied("unknown parent")
                require_write(req.pass_, [parent["sphere"]])
                node_id = ulid.new()
                row = await one(
                    conn,
                    """INSERT INTO nodes (id, parent, kind, title, aliases, sphere, status,
                           start_at, end_at) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s)
                       RETURNING *""",
                    (
                        node_id,
                        parent["id"],
                        body["kind"],
                        body["title"],
                        body.get("aliases", []),
                        parent["sphere"],
                        body.get("status", "active"),
                        bounds["start"],
                        bounds["end"],
                    ),
                )
                row = must(row)
                await log_edit(conn, "node", node_id, who, "created", None, node_json(row))
                await notify(
                    conn,
                    "knowledge.changed.v1",
                    {"entity": "node", "id": node_id, "op": "created"},
                    [parent["sphere"]],
                )
                ready.set()
                return {"node": node_json(row)}

            if "parent" in body or "kind" in body:
                raise BadRequest("moving a node or changing its level is a proposal")
            old = await one(conn, "SELECT * FROM nodes WHERE id = %s FOR UPDATE", (body["id"],))
            if old is None:
                raise Denied("unknown node")
            require_write(req.pass_, [old["sphere"]])
            if old["kind"] in ("sphere", "other"):
                raise BadRequest("sphere roots and «Другое» keep their names")
            columns = {"start": "start_at", "end": "end_at"}
            wanted = {
                f: (bounds[f] if f in bounds else body[f]) for f in NODE_EDITABLE if f in body
            }
            changes = {f: v for f, v in wanted.items() if old[columns.get(f, f)] != v}
            locked = sorted(f for f in changes if f in old["human_fields"])
            if who[0] == "instance" and locked:
                raise Conflict(
                    "a person edited these fields", code="human_edit", details={"fields": locked}
                )
            if not changes:
                return {"node": node_json(old)}
            params = dict(changes, id=old["id"])
            targets = {f: columns.get(f, f) for f in changes}
            if who[0] == "member":
                targets["human"] = "human_fields"
                params["human"] = sorted(set(old["human_fields"]) | set(changes))
            row = await one(
                conn,
                SQL("UPDATE nodes SET {}, updated_at = now() WHERE id = %(id)s RETURNING *").format(
                    assignments(targets)
                ),
                params,
            )
            row = must(row)
            for field, value in changes.items():
                await log_edit(
                    conn, "node", old["id"], who, field, old[columns.get(field, field)], value
                )
            await notify(
                conn,
                "knowledge.changed.v1",
                {"entity": "node", "id": old["id"], "op": "updated"},
                [old["sphere"]],
            )
        ready.set()
        return {"node": node_json(row)}

    # -- people --------------------------------------------------------------------------

    async def cards(req: Request, ids: list[str]) -> list[dict[str, Any]]:
        async with await store.connect() as conn:
            facts = list(
                await (
                    await conn.execute(
                        """SELECT * FROM person_facts WHERE person = ANY(%(ids)s)
                           AND sphere = ANY(%(read)s::text[]) ORDER BY person, kind, id""",
                        {"ids": ids, "read": read_of(req)},
                    )
                ).fetchall()
            )
        facts = await raw.released(facts)
        out: dict[str, dict[str, Any]] = {}
        for fact in facts:
            card = out.setdefault(
                fact["person"], {"id": fact["person"], **{name: [] for name in FACT_LISTS.values()}}
            )
            card[FACT_LISTS[fact["kind"]]].append(
                {"value": fact["value"], "sphere": fact["sphere"]}
            )
        return [out[i] for i in ids if i in out]

    async def release_people(req: Request, ids: list[str], asked: int) -> list[dict[str, Any]]:
        found = await cards(req, ids)
        await app.audit_release(req, released=len(found), denied=max(asked - len(found), 0))
        return found

    @app.rpc("knowledge.v1", "people.get", needs_pass=True)
    async def people_get(req: Request) -> dict[str, Any]:
        found = await release_people(req, req.body["ids"], len(req.body["ids"]))
        if not found:
            raise Denied()
        return {"people": found}

    @app.rpc("knowledge.v1", "people.search", needs_pass=True)
    async def people_search(req: Request) -> dict[str, Any]:
        async with await store.connect() as conn:
            rows = await (
                await conn.execute(
                    """SELECT DISTINCT person FROM person_facts
                       WHERE kind IN ('name', 'address') AND sphere = ANY(%(read)s::text[])
                         AND strpos(lower(value #>> '{}'), lower(%(text)s)) > 0
                       ORDER BY person LIMIT %(limit)s""",
                    {
                        "read": read_of(req),
                        "text": req.body["text"],
                        "limit": req.body.get("limit", 20),
                    },
                )
            ).fetchall()
        return {"people": await release_people(req, [r["person"] for r in rows], 0)}

    @app.rpc("knowledge.v1", "people.resolve", needs_pass=True)
    async def people_resolve(req: Request) -> dict[str, Any]:
        async with await store.connect() as conn:
            rows = await (
                await conn.execute(
                    """SELECT DISTINCT person FROM person_facts
                       WHERE kind = 'address' AND value #>> '{}' = %(address)s
                         AND sphere = ANY(%(read)s::text[]) ORDER BY person""",
                    {"read": read_of(req), "address": req.body["address"]},
                )
            ).fetchall()
        address = req.body["address"]
        # The address itself must survive the release check, not only the card.
        found = [
            card
            for card in await cards(req, [r["person"] for r in rows])
            if any(a["value"] == address for a in card["addresses"])
        ]
        await app.audit_release(req, released=min(len(found), 1), denied=0 if found else 1)
        if not found:
            raise Denied()
        return {"person": found[0]}

    @app.rpc("knowledge.v1", "people.upsert", needs_pass=True)
    async def people_upsert(req: Request) -> dict[str, Any]:
        facts = req.body["facts"]
        require_write(req.pass_, {f["sphere"] for f in facts})
        for fact in facts:
            if fact.get("sources") and fact["sphere"] not in await raw.spheres(fact["sources"]):
                raise Conflict("the fact sphere differs from its source", code="stale_source")
        who = actor(req)
        async with await store.connect() as conn, conn.transaction():
            person_id = req.body.get("id")
            if person_id is None:
                person_id = ulid.new()
                await conn.execute("INSERT INTO people (id) VALUES (%s)", (person_id,))
            else:
                known = await one(
                    conn,
                    """SELECT 1 FROM person_facts WHERE person = %s
                       AND sphere = ANY(%s::text[]) LIMIT 1""",
                    (person_id, read_of(req)),
                )
                if known is None:
                    raise Denied("unknown person")
                await conn.execute(
                    "UPDATE people SET updated_at = now() WHERE id = %s", (person_id,)
                )
            for fact in facts:
                value = fact["value"]
                if fact["kind"] == "participation":
                    node = await one(
                        conn, "SELECT sphere FROM nodes WHERE id = %s", (value["node"],)
                    )
                    if node is None or node["sphere"] != fact["sphere"]:
                        raise BadRequest("participation needs a node of the fact sphere")
                if fact["kind"] == "relation":
                    other = await one(
                        conn, "SELECT 1 FROM people WHERE id = %s", (value["person"],)
                    )
                    if other is None:
                        raise BadRequest("unknown related person")
                row = await one(
                    conn,
                    """INSERT INTO person_facts (person, kind, value, sphere, sources)
                       VALUES (%s, %s, %s, %s, %s)
                       ON CONFLICT (person, kind, value, sphere)
                       DO UPDATE SET sources = EXCLUDED.sources RETURNING (xmax = 0) AS added""",
                    (
                        person_id,
                        fact["kind"],
                        Jsonb(value),
                        fact["sphere"],
                        Jsonb(fact.get("sources", [])),
                    ),
                )
                if row and row["added"]:
                    after = {"kind": fact["kind"], "value": value, "sphere": fact["sphere"]}
                    await log_edit(conn, "person", person_id, who, "fact", None, after)
            await notify(
                conn,
                "knowledge.changed.v1",
                {"entity": "person", "id": person_id, "op": "updated"},
                sorted({f["sphere"] for f in facts}),
            )
        ready.set()
        return {"id": person_id}

    # -- log -----------------------------------------------------------------------------

    @app.rpc("knowledge.v1", "log", needs_pass=True)
    async def edit_log(req: Request) -> dict[str, Any]:
        entity, entity_id = req.body["entity"], req.body["id"]
        read = read_of(req)
        async with await store.connect() as conn:
            if entity == "item":
                rows = await visible_items(conn, req, [entity_id])
            elif entity == "node":
                rows = [
                    r
                    for r in [
                        await one(conn, "SELECT sphere FROM nodes WHERE id = %s", (entity_id,))
                    ]
                    if r and r["sphere"] in read
                ]
            elif entity == "proposal":
                rows = [
                    r
                    for r in [
                        await one(conn, "SELECT spheres FROM proposals WHERE id = %s", (entity_id,))
                    ]
                    if r and set(r["spheres"]) <= set(read)
                ]
            else:
                rows = [{"sources": []}] if await cards(req, [entity_id]) else []
        if entity == "item":
            rows = await raw.released(rows)
        if not rows:
            await app.audit_release(req, released=0, denied=1)
            raise Denied()
        async with await store.connect() as conn:
            entries = await (
                await conn.execute(
                    """SELECT at, actor_kind, actor, field, before, after FROM edits
                       WHERE entity = %s AND entity_id = %s ORDER BY seq DESC LIMIT %s""",
                    (entity, entity_id, req.body.get("limit", 50)),
                )
            ).fetchall()
        if entity == "person":
            entries = [e for e in entries if (e["after"] or {}).get("sphere") in read]
        await app.audit_release(req, released=1, denied=0)
        return {"entries": [dict(e, at=utc(e["at"])) for e in entries]}

    # -- proposals -----------------------------------------------------------------------

    @app.rpc("knowledge.v1", "proposals.create", needs_pass=True)
    async def proposals_create(req: Request) -> dict[str, Any]:
        body = req.body
        op, payload, targets = body["op"], body["payload"], body.get("targets", [])
        async with await store.connect() as conn:
            if op == "create-node":
                if targets:
                    raise BadRequest("create-node has no targets")
                parent = await one(
                    conn, "SELECT sphere FROM nodes WHERE id = %s", (payload["parent"],)
                )
                if parent is None or parent["sphere"] not in read_of(req):
                    raise Denied("unknown parent")
                spheres = {parent["sphere"]}
            else:
                if payload["into"] not in targets or len(set(targets)) < 2:
                    raise BadRequest("merge needs two targets and one of them as into")
                rows = await raw.released(await visible_items(conn, req, targets))
                if len(rows) != len(set(targets)) or any(r["merged_into"] for r in rows):
                    raise Denied("targets outside the pass")
                spheres = {s for r in rows for s in r["spheres"]}
        require_write(req.pass_, spheres)
        fingerprint = hashlib.sha256(
            json.dumps([op, sorted(targets), payload], sort_keys=True, ensure_ascii=False).encode()
        ).hexdigest()
        async with await store.connect() as conn, conn.transaction():
            row = await one(
                conn,
                """INSERT INTO proposals (id, op, targets, payload, reason, evidence, spheres,
                       fingerprint, created_by) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s)
                   ON CONFLICT (fingerprint) DO NOTHING RETURNING id, status""",
                (
                    ulid.new(),
                    op,
                    sorted(targets),
                    Jsonb(payload),
                    body["reason"],
                    Jsonb(body.get("evidence", [])),
                    sorted(spheres),
                    fingerprint,
                    req.source,
                ),
            )
            if row is None:
                # A rejected proposal is remembered and not offered again.
                row = await one(
                    conn, "SELECT id, status FROM proposals WHERE fingerprint = %s", (fingerprint,)
                )
                row = must(row)
                return dict(row)
            await notify(conn, "knowledge.proposal.v1", {"id": row["id"]}, sorted(spheres))
        ready.set()
        return dict(row)

    def proposal_json(row: dict[str, Any]) -> dict[str, Any]:
        return {
            "id": row["id"],
            "op": row["op"],
            "targets": row["targets"],
            "payload": row["payload"],
            "reason": row["reason"],
            "evidence": row["evidence"],
            "spheres": row["spheres"],
            "status": row["status"],
            "created_by": row["created_by"],
        }

    @app.rpc("knowledge.v1", "proposals.list", needs_pass=True)
    async def proposals_list(req: Request) -> dict[str, Any]:
        async with await store.connect() as conn:
            rows = await (
                await conn.execute(
                    SQL("""SELECT * FROM proposals i WHERE {}
                        AND status = ANY(%(status)s::text[])
                        ORDER BY created_at, id LIMIT 100""").format(VISIBLE),
                    {"read": read_of(req), "status": req.body.get("status", ["pending"])},
                )
            ).fetchall()
        await app.audit_release(req, released=len(rows), denied=0)
        return {"proposals": [proposal_json(r) for r in rows]}

    @app.rpc("knowledge.v1", "proposals.decide", needs_pass=True)
    async def proposals_decide(req: Request) -> dict[str, Any]:
        if req.pass_ is None:
            raise Denied()
        req.pass_.require_act(CURATE)
        who = actor(req)
        async with await store.connect() as conn, conn.transaction():
            row = await one(
                conn,
                SQL("SELECT * FROM proposals i WHERE id = %(id)s AND {} FOR UPDATE").format(
                    VISIBLE
                ),
                {"id": req.body["id"], "read": read_of(req)},
            )
            if row is None:
                raise Denied("unknown proposal")
            require_write(req.pass_, row["spheres"])
            if row["status"] != "pending":
                raise Conflict("the proposal is already decided")
            status = "accepted" if req.body["decision"] == "accept" else "rejected"
            result: dict[str, Any] = {"id": row["id"], "status": status}
            if status == "accepted" and row["op"] == "create-node":
                payload = row["payload"]
                node_id = ulid.new()
                await conn.execute(
                    """INSERT INTO nodes (id, parent, kind, title, aliases, sphere)
                       VALUES (%s, %s, %s, %s, %s, %s)""",
                    (
                        node_id,
                        payload["parent"],
                        payload["kind"],
                        payload["title"],
                        payload.get("aliases", []),
                        row["spheres"][0],
                    ),
                )
                await log_edit(conn, "node", node_id, who, "created", None, payload)
                result["node"] = node_id
            elif status == "accepted":
                into = row["payload"]["into"]
                for target in row["targets"]:
                    if target == into:
                        continue
                    old = await one(conn, "SELECT * FROM items WHERE id = %s FOR UPDATE", (target,))
                    if old is None or old["merged_into"]:
                        raise Conflict("a target changed")
                    await conn.execute(
                        "UPDATE items SET merged_into = %s, updated_at = now() WHERE id = %s",
                        (into, target),
                    )
                    await log_edit(conn, "item", target, who, "merged_into", None, into)
            await conn.execute(
                """UPDATE proposals SET status = %s, decided_by = %s, decided_at = now()
                   WHERE id = %s""",
                (status, who[1], row["id"]),
            )
            await log_edit(conn, "proposal", row["id"], who, "status", "pending", status)
            await notify(conn, "knowledge.proposal.v1", {"id": row["id"]}, row["spheres"])
        ready.set()
        return result

    # -- checks --------------------------------------------------------------------------

    @app.canary
    async def canary(pass_: Pass, foreign: list[str]) -> list[list[str]]:
        allowed = sorted(pass_.read)
        probes = [[s] for s in [*allowed, *foreign]] + [[], [*allowed, *foreign]]
        async with await store.connect() as conn:
            rows = await (
                await conn.execute(
                    SQL("""SELECT spheres FROM (
                            SELECT ARRAY(SELECT jsonb_array_elements_text(p)) AS spheres
                            FROM jsonb_array_elements(%(probes)s) p
                        ) i WHERE {}""").format(VISIBLE),
                    {"read": allowed, "probes": Jsonb(probes)},
                )
            ).fetchall()
        return [list(r["spheres"]) for r in rows]

    @app.check("database")
    async def database() -> str:
        async with await store.connect() as conn:
            await conn.execute("SELECT id FROM items LIMIT 1")
        return "ok"

    @app.check("outbox")
    async def notifications() -> Any:
        return ("degraded", "Задерживается отправка уведомлений") if delayed else "ok"

    return app


if __name__ == "__main__":
    create_app().run()
