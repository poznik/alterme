"""Postgres storage of knowledge: nodes, people, items, the edit log, offers and proposals."""

from __future__ import annotations

from datetime import UTC, datetime
from pathlib import Path
from typing import Any

from alterme import Internal, Module, ulid
from psycopg import AsyncConnection
from psycopg.rows import dict_row
from psycopg.types.json import Jsonb

# Fields a person may edit. Once a person edits one, producers never overwrite it.
EDITABLE = ("text", "details", "node", "people", "owner", "due", "status", "importance")
ITEM_FIELDS = ("kind", *EDITABLE)
NODE_EDITABLE = ("title", "aliases", "status", "start", "end")
OTHER_TITLE = "Другое"


def utc(value: datetime | None) -> str | None:
    if value is None:
        return None
    return value.astimezone(UTC).isoformat().replace("+00:00", "Z")


def parse_time(value: str | None) -> datetime | None:
    """The schemas check the syntax; a time without an offset is not accepted."""
    if value is None:
        return None
    parsed = datetime.fromisoformat(value)
    if parsed.tzinfo is None:
        raise ValueError("time without an offset")
    return parsed


def item_json(row: dict[str, Any]) -> dict[str, Any]:
    out = {
        "id": row["id"],
        "kind": row["kind"],
        "text": row["text"],
        "details": row["details"],
        "node": row["node"],
        "people": row["people"],
        "owner": row["owner"],
        "due": utc(row["due"]),
        "status": row["status"],
        "importance": row["importance"],
        "sources": row["sources"],
        "spheres": row["spheres"],
        "produced_by": row["produced_by"],
        "key": row["key"],
        "human_fields": row["human_fields"],
        "updated_at": utc(row["updated_at"]),
    }
    if row["merged_into"]:
        out["merged_into"] = row["merged_into"]
    return out


def node_json(row: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": row["id"],
        "parent": row["parent"],
        "kind": row["kind"],
        "title": row["title"],
        "aliases": row["aliases"],
        "sphere": row["sphere"],
        "status": row["status"],
        "start": utc(row["start_at"]),
        "end": utc(row["end_at"]),
        "human_fields": row["human_fields"],
    }


def jsonable(value: Any) -> Any:
    return utc(value) if isinstance(value, datetime) else value


def must(row: dict[str, Any] | None) -> dict[str, Any]:
    """A row the transaction has just written or locked; its absence is a bug."""
    if row is None:
        raise Internal()
    return row


async def one(conn: AsyncConnection, query: Any, params: Any = None) -> dict[str, Any] | None:
    return await (await conn.execute(query, params)).fetchone()


async def log_edit(
    conn: AsyncConnection,
    entity: str,
    entity_id: str,
    actor: tuple[str, str],
    field: str,
    before: Any,
    after: Any,
) -> None:
    await conn.execute(
        """INSERT INTO edits (entity, entity_id, actor_kind, actor, field, before, after)
           VALUES (%s, %s, %s, %s, %s, %s, %s)""",
        (
            entity,
            entity_id,
            actor[0],
            actor[1],
            field,
            Jsonb(jsonable(before)),
            Jsonb(jsonable(after)),
        ),
    )


async def notify(
    conn: AsyncConnection, event_type: str, body: dict[str, Any], spheres: list[str]
) -> None:
    """Events carry no content: a subscriber reads the object with its own pass."""
    await conn.execute(
        "INSERT INTO outbox (event_id, event_type, body, spheres) VALUES (%s, %s, %s, %s)",
        (ulid.new(), event_type, Jsonb(body), sorted(spheres)),
    )


async def ensure_sphere(conn: AsyncConnection, sphere: str) -> str:
    """The root of a sphere and its «Другое» node; returns the «Другое» id."""
    await conn.execute(
        """INSERT INTO nodes (id, kind, title, sphere) VALUES (%s, 'sphere', %s, %s)
           ON CONFLICT DO NOTHING""",
        (ulid.new(), sphere, sphere),
    )
    root = await one(conn, "SELECT id FROM nodes WHERE kind = 'sphere' AND sphere = %s", (sphere,))
    root = must(root)
    await conn.execute(
        """INSERT INTO nodes (id, parent, kind, title, sphere) VALUES (%s, %s, 'other', %s, %s)
           ON CONFLICT DO NOTHING""",
        (ulid.new(), root["id"], OTHER_TITLE, sphere),
    )
    other = await one(conn, "SELECT id FROM nodes WHERE kind = 'other' AND sphere = %s", (sphere,))
    other = must(other)
    return str(other["id"])


class Store:
    def __init__(self, dsn: str):
        self.dsn = dsn

    async def connect(self) -> AsyncConnection:
        return await AsyncConnection.connect(self.dsn, connect_timeout=3, row_factory=dict_row)

    async def migrate(self) -> None:
        async with await self.connect() as conn:
            await conn.execute(Path(__file__).with_name("schema.sql").read_text(encoding="utf-8"))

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
                    spheres=row["spheres"] or None,
                )
                await conn.execute("DELETE FROM outbox WHERE event_id = %s", (row["event_id"],))
            return rows.rowcount
