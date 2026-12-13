"""Pass-protected raw readers. Only the current source rule grants access."""

import asyncio
import hashlib
import os
import re
import time
from collections.abc import Callable
from datetime import UTC, datetime
from typing import Any, BinaryIO

import psycopg
from alterme import BadRequest, Denied, Internal, Module, Pass, Request, envelope, ulid
from psycopg.sql import SQL

from store import Store

LINK = "alterme://raw/records/"
PAGED = {"records.history", "records.thread", "records.search", "records.since"}
# Leave room for {"records":[],"cursor":"<26 chars>/<10 digits>"}.
PAGE_BYTES = envelope.MAX_BODY - 64

# NOT MATERIALIZED lets Postgres push search, pagination and id filters down.
# Test for newer versions before applying any content filters.
VISIBLE = SQL("s.mode = 'read' AND s.sphere = ANY(%(read)s::text[])")
SOURCES = SQL("WITH allowed AS NOT MATERIALIZED (SELECT * FROM sources s WHERE {}) ").format(
    VISIBLE
)
RECORDS = SOURCES + SQL("""
    , visible AS NOT MATERIALIZED (
        SELECT r.seq, r.id, r.version, r.source_id AS source, r.external_id,
               r.external_version, r.at, r.body, r.attachments, r.deleted, r.search_vector,
               s.sphere, s.revision, 'message'::text AS kind
        FROM records r JOIN allowed s ON s.id = r.source_id
    ), latest AS NOT MATERIALIZED (
        SELECT * FROM visible v WHERE NOT v.deleted AND NOT EXISTS (
            SELECT 1 FROM records n WHERE n.id = v.id AND n.version > v.version
        )
    )
""")
ANCHOR = RECORDS + SQL("""
    SELECT seq, at FROM visible WHERE id = %(anchor_id)s AND version = %(anchor_version)s
""")
COLUMNS = SQL("""
    SELECT seq, id, version, source, external_id, external_version,
           at, body, attachments, deleted, sphere, revision, kind FROM
""")
QUERIES = {
    "records.get": RECORDS
    + COLUMNS
    + SQL("""
        latest WHERE id = ANY(%(ids)s) ORDER BY array_position(%(ids)s::text[], id)
    """),
    "records.history": RECORDS
    + COLUMNS
    + SQL("""
        visible WHERE id = %(id)s AND version > %(anchor_version)s
        ORDER BY version LIMIT %(count)s
    """),
    "records.open": RECORDS
    + COLUMNS
    + SQL("""
        visible WHERE id = %(id)s AND version = %(version)s
    """),
    "records.attachment": RECORDS
    + SQL("""
        SELECT source, revision, version, attachments FROM visible WHERE id = %(id)s
          AND (%(version)s::int IS NULL OR version = %(version)s)
        ORDER BY version DESC LIMIT 1
    """),
    "records.thread": RECORDS
    + COLUMNS
    + SQL("""
        latest WHERE (id = %(id)s OR (source, body->>'thread') IN (
            SELECT source, NULLIF(body->>'thread', '') FROM latest WHERE id = %(id)s
        )) AND (%(seq)s::bigint IS NULL OR (at, seq) > (%(at)s::timestamptz, %(seq)s))
        ORDER BY at, seq LIMIT %(count)s
    """),
    "records.search": RECORDS
    + COLUMNS
    + SQL("""
        latest WHERE (%(seq)s::bigint IS NULL OR seq < %(seq)s)
          AND search_vector @@ plainto_tsquery('russian', %(text)s)
          AND kind = ANY(%(kinds)s::text[])
          AND (%(sources)s::text[] IS NULL OR source = ANY(%(sources)s::text[]))
          AND (%(authors)s::text[] IS NULL
               OR body #>> '{author,ref}' = ANY(%(authors)s::text[])
               OR body #>> '{author,address}' = ANY(%(authors)s::text[]))
          AND (%(from)s::timestamptz IS NULL OR at >= %(from)s)
          AND (%(to)s::timestamptz IS NULL OR at < %(to)s)
        ORDER BY seq DESC LIMIT %(count)s
    """),
    "records.since": RECORDS
    + COLUMNS
    + SQL("""
        visible WHERE seq > coalesce(%(seq)s::bigint, 0)
          AND kind = ANY(%(kinds)s::text[]) ORDER BY seq LIMIT %(count)s
    """),
    "sources.list": SOURCES
    + SQL("""
        SELECT s.id, s.collector, s.key, s.kind, s.title, p.id AS parent,
               s.mode, s.sphere, s.revision, true AS confirmed
        FROM allowed s LEFT JOIN allowed p ON p.id = s.parent_id
        WHERE (%(collector)s::text IS NULL OR s.collector = %(collector)s)
          AND (%(mode)s::text IS NULL OR s.mode = %(mode)s)
          AND %(confirmed)s::boolean
        ORDER BY s.collector, s.key
    """),
    "stats": RECORDS
    + SQL("""
        SELECT s.id AS source, count(r.id) AS total, max(r.at) AS last_at,
               count(r.id) FILTER (WHERE r.at >= now() - interval '24 hours') AS day
        FROM allowed s LEFT JOIN latest r ON r.source = s.id GROUP BY s.id ORDER BY s.id
    """),
}


