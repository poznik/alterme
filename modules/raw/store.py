"""Postgres source rules, immutable message versions and transactional notifications."""

from __future__ import annotations

import asyncio
import hashlib
import os
from pathlib import Path
from tempfile import TemporaryDirectory

from alterme import (
    BadRequest,
    Conflict,
    Event,
    FileCorrupted,
    FileRef,
    Module,
    schemas,
    ulid,
)
from alterme.envelope import SPHERE_RE
from alterme.files import Files
from alterme.ingest import accepts_record, content_hash, version_key
from psycopg import AsyncConnection
from psycopg.rows import dict_row
from psycopg.types.json import Jsonb


async def _one(conn, query, params):
    return await (await conn.execute(query, params)).fetchone()


async def _account(conn, collector):
    # All mutations of a collector's tree take this lock first, including receipt writes.
    return await _one(
        conn,
        "SELECT * FROM sources WHERE collector = %s AND key = 'account' FOR UPDATE",
        (collector,),
    )


async def _notify(conn, name, body, sphere):
    await conn.execute(
        "INSERT INTO outbox (event_id, event_type, body, sphere) VALUES (%s, %s, %s, %s)",
        (ulid.new(), name, Jsonb(body), sphere),
    )


def _allowed(event, source):
    return source and accepts_record(
        event, mode=source["mode"], revision=source["revision"], sphere=source["sphere"]
    )


def _verified(path, ref, *, sync=False):
    try:
        with path.open("rb") as stream:
            if os.fstat(stream.fileno()).st_size != ref.size:
                return False
            if sync:
                os.fsync(stream.fileno())
            return hashlib.file_digest(stream, "sha256").hexdigest() == ref.sha256
    except FileNotFoundError:
        return False


