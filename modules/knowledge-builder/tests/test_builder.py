"""Acceptance of step 12 on llm-fake: calls, repeats, clarifications, deletions, restores."""

import shutil
import sqlite3
from contextlib import closing
from datetime import UTC, datetime

from conftest import until


async def test_thread_of_ten_letters_and_repeats_cost_one_call(stand):
    for n in range(10):
        text = "Задача: Сдать отчёт до 2026-12-20" if n == 0 else f"Письмо {n} без дел"
        await stand.mail.send(text)
    await stand.start_builder()
    await stand.settle(1, count=1)
    [item] = await stand.items()
    assert (item["kind"], item["text"], item["status"]) == ("task", "Сдать отчёт", "open")
    assert item["due"] == datetime(2026, 12, 20, 23, 59, tzinfo=UTC)
    assert len(item["sources"]) == 10
    prompt = stand.seen[0]["messages"][-1]["content"]
    assert prompt.count("Письмо") == 9

    # The journal is read again from the start: seen versions cost no model call.
    await stand.stop_builder()
    with closing(sqlite3.connect(stand.data / "builder.sqlite")) as db, db:
        db.execute("UPDATE position SET cursor = '0'")
    await stand.start_builder()
    await stand.mail.send("Письмо без дел", thread="t2")
    await stand.settle(2, count=1)


async def test_clarification_moves_the_due_date(stand):
    await stand.start_builder()
    await stand.mail.send("Задача: Купить билеты до 2026-12-20")
    await stand.settle(1, count=1)
    await stand.mail.send("Перенос: 2026-12-27")
    await stand.settle(2, count=1)
    [item] = await stand.items()
    assert item["text"] == "Купить билеты"
    assert item["due"] == datetime(2026, 12, 27, 23, 59, tzinfo=UTC)
    assert len(item["sources"]) == 2
    assert '"ref": "i1"' in stand.seen[1]["messages"][-1]["content"]


async def test_deletion_removes_the_source_without_a_model(stand):
    await stand.start_builder()
    await stand.mail.send("Задача: Позвонить Бобу до 2026-12-21", ext="a")
    await stand.settle(1, count=1)
    await stand.mail.delete("a")

    async def archived():
        [item] = await stand.items()
        return item["status"] == "archived" and item

    item = await until(archived)
    assert item["sources"] == []
    assert len(stand.seen) == 1


async def test_revoked_cursor_record_costs_no_model_call(stand):
    await stand.start_builder()
    await stand.mail.send("Задача: Отчёт по работе до 2026-12-22", key="work", sphere="work")
    await stand.mail.send("Задача: Забрать посылку до 2026-12-23", thread="home")
    await stand.settle(2, count=2)
    # The cursor stands on the home letter. Move its folder out of the builder's spheres.
    await stand.mail.relabel("inbox", "private")
    await stand.mail.send("Задача: Ещё отчёт до 2026-12-24", key="work", sphere="work", thread="w2")
    await stand.settle(3, count=3)


async def test_history_goes_through_a_background_job(stand, tmp_path):
    await stand.start_builder()
    await stand.mail.send("Задача: Старое дело до 2026-12-30", at="2026-01-05T10:00:00Z")
    await stand.settle(1, count=1)
    [item] = await stand.items()
    assert item["text"] == "Старое дело"
    with closing(sqlite3.connect(tmp_path / "router" / "usage.sqlite")) as db:
        buckets = {row[0] for row in db.execute("SELECT provider FROM attempts")}
    assert buckets == {"model-a#jobs"}


async def test_restore_continues_from_the_saved_position(stand, tmp_path):
    await stand.start_builder()
    await stand.mail.send("Задача: Первое до 2026-12-20", thread="a")
    await stand.settle(1, count=1)
    await stand.stop_builder()
    snapshot = tmp_path / "snapshot.sqlite"
    shutil.copy(stand.data / "builder.sqlite", snapshot)

    await stand.start_builder()
    await stand.mail.send("Задача: Второе до 2026-12-21", thread="b")
    await stand.settle(2, count=2)
    await stand.stop_builder()

    shutil.copy(snapshot, stand.data / "builder.sqlite")
    await stand.start_builder()
    # Only the letter after the snapshot is read again, and it updates the same item.
    await stand.settle(3, count=2)
    assert "Второе" in stand.seen[2]["messages"][-1]["content"]
    assert "Первое" not in stand.seen[2]["messages"][-1]["content"]


async def test_relabel_refreshes_revisions_without_a_model(stand):
    await stand.start_builder()
    await stand.mail.send("Задача: Записаться к врачу до 2026-12-25")
    await stand.settle(1, count=1)
    [before] = await stand.items()
    await stand.mail.relabel("inbox", "work")
    # Any stored letter makes raw flush its notifications, the relabel among them.
    await stand.mail.send("Письмо без дел", key="other", thread="x")

    async def moved():
        [item] = [i for i in await stand.items() if i["key"] == before["key"]]
        return item["spheres"] == ["work"] and item

    item = await until(moved)
    assert item["sources"][0]["revision"] == before["sources"][0]["revision"] + 1
    await stand.settle(2)


EVENT = {
    "uid": "standup@example.com",
    "title": "Планёрка",
    "text": "Обсудить релиз",
    "start": "2026-03-29T10:00:00+02:00",
    "end": "2026-03-29T10:30:00+02:00",
    "tz": "Europe/Berlin",
    "all_day": False,
    "location": "Переговорная",
    "recurrence": {"rrule": ["FREQ=WEEKLY;BYDAY=MO"]},
    "status": "confirmed",
}


async def test_calendar_events_go_to_knowledge_without_a_model(stand):
    await stand.start_builder()
    await stand.mail.event("standup", "v1", EVENT)
    await stand.mail.event(
        "vacation",
        "v1",
        {
            "uid": "vacation@example.com",
            "title": "Отпуск",
            "text": "",
            "start": "2026-12-28",
            "end": "2026-12-31",
            "all_day": True,
            "status": "confirmed",
        },
    )

    async def count(n):
        rows = await stand.items()
        return len(rows) == n and rows

    rows = await until(lambda: count(2))
    standup = next(r for r in rows if r["text"] == "Планёрка")
    assert standup["kind"] == "event" and standup["status"] == "open"
    assert standup["due"] == datetime(2026, 3, 29, 8, 0, tzinfo=UTC)
    vacation = next(r for r in rows if r["text"] == "Отпуск")
    assert vacation["due"] == datetime(2026, 12, 28, tzinfo=UTC)

    # Moved, then cancelled, then deleted: the same item follows every version.
    await stand.mail.event("standup", "v2", {**EVENT, "start": "2026-03-30T11:00:00+02:00"})

    async def moved():
        [row] = [r for r in await stand.items() if r["key"] == standup["key"]]
        return row["due"] == datetime(2026, 3, 30, 9, 0, tzinfo=UTC) and row

    assert len((await until(moved))["sources"]) == 1
    await stand.mail.event("standup", "v3", {**EVENT, "status": "cancelled"})

    async def status(value):
        [row] = [r for r in await stand.items() if r["key"] == standup["key"]]
        return row["status"] == value and row

    await until(lambda: status("archived"))
    await stand.mail.delete("vacation", key="calendar", kind="event")

    async def gone():
        [row] = [r for r in await stand.items() if r["key"] == vacation["key"]]
        return row["status"] == "archived" and row["sources"] == [] and row

    await until(gone)
    assert stand.seen == []