def _parameters(req: Request) -> dict[str, Any]:
    # The SDK validates the request schema before dispatch.
    if req.pass_ is None:
        raise Denied()
    params = dict(req.body, read=list(req.pass_.read))
    if req.method == "records.open":
        match = re.fullmatch(LINK + r"([^/]{26})/([1-9][0-9]{0,9})", params["link"])
        if not match or not ulid.is_valid(match[1]):
            raise BadRequest()
        params.update(id=match[1], version=int(match[2]))
    if req.method in ("records.attachment", "records.open"):
        version = params.setdefault("version", None)
        if version is not None and (type(version) is not int or version > 2**31 - 1):
            raise BadRequest()
        if type(params.get("n", 0)) is not int:
            raise BadRequest()
    if req.method == "sources.list":
        params.setdefault("mode", None)
        params.setdefault("collector", None)
        params.setdefault("confirmed", True)
    if req.method in PAGED:
        params.update(seq=None, at=None, anchor_version=0)
        cursor = params.get("cursor")
        if cursor and not (req.method == "records.since" and cursor == "0"):
            rid, _, version = cursor.partition("/")
            if not ulid.is_valid(rid) or not re.fullmatch("[1-9][0-9]{0,9}", version):
                raise BadRequest()
            if int(version) > 2**31 - 1 or (
                req.method == "records.history" and rid != params["id"]
            ):
                raise BadRequest()
            params.update(anchor_id=rid, anchor_version=int(version))
        params.setdefault("kinds", ["message"])
        limit = params.setdefault("limit", 50)
        if type(limit) is not int:
            raise BadRequest()
        params["count"] = limit + 1
    if req.method == "records.search":
        params.setdefault("sources", None)
        params.setdefault("authors", None)
        if not params["text"].strip():
            raise BadRequest()
        for key in ("from", "to"):
            if params.setdefault(key, None) is not None:
                try:
                    params[key] = datetime.fromisoformat(params[key])
                except ValueError as exc:
                    raise BadRequest() from exc
        if params["from"] and params["to"] and params["from"] >= params["to"]:
            raise BadRequest()
    return params


def _utc(value: datetime) -> str:
    return value.astimezone(UTC).isoformat().replace("+00:00", "Z")


def _verify(content: BinaryIO, meta: dict[str, Any]) -> None:
    if os.fstat(content.fileno()).st_size != meta["size"]:
        raise Internal()
    if hashlib.file_digest(content, "sha256").hexdigest() != meta["sha256"]:
        raise Internal()
    content.seek(0)


async def _attachment(app: Module, req: Request, store: Store, row: dict[str, Any]) -> dict:
    meta = row["attachments"][req.body["n"]]
    digest = meta["sha256"]
    if not re.fullmatch("[0-9a-f]{64}", digest):
        raise Internal()
    path = store.attachments / digest
    try:
        if path.is_symlink():
            raise Internal()
        with path.open("rb") as content:
            await asyncio.to_thread(_verify, content, meta)
            # Hash outside the transaction. Recheck and serialize the handoff with relabels.
            async with await store.connect() as db:
                scope = await db.execute(
                    """SELECT sphere FROM sources
                       WHERE id = %s AND revision = %s AND mode = 'read' FOR SHARE""",
                    (row["source"], row["revision"]),
                )
                current = await scope.fetchone()
                if current and "version" not in req.body:
                    # Check after locking the source, which serializes version writes.
                    newer = await db.execute(
                        "SELECT 1 FROM records WHERE id = %s AND version > %s LIMIT 1",
                        (req.body["id"], row["version"]),
                    )
                    if await newer.fetchone():
                        current = None
                if (
                    not current
                    or not req.pass_
                    or req.pass_.exp <= time.time()
                    or not req.pass_.can_read([current["sphere"]])
                ):
                    await app.audit_release(req, released=0, denied=1)
                    raise Denied()
                await app.audit_release(req, released=1, denied=0)
                ref = await app.files.put(
                    f"in-{req.source}", content, content_type=meta["content_type"]
                )
                return ref.to_json()
    except OSError as exc:
        raise Internal() from exc


