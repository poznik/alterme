"""Queue, prompt and answer rules without the bus."""

from zoneinfo import ZoneInfo

import pytest

import extract
from builder import merge_sources
from state import State

ZONE = ZoneInfo("Europe/Berlin")


def version(record, n=1, thread="s/t", deleted=False, history=False):
    return {
        "record": record,
        "version": n,
        "thread": thread,
        "deleted": deleted,
        "history": history,
    }


def test_queue_batches_a_thread_and_keeps_the_newest_version(tmp_path):
    state = State(tmp_path / "b.sqlite")
    assert state.enqueue([version("a"), version("b")], "b/1", 60, now=100) == 2
    assert (
        state.enqueue(
            [version("a"), version("a", 2), version("c", thread="s/u")], "c/1", 60, now=130
        )
        == 2
    )
    assert state.cursor == "c/1"
    assert state.due_thread(now=159) == (None, [])
    thread, batch = state.due_thread(now=160)
    assert thread == "s/t"
    assert [(b["record"], b["version"]) for b in batch] == [("a", 2), ("b", 1)]
    state.done(batch)
    assert state.due_thread(now=200)[0] == "s/u"
    state.restart_journal()
    assert state.enqueue([version("a", 2)], "a/2", 60) == 0
    state.close()


def test_postponed_thread_waits(tmp_path):
    state = State(tmp_path / "b.sqlite")
    state.enqueue([version("a")], "a/1", 0, now=100)
    state.postpone("s/t", 300, now=100)
    assert state.due_thread(now=399) == (None, [])
    assert state.due_thread(now=400)[1][0]["tries"] == 1


def test_items_remember_their_sources(tmp_path):
    state = State(tmp_path / "b.sqlite")
    sources = [{"record": "r1", "version": 1, "source": "s1", "revision": 1}]
    state.save_item("k", "id1", "s1/t", sources)
    assert state.keys_citing("r1") == ["k"] == state.keys_from_source("s1")
    state.save_item("k", "id1", "s1/t", [], archived=True)
    assert state.keys_citing("r1") == []
    assert state.open_items("s1/t") == []


def test_merge_keeps_one_entry_per_record():
    old = [{"record": "a", "version": 1}, {"record": "b", "version": 1}]
    new = [{"record": "a", "version": 2}, {"record": "c", "version": 1}]
    assert merge_sources(old, new) == [
        {"record": "b", "version": 1},
        {"record": "a", "version": 2},
        {"record": "c", "version": 1},
    ]
    assert len(merge_sources([], [{"record": str(n), "version": 1} for n in range(60)])) == 50


def letter(text, at="2026-12-10T10:00:00Z"):
    return {"at": at, "body": {"text": text, "subject": "Тема", "author": {"name": "Боб"}}}


def test_prompt_stays_within_the_limit():
    opens = {"i1": {"kind": "task", "text": "т" * 500, "due": None, "spheres": ["family"]}}
    previous = [letter("п" * 5000) for _ in range(5)]
    messages = extract.prompt([letter("н" * 50000)], previous, opens, 12000)
    assert sum(len(m["content"]) for m in messages) <= 12000 + 500
    assert '"ref": "i1"' in messages[1]["content"]


def test_parse_reads_dates_in_the_installation_zone():
    item = '{"ref": "i1", "kind": "task", "text": "Билеты", "due": "2026-12-20"}'
    content = '```json\n{"items": [' + item + "]}\n```"
    [item] = extract.parse(content, {"i1": "key"}, ZONE)
    assert item["due"] == "2026-12-20T23:59:00+01:00"
    assert item["status"] == "open"


@pytest.mark.parametrize(
    "content",
    [
        "не JSON",
        "[]",
        '{"items": [{"kind": "task"}]}',
        '{"items": [{"kind": "spam", "text": "x"}]}',
        '{"items": [{"ref": "i9", "kind": "task", "text": "x"}]}',
        '{"items": [{"kind": "task", "text": "x", "due": "завтра"}]}',
        '{"items": [{"kind": "task", "text": "x", "status": "maybe"}]}',
    ],
)
def test_parse_rejects_answers_off_the_format(content):
    with pytest.raises((ValueError, TypeError)):
        extract.parse(content, {"i1": "key"}, ZONE)
