"""Notebook storage: Postgres metadata and one volume file per attachment."""

from __future__ import annotations

import hashlib
import os
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from dataclasses import dataclass
from pathlib import Path
from tempfile import NamedTemporaryFile, TemporaryFile

from alterme import Conflict, FileCorrupted, ulid
from psycopg import AsyncConnection, sql

MAX_ATTACHMENT = 8 * 1024 * 1024


@dataclass(frozen=True)
class Attachment:
    size: int
    sha256: str
    content_type: str

    def verify(self, content: bytes) -> None:
        if len(content) != self.size or hashlib.sha256(content).hexdigest() != self.sha256:
            raise FileCorrupted("attachment does not match stored metadata")


@dataclass(frozen=True)
class Note:
    id: str
    text: str
    spheres: list[str]
    tags: list[str]
    attachment: Attachment | None = None


@dataclass(frozen=True)
class PendingEvent:
    event_id: str
    type: str
    note_id: str
    spheres: list[str]


class Notebook:
    def __init__(self, dsn: str, data_dir: Path, *, has_tags: bool) -> None:
        self.dsn = dsn
        self.attachments = data_dir / "attachments"
        self.has_tags = has_tags

    async def connect(self) -> AsyncConnection:
        return await AsyncConnection.connect(self.dsn, connect_timeout=3)

    async def migrate(self) -> None:
        self.attachments.mkdir(parents=True, exist_ok=True)
        async with await self.connect() as conn:
            await conn.execute("""
                CREATE TABLE IF NOT EXISTS note_writes (
                    source text NOT NULL,
                    request_id text NOT NULL,
                    PRIMARY KEY (source, request_id)
                )
                """)
            await conn.execute("""
                CREATE TABLE IF NOT EXISTS notes (
                    id text PRIMARY KEY,
                    body text NOT NULL,
                    spheres text[] NOT NULL,
                    attachment_size integer,
                    attachment_sha256 text,
                    attachment_type text
                )
                """)
            await conn.execute("""
                CREATE TABLE IF NOT EXISTS note_outbox (
                    position bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
                    event_id text NOT NULL UNIQUE,
                    event_type text NOT NULL,
                    note_id text NOT NULL,
                    spheres text[] NOT NULL
                )
                """)
            if self.has_tags:
                await conn.execute("""
                    ALTER TABLE notes ADD COLUMN IF NOT EXISTS tags text[] NOT NULL DEFAULT '{}'
                    """)

    @asynccontextmanager
    async def write(self, source: str, request_id: str) -> AsyncIterator[AsyncConnection]:
        async with await self.connect() as conn:
            cursor = await conn.execute(
                """
                INSERT INTO note_writes (source, request_id) VALUES (%s, %s)
                ON CONFLICT DO NOTHING
                """,
                (source, request_id),
            )
            if cursor.rowcount == 0:
                raise Conflict()
            yield conn

    async def enqueue_event(self, conn: AsyncConnection, event_type: str, note: Note) -> None:
        # Serialize enqueues through commit so a later position cannot become visible first.
        await conn.execute("LOCK TABLE note_outbox IN SHARE ROW EXCLUSIVE MODE")
        await conn.execute(
            """
            INSERT INTO note_outbox (event_id, event_type, note_id, spheres)
            VALUES (%s, %s, %s, %s)
            """,
            (ulid.new(), event_type, note.id, note.spheres),
        )

    async def next_event(self, conn: AsyncConnection) -> PendingEvent | None:
        cursor = await conn.execute("""
            SELECT event_id, event_type, note_id, spheres
            FROM note_outbox ORDER BY position LIMIT 1 FOR UPDATE
            """)
        row = await cursor.fetchone()
        return PendingEvent(*row) if row is not None else None

    async def remove_event(self, conn: AsyncConnection, event_id: str) -> None:
        await conn.execute("DELETE FROM note_outbox WHERE event_id = %s", (event_id,))

    async def create(self, conn: AsyncConnection, note: Note, content: bytes | None = None) -> None:
        attachment = note.attachment
        values = (
            note.id,
            note.text,
            note.spheres,
            attachment.size if attachment else None,
            attachment.sha256 if attachment else None,
            attachment.content_type if attachment else None,
        )
        if self.has_tags:
            await conn.execute(
                """
                INSERT INTO notes
                    (id, body, spheres, attachment_size, attachment_sha256, attachment_type, tags)
                VALUES (%s, %s, %s, %s, %s, %s, %s)
                """,
                (*values, note.tags),
            )
        else:
            await conn.execute(
                """
                INSERT INTO notes
                    (id, body, spheres, attachment_size, attachment_sha256, attachment_type)
                VALUES (%s, %s, %s, %s, %s, %s)
                """,
                values,
            )
        if attachment is not None and content is not None:
            self.write_attachment(note.id, content)

    async def get(self, note_id: str) -> Note | None:
        async with await self.connect() as conn:
            cursor = await conn.execute(
                sql.SQL("""
                    SELECT body, spheres, attachment_size, attachment_sha256, attachment_type, {}
                    FROM notes WHERE id = %s
                    """).format(sql.SQL("tags" if self.has_tags else "ARRAY[]::text[]")),
                (note_id,),
            )
            row = await cursor.fetchone()
        if row is None:
            return None
        body, spheres, size, digest, content_type, tags = row
        attachment = Attachment(size, digest, content_type) if size is not None else None
        return Note(note_id, body, spheres, tags, attachment)

    async def update(
        self, conn: AsyncConnection, note_id: str, text: str, tags: list[str] | None
    ) -> None:
        if self.has_tags and tags is not None:
            await conn.execute(
                "UPDATE notes SET body = %s, tags = %s WHERE id = %s",
                (text, tags, note_id),
            )
        else:
            await conn.execute(
                "UPDATE notes SET body = %s WHERE id = %s",
                (text, note_id),
            )

    def attachment_path(self, note_id: str) -> Path:
        if not ulid.PATTERN.fullmatch(note_id):
            raise ValueError("invalid note identifier")
        return self.attachments / note_id

    def write_attachment(self, note_id: str, content: bytes) -> None:
        path = self.attachment_path(note_id)
        temporary = None
        try:
            with NamedTemporaryFile(dir=self.attachments, delete=False) as stream:
                temporary = Path(stream.name)
                stream.write(content)
                stream.flush()
                os.fsync(stream.fileno())
            os.replace(temporary, path)
        finally:
            if temporary is not None:
                temporary.unlink(missing_ok=True)

    def read_attachment(self, note_id: str, attachment: Attachment) -> bytes:
        with self.attachment_path(note_id).open("rb") as stream:
            content = stream.read(MAX_ATTACHMENT + 1)
        if len(content) > MAX_ATTACHMENT:
            raise FileCorrupted("attachment is too large")
        attachment.verify(content)
        return content

    async def check_database(self) -> None:
        async with await self.connect() as conn:
            await conn.execute("SELECT id FROM notes LIMIT 0")

    def check_volume(self) -> bool:
        with TemporaryFile(dir=self.attachments) as stream:
            marker = b"alterme-demo"
            stream.write(marker)
            stream.seek(0)
            return stream.read() == marker