def _install(staging, target):
    for path in staging.iterdir():
        path.replace(target / path.name)
    fd = os.open(target, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


class Store:
    def __init__(self, dsn: str, data_dir: Path):
        self.dsn = dsn
        self.data_dir = data_dir
        self.attachments = data_dir / "attachments"

    async def connect(self):
        return await AsyncConnection.connect(self.dsn, connect_timeout=3, row_factory=dict_row)

    async def migrate(self) -> None:
        self.attachments.mkdir(parents=True, exist_ok=True)
        async with await self.connect() as conn:
            await conn.execute(Path(__file__).with_name("schema.sql").read_text(encoding="utf-8"))

    async def check_source(self, collector: str, body: dict) -> dict:
        validator = schemas.find([], "raw", "v1", "sources.check.request")
        if not validator or not validator.is_valid(body):
            raise BadRequest()
        key, kind = body["key"], body["kind"]
        if (key == "account") != (kind == "account"):
            raise BadRequest()
        async with await self.connect() as conn:
            await conn.execute(
                """INSERT INTO sources (id, collector, key, kind)
                   VALUES (%s, %s, 'account', 'account') ON CONFLICT (collector, key) DO NOTHING""",
                (ulid.new(), collector),
            )
            root = await _account(conn, collector)
            source = root
            if key != "account":
                source = await _one(
                    conn,
                    "SELECT * FROM sources WHERE collector = %s AND key = %s",
                    (collector, key),
                )
            if not source:
                source = await _one(
                    conn,
                    """INSERT INTO sources (id, collector, key, kind, parent_id, mode, sphere)
                       VALUES (%s, %s, %s, %s, %s, %s, %s)
                       RETURNING *""",
                    (
                        ulid.new(),
                        collector,
                        key,
                        kind,
                        root["id"],
                        root["mode"],
                        root["sphere"],
                    ),
                )
            if source["kind"] != kind:
                raise BadRequest()
            if "title" in body and source["title"] != body["title"]:
                await conn.execute(
                    "UPDATE sources SET title = %s WHERE id = %s",
                    (body["title"], source["id"]),
                )
            rule = {
                "mode": source["mode"],
                "revision": source["revision"],
                "ttl_seconds": 30,
            }
            if source["mode"] == "read":
                rule["sphere"] = source["sphere"]
            return rule

    async def list_sources(self) -> list[dict]:
        async with await self.connect() as conn:
            rows = await conn.execute("""
                WITH counts AS (
                    SELECT source_id, count(DISTINCT id) AS n FROM records GROUP BY source_id
                ), affected AS (
                    SELECT source_id, n FROM counts
                    UNION ALL
                    SELECT parent_id, n FROM sources JOIN counts ON id = source_id
                    WHERE NOT explicit AND parent_id IS NOT NULL
                )
                SELECT s.*, p.mode AS parent_mode, p.revision AS parent_revision,
                       coalesce(sum(a.n), 0)::bigint AS affected
                FROM sources s LEFT JOIN sources p ON p.id = s.parent_id
                LEFT JOIN affected a ON a.source_id = s.id
                GROUP BY s.id, p.id ORDER BY s.collector, s.parent_id NULLS FIRST, s.key
            """)
            return await rows.fetchall()

    async def set_rule(
        self,
        source_id: str,
        revision: int,
        mode: str,
        sphere: str | None,
        *,
        confirm_count: int | None = None,
        parent_revision: int | None = None,
    ) -> None:
        if mode == "read":
            if not sphere or not SPHERE_RE.fullmatch(sphere):
                raise BadRequest()
        elif mode not in ("skip", "inherit") or sphere is not None:
            raise BadRequest()
        async with await self.connect() as conn:
            row = await _one(conn, "SELECT collector FROM sources WHERE id = %s", (source_id,))
            if not row:
                raise Conflict()
            root = await _account(conn, row["collector"])
            source = await _one(conn, "SELECT * FROM sources WHERE id = %s", (source_id,))
            if source["revision"] != revision:
                raise Conflict()
            explicit = mode != "inherit"
            if not explicit:
                if not source["parent_id"]:
                    raise BadRequest()
                # An explicit child keeps its own revision when its parent changes.
                if parent_revision != root["revision"]:
                    raise Conflict()
                mode, sphere = root["mode"], root["sphere"]
            if mode == "skip":
                count = await _one(
                    conn,
                    """SELECT count(DISTINCT r.id) AS n FROM records r
                       JOIN sources s ON s.id = r.source_id
                       WHERE s.id = %s OR (s.parent_id = %s AND NOT s.explicit)""",
                    (source_id, source_id),
                )
                if type(confirm_count) is not int or count["n"] != confirm_count:
                    raise Conflict()
            if (source["explicit"], source["mode"], source["sphere"]) == (
                explicit,
                mode,
                sphere,
            ):
                return
            rows = await conn.execute(
                """UPDATE sources SET mode = %s, sphere = %s, revision = revision + 1,
                          explicit = (id = %s AND %s)
                   WHERE id = %s OR (parent_id = %s AND NOT explicit)
                   RETURNING id AS source_id, revision""",
                (mode, sphere, source_id, explicit, source_id, source_id),
            )
            async for row in rows:
                await _notify(conn, "raw.relabeled.v1", row, None)

    async def get_receipt(self, collector: str, event_id: str) -> dict:
        async with await self.connect() as conn:
            row = await _one(
                conn,
                "SELECT result FROM receipts WHERE collector = %s AND event_id = %s",
                (collector, event_id),
            )
            return row["result"] if row else {"status": "pending"}

    async def ingest(self, event: Event, files: Files) -> None:
        if not schemas.valid_record(event.body):
            raise BadRequest()
        collector, key, external_id, external_version = version_key(event)
        digest = content_hash(event)
        refs = [FileRef.from_json(item) for item in event.body["attachments"]]
        with TemporaryDirectory(dir=self.attachments) as folder:
            staging = Path(folder)
            missing = []
            if refs:
                async with await self.connect() as conn:
                    if await _one(
                        conn,
                        "SELECT 1 FROM receipts WHERE collector = %s AND event_id = %s",
                        (collector, event.id),
                    ):
                        return
                    source = await _one(
                        conn,
                        """SELECT s.*, r.content_hash FROM sources s LEFT JOIN records r
                           ON r.source_id = s.id AND r.external_id = %s AND r.external_version = %s
                           WHERE s.collector = %s AND s.key = %s""",
                        (external_id, external_version, collector, key),
                    )
                if _allowed(event, source) and source["content_hash"] in (None, digest):
                    for i, ref in enumerate(refs):
                        # Only reuse bytes for an identical version owned by this sender.
                        if source["content_hash"] and await asyncio.to_thread(
                            _verified, self.attachments / ref.sha256, ref
                        ):
                            continue
                        path = staging / ref.sha256
                        try:
                            await files.save(ref, path)
                        except (FileNotFoundError, FileCorrupted, PermissionError):
                            missing.append(i)
                            continue
                        if not await asyncio.to_thread(_verified, path, ref, sync=True):
                            missing.append(i)
                else:
                    missing = list(range(len(refs)))

            async with await self.connect() as conn:
                await _account(conn, collector)
                attempt = await _one(
                    conn,
                    """INSERT INTO receipts (collector, event_id, result) VALUES (%s, %s, '{}')
                       ON CONFLICT DO NOTHING RETURNING event_id""",
                    (collector, event.id),
                )
                if not attempt:
                    return
                source = await _one(
                    conn,
                    "SELECT * FROM sources WHERE collector = %s AND key = %s FOR UPDATE",
                    (collector, key),
                )
                result = {"status": "stale"}
                if _allowed(event, source):
                    result = await self._write(conn, source, event, refs, digest, staging, missing)
                await conn.execute(
                    "UPDATE receipts SET result = %s WHERE collector = %s AND event_id = %s",
                    (Jsonb(result), collector, event.id),
                )

    async def _write(self, conn, source, event, refs, digest, staging, missing):
        body = event.body
        key = (source["id"], body["external_id"], body["external_version"])
        existing = await _one(
            conn,
            """SELECT content_hash FROM records
               WHERE source_id = %s AND external_id = %s AND external_version = %s""",
            key,
        )
        if existing and existing["content_hash"] != digest:
            return {"status": "conflict"}
        if not existing:
            previous = await _one(
                conn,
                """SELECT id, version, deleted FROM records
                   WHERE source_id = %s AND external_id = %s
                   ORDER BY version DESC LIMIT 1""",
                key[:2],
            )
            # A restored snapshot may receive a tombstone before the original.
            if previous and previous["deleted"] and not body.get("deleted"):
                return {"status": "conflict"}
        if missing:
            return {"status": "missing", "missing": missing}
        if refs:
            await asyncio.to_thread(_install, staging, self.attachments)
        if not existing:
            record_id = previous["id"] if previous else ulid.new()
            version = previous["version"] + 1 if previous else 1
            metadata = [
                {"sha256": r.sha256, "size": r.size, "content_type": r.content_type} for r in refs
            ]
            # Keep sequence allocation in commit order across collectors for records.since.
            await conn.execute("LOCK TABLE records IN SHARE ROW EXCLUSIVE MODE")
            await conn.execute(
                """INSERT INTO records (source_id, external_id, external_version, id, version,
                       at, body, attachments, content_hash, revision, sphere, deleted, kind)
                   VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)""",
                (
                    *key,
                    record_id,
                    version,
                    body["at"],
                    Jsonb(body["body"]),
                    Jsonb(metadata),
                    digest,
                    source["revision"],
                    source["sphere"],
                    body.get("deleted", False),
                    body["kind"],
                ),
            )
            await _notify(
                conn,
                "raw.stored.v1",
                {"id": record_id, "version": version, "source_id": source["id"]},
                source["sphere"],
            )
        return {"status": "stored"}

    async def flush_outbox(self, app: Module) -> int:
        async with await self.connect() as conn:
            rows = await conn.execute(
                "SELECT * FROM outbox ORDER BY event_id LIMIT 32 FOR UPDATE SKIP LOCKED"
            )
            async for row in rows:
                await app.publish(
                    row["event_type"],
                    row["body"],
                    event_id=row["event_id"],
                    spheres=[row["sphere"]] if row["sphere"] else None,
                )
                await conn.execute("DELETE FROM outbox WHERE event_id = %s", (row["event_id"],))
            return rows.rowcount
