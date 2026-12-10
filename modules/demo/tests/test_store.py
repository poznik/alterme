import asyncio
import hashlib
from pathlib import Path
from unittest.mock import patch

import pytest
from alterme import Conflict, ulid

from store import Attachment, Note, Notebook


async def test_migration_preserves_notes_files_and_tags(demo_dsn: str, tmp_path: Path) -> None:
    old = Notebook(demo_dsn, tmp_path, has_tags=False)
    await old.migrate()
    content = b"example attachment"
    attachment = Attachment(len(content), hashlib.sha256(content).hexdigest(), "text/plain")
    original = Note(ulid.new(), "Первая заметка", ["family", "work"], [], attachment)
    original_request_id = ulid.new()
    async with old.write("example", original_request_id) as conn:
        await old.create(conn, original, content)

    new = Notebook(demo_dsn, tmp_path, has_tags=True)
    await new.migrate()
    migrated = await new.get(original.id)
    assert migrated == original
    assert new.read_attachment(original.id, attachment) == content

    with pytest.raises(Conflict):
        async with new.write("example", original_request_id) as conn:
            await new.update(conn, original.id, "Повтор", [])
    async with new.write("example", ulid.new()) as conn:
        await new.update(conn, original.id, "Новый текст", ["пример"])
    await new.migrate()
    assert await new.get(original.id) == Note(
        original.id, "Новый текст", original.spheres, ["пример"], attachment
    )
    assert new.read_attachment(original.id, attachment) == content


async def test_concurrent_replay_commits_one_note(demo_dsn: str, tmp_path: Path) -> None:
    notebook = Notebook(demo_dsn, tmp_path, has_tags=True)
    await notebook.migrate()
    request_id = ulid.new()
    first = Note(ulid.new(), "Первый текст", ["family"], [])
    second = Note(ulid.new(), "Второй текст", ["family"], [])

    async def create(note: Note) -> None:
        async with notebook.write("example", request_id) as conn:
            await notebook.create(conn, note)

    results = await asyncio.gather(create(first), create(second), return_exceptions=True)
    assert results.count(None) == 1
    assert sum(isinstance(result, Conflict) for result in results) == 1
    async with await notebook.connect() as conn:
        notes = await conn.execute("SELECT id FROM notes")
        writes = await conn.execute("SELECT source, request_id FROM note_writes")
        stored = await notes.fetchall()
        assert len(stored) == 1
        assert stored[0][0] in {first.id, second.id}
        assert await writes.fetchall() == [("example", request_id)]


async def test_failed_write_rolls_back_replay_claim(demo_dsn: str, tmp_path: Path) -> None:
    notebook = Notebook(demo_dsn, tmp_path, has_tags=True)
    await notebook.migrate()
    request_id = ulid.new()
    content = b"example attachment"
    attachment = Attachment(len(content), hashlib.sha256(content).hexdigest(), "text/plain")
    note = Note(ulid.new(), "Пример", ["family"], [], attachment)

    with patch.object(notebook, "write_attachment", side_effect=OSError), pytest.raises(OSError):
        async with notebook.write("example", request_id) as conn:
            await notebook.create(conn, note, content)

    assert await notebook.get(note.id) is None
    async with notebook.write("example", request_id) as conn:
        await notebook.create(conn, note, content)
    assert await notebook.get(note.id) == note
    assert notebook.read_attachment(note.id, attachment) == content


async def test_failed_transaction_leaves_no_event(demo_dsn: str, tmp_path: Path) -> None:
    notebook = Notebook(demo_dsn, tmp_path, has_tags=True)
    await notebook.migrate()
    request_id = ulid.new()
    note = Note(ulid.new(), "Пример", ["family"], [])
    with pytest.raises(RuntimeError, match="abort transaction"):
        async with notebook.write("example", request_id) as conn:
            await notebook.create(conn, note)
            await notebook.enqueue_event(conn, "demo.created.v1", note)
            raise RuntimeError("abort transaction")
    assert await notebook.get(note.id) is None
    async with await notebook.connect() as conn:
        assert await notebook.next_event(conn) is None