def _page(req: Request, rows: list[dict], limit: int) -> dict:
    records = []
    remaining = PAGE_BYTES
    for row in rows[:limit]:
        del row["seq"]
        if not row["deleted"]:
            del row["deleted"]
        row["at"] = _utc(row["at"])
        row["link"] = f"{LINK}{row['id']}/{row['version']}"
        try:
            remaining -= len(envelope.encode_body(row)) + 1
        except ValueError:
            remaining = -1
        if remaining < 0:
            if not records:
                raise BadRequest("Запись превышает допустимый размер ответа.")
            if req.method == "records.get":
                raise BadRequest("Ответ слишком большой. Запросите меньше записей.")
            break
        records.append(row)

    if req.method == "records.open":
        return {"record": records[0]}
    result = {"records": records}
    if req.method in PAGED:
        cursor = None
        if len(records) < len(rows) or req.method == "records.since":
            cursor = records[-1]["link"][len(LINK) :] if records else req.body.get("cursor", "0")
        result["cursor"] = cursor
    return result


def register_reads(app: Module, get_store: Callable[[], Store]) -> None:
    async def read(req: Request) -> dict[str, Any]:
        params = _parameters(req)
        store = get_store()
        async with await store.connect() as db:
            try:
                if "anchor_id" in params:
                    # Resolve the public pointer and read the page under the same rules.
                    await db.execute("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ")
                    anchor = await (await db.execute(ANCHOR, params)).fetchone()
                    if not anchor:
                        await app.audit_release(req, released=0, denied=1)
                        raise Denied()
                    params.update(anchor)
                rows = await (await db.execute(QUERIES[req.method], params)).fetchall()
            except (psycopg.DataError, UnicodeError) as exc:
                raise BadRequest() from exc

        if req.method in ("stats", "sources.list"):
            await app.audit_release(req, released=len(rows), denied=0)
            if req.method == "sources.list":
                return {"sources": rows}
            for row in rows:
                if row["last_at"]:
                    row["last_at"] = _utc(row["last_at"])
            return {"stats": rows}

        denied = 0
        if req.method not in ("records.search", "records.since"):
            if (
                req.method == "records.attachment"
                and rows
                and params["n"] >= len(rows[0]["attachments"])
            ):
                rows = []
            if not rows:
                await app.audit_release(req, released=0, denied=len(params.get("ids", [None])))
                raise Denied()
            if req.method == "records.get":
                denied = len(params["ids"]) - len(rows)

        if req.method == "records.attachment":
            return await _attachment(app, req, store, rows[0])

        result = _page(req, rows, params.get("limit", len(rows)))
        released = 1 if req.method == "records.open" else len(result["records"])
        await app.audit_release(req, released=released, denied=denied)
        return result

    for method in QUERIES:
        app.rpc("raw.v1", method, needs_pass=True)(read)

    @app.rpc("raw.v1", "sources.revisions", needs_pass=True)
    async def revisions(req: Request) -> dict[str, Any]:
        # Decision 131: a derived record is shown only while every source keeps its revision.
        if req.pass_ is None or req.pass_.kind != "service":
            raise Denied("sources.revisions needs a service pass")
        async with await get_store().connect() as db:
            rows = await (
                await db.execute(
                    SQL("""SELECT s.id, s.revision, CASE WHEN {} THEN s.sphere END AS sphere
                        FROM sources s WHERE s.id = ANY(%(ids)s::text[])
                        ORDER BY array_position(%(ids)s::text[], s.id)""").format(VISIBLE),
                    {"ids": req.body["ids"], "read": sorted(req.pass_.read)},
                )
            ).fetchall()
        sources = []
        for row in rows:
            item = {"id": row["id"], "revision": row["revision"], "mode": "closed"}
            if row["sphere"] is not None:
                item.update(mode="read", sphere=row["sphere"])
            sources.append(item)
        await app.audit_release(
            req, released=len(sources), denied=len(req.body["ids"]) - len(sources)
        )
        return {"sources": sources}

    @app.canary
    async def canary(pass_: Pass, foreign: list[str]) -> list[list[str]]:
        # A raw source has exactly one effective sphere or none.
        allowed = sorted(pass_.read)
        async with await get_store().connect() as db:
            cursor = await db.execute(
                SQL("""SELECT sphere FROM (
                    SELECT 'read' AS mode, unnest(%(probes)s::text[]) AS sphere
                ) s WHERE {}""").format(VISIBLE),
                {"read": allowed, "probes": [*allowed, *foreign, None]},
            )
            return [[row["sphere"]] for row in await cursor.fetchall()]
