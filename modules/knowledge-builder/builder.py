"""Build knowledge items from raw letters (decision 121).
# ruff: noqa: RUF001 -- item details are Russian and use Cyrillic letters.

The journal cursor of ``records.since`` lives in the builder's SQLite. Each version
is queued once: a replayed journal costs reads, not model calls. Letters of one
thread queued within a minute go to the model together; history goes through
background jobs with their own limit. A deletion removes the source without a
model call, and a relabel refreshes revisions without one.
"""

import asyncio
import contextlib
import logging
import time
from datetime import UTC, date, datetime, timedelta
from datetime import time as clock
from pathlib import Path

from alterme import BusError, Conflict, Denied, Module

import extract
from state import State

log = logging.getLogger(__name__)
PAGE = 100
POLL_S = 300
RETRY_S = 300
BLOCKED_S = 3600
BAD_OUTPUT_TRIES = 3
MAX_SOURCES = 50
THREAD_PAGES = 20
LINK = "alterme://raw/records/"


def thread_key(row):
    body = row.get("body") or {}
    return f"{row['source']}/{body.get('thread') or row['id']}"


def merge_sources(old, new):
    """One entry per record, the newest version last, at most MAX_SOURCES."""
    by_record = {s["record"]: s for s in old}
    for source in new:
        current = by_record.get(source["record"])
        if current is None or current["version"] <= source["version"]:
            by_record.pop(source["record"], None)
            by_record[source["record"]] = source
    return list(by_record.values())[-MAX_SOURCES:]


def _at(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


class Builder:
    def __init__(self, app, state, window):
        self.app = app
        self.state = state
        self.window = window
        self.lock = asyncio.Lock()
        self.wake = asyncio.Event()
        self.closing = False
        self.problem = None
        self.task = None

    def start(self):
        self.task = asyncio.create_task(self.run())

    async def close(self):
        self.closing = True
        self.wake.set()
        if self.task is not None:
            self.task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await self.task
        self.state.close()

    @property
    def config(self):
        return self.app.config or {}

    async def raw(self, method, body):
        service = await self.app.passes.service()
        return await self.app.call("raw.v1", method, body, pass_=service)

    async def knowledge(self, method, body):
        service = await self.app.passes.service()
        return await self.app.call("knowledge.v1", method, body, pass_=service)

    # -- main loop ---------------------------------------------------------------------

    async def run(self):
        last_poll = 0.0
        while not self.closing:
            self.wake.clear()
            try:
                await self.read_journal()
                while not self.closing:
                    thread, batch = self.state.due_thread()
                    if not batch:
                        break
                    await self.process(thread, batch)
                if time.monotonic() - last_poll >= POLL_S:
                    last_poll = time.monotonic()
                    for job in self.state.jobs():
                        await self.finish_job(job)
                if self.problem == "journal":
                    self.problem = None
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                log.warning("builder pass failed (%s)", type(exc).__name__)
                self.problem = "journal"
            delay = POLL_S
            due = self.state.next_due()
            if due is not None:
                delay = min(delay, max(0.05, due - time.time()))
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(self.wake.wait(), timeout=delay)

    async def read_journal(self):
        """Queue every new version. A revoked cursor record restarts from the beginning."""
        while not self.closing:
            cursor = self.state.cursor
            try:
                page = await self.raw(
                    "records.since",
                    {"cursor": cursor, "limit": PAGE, "kinds": ["message", "event"]},
                )
            except Denied:
                if cursor == "0":
                    raise
                log.info("journal cursor is no longer readable, reading from the start")
                self.state.restart_journal()
                continue
            records = page["records"]
            if not records:
                return
            border = datetime.now(UTC) - timedelta(hours=self.config.get("live_hours", 24))
            versions = [
                {
                    "record": r["id"],
                    "version": r["version"],
                    "thread": thread_key(r),
                    "deleted": bool(r.get("deleted")),
                    "history": _at(r["at"]) < border,
                }
                for r in records
            ]
            self.state.enqueue(versions, page["cursor"] or cursor, self.window)

    # -- one thread --------------------------------------------------------------------

    async def process(self, thread, batch):
        async with self.lock:
            for item in batch:
                if item["deleted"]:
                    await self.remove_record(item["record"])
            letters = [b for b in batch if not b["deleted"]]
            rows = []
            for item in letters:
                link = f"{LINK}{item['record']}/{item['version']}"
                try:
                    rows.append((await self.raw("records.open", {"link": link}))["record"])
                except Denied:
                    # Access was revoked after the journal read: nothing goes to a model.
                    continue
            for row in rows:
                if row.get("kind") == "event":
                    # A calendar event is already structured: no model call.
                    await self.place_event(thread, row)
            rows = [r for r in rows if r.get("kind") != "event"]
            if not rows:
                self.state.done(batch)
                return
            previous = await self.thread_context(rows)
            opens, refs = await self.open_items(thread)
            messages = extract.prompt(
                rows, previous, opens, self.config.get("context_chars", 12000)
            )
            spheres = {r["sphere"] for r in rows + previous}
            for item in opens.values():
                spheres.update(item["spheres"])
            sources = [
                {
                    "record": r["id"],
                    "version": r["version"],
                    "source": r["source"],
                    "revision": r["revision"],
                }
                for r in rows
            ]
            anchor = f"{rows[0]['id']}/{rows[0]['version']}"
            if all(b["history"] for b in letters):
                await self.submit(thread, anchor, batch, messages, spheres, refs, sources)
                return
            try:
                answer = await self.app.call(
                    "llm.v1",
                    "complete",
                    {"op": "knowledge.extract", "messages": messages},
                    spheres=sorted(spheres),
                )
            except Denied:
                # No route or no provider for these spheres yet: wait without losing letters.
                self.problem = "blocked"
                self.state.postpone(thread, BLOCKED_S)
                return
            except BusError as exc:
                log.info("model unavailable (%s), retrying later", exc.code)
                self.state.postpone(thread, RETRY_S)
                return
            if self.problem == "blocked":
                self.problem = None
            tries = max(b["tries"] for b in batch)
            if not await self.apply(thread, anchor, answer["content"], refs, sources):
                if tries + 1 < BAD_OUTPUT_TRIES:
                    self.state.postpone(thread, RETRY_S)
                    return
                self.state.fail(anchor, "bad_output")
            self.state.done(batch)

    async def submit(self, thread, anchor, batch, messages, spheres, refs, sources):
        try:
            reply = await self.app.call(
                "llm.v1",
                "submit",
                {"op": "knowledge.import", "messages": messages, "key": anchor},
                spheres=sorted(spheres),
            )
        except Denied:
            self.problem = "blocked"
            self.state.postpone(thread, BLOCKED_S)
            return
        except BusError as exc:
            log.info("job not accepted (%s), retrying later", exc.code)
            self.state.postpone(thread, RETRY_S)
            return
        self.state.wait_job(reply["job"], thread, anchor, batch, {"refs": refs, "sources": sources})

    async def finish_job(self, job_id):
        job = self.state.job(job_id)
        if job is None:
            return
        try:
            reply = await self.app.call(
                "llm.v1", "result", {"op": "knowledge.import", "job": job_id}
            )
        except Denied:
            self.state.fail(job["anchor"], "lost")
            self.state.forget_job(job_id)
            return
        if reply["status"] in ("queued", "running"):
            return
        async with self.lock:
            if reply["status"] == "done":
                saved = job["refs"]
                ok = await self.apply(
                    job["thread"],
                    job["anchor"],
                    reply["result"]["content"],
                    saved["refs"],
                    saved["sources"],
                )
                if not ok:
                    self.state.fail(job["anchor"], "bad_output")
            else:
                self.state.fail(job["anchor"], reply.get("reason", "failed"))
            self.state.forget_job(job_id)

    async def apply(self, thread, anchor, content, refs, sources):
        """Write the extracted items. False when the answer is off the format."""
        try:
            items = extract.parse(content, refs, self.app.timezone)
        except (ValueError, TypeError):
            log.info("model answer is off the format")
            return False
        for n, item in enumerate(items):
            key = refs[item["ref"]] if item["ref"] else f"{anchor}#{n}"
            old = self.state.item(key)
            body = {
                "key": key,
                "kind": item["kind"],
                "text": item["text"],
                "details": item["details"],
                "due": item["due"],
                "status": item["status"],
                "sources": merge_sources(old["sources"] if old else [], sources),
            }
            await self.upsert(body, thread)
        return True

    async def upsert(self, body, thread):
        for _ in range(2):
            try:
                reply = await self.knowledge("items.upsert", body)
            except Conflict as exc:
                if exc.code == "human_edit" and isinstance(exc.details, dict):
                    # A person's edit wins: keep the rest of the update.
                    locked = set(exc.details.get("fields", []))
                    body = {k: v for k, v in body.items() if k not in locked}
                    continue
                if exc.code == "stale_source":
                    # The relabel event will refresh the revisions.
                    log.info("source rule changed meanwhile, waiting for the relabel")
                    return
                raise
            old = self.state.item(body["key"])
            archived = body.get("status") == "archived" or bool(old and old["archived"])
            sources = body.get("sources", old["sources"] if old else [])
            self.state.save_item(body["key"], reply["id"], thread, sources, archived)
            return

    async def thread_context(self, rows):
        """Up to three letters of the thread that came before the new ones."""
        ids = {r["id"] for r in rows}
        earliest = min(r["at"] for r in rows)
        found, cursor = [], None
        for _ in range(THREAD_PAGES):
            body = {"id": rows[0]["id"], "limit": 100}
            if cursor:
                body["cursor"] = cursor
            try:
                page = await self.raw("records.thread", body)
            except Denied:
                break
            found += [r for r in page["records"] if r["id"] not in ids and r["at"] <= earliest]
            found = found[-extract.PREVIOUS :]
            cursor = page.get("cursor")
            if not cursor:
                break
        return found

    async def open_items(self, thread):
        stored = self.state.open_items(thread)
        if not stored:
            return {}, {}
        keys = {s["id"]: s["key"] for s in stored}
        try:
            items = (await self.knowledge("items.get", {"ids": list(keys)}))["items"]
        except Denied:
            return {}, {}
        opens, refs = {}, {}
        for item in items:
            if item["status"] != "open" or item.get("merged_into"):
                continue
            ref = f"i{len(opens) + 1}"
            opens[ref] = item
            refs[ref] = keys[item["id"]]
        return opens, refs

    # -- without a model ---------------------------------------------------------------

    def event_item(self, row):
        body = row["body"]
        if body["all_day"]:
            day = date.fromisoformat(body["start"])
            due = datetime.combine(day, clock(0), tzinfo=self.app.timezone).isoformat()
        else:
            due = body["start"]
        details = []
        if body.get("location"):
            details.append(f"Место: {body['location']}")
        if body.get("recurrence", {}).get("rrule"):
            details.append("Повторяется: " + "; ".join(body["recurrence"]["rrule"]))
        if body.get("recurrence_id"):
            details.append(f"Изменение повтора от {body['recurrence_id']}")
        if body.get("tz"):
            details.append(f"Часовой пояс: {body['tz']}")
        if body.get("text"):
            details.append(body["text"])
        return {
            "kind": "event",
            "text": extract.clip(body.get("title") or "Событие без названия", 2000),
            "details": extract.clip("\n".join(details), 20000),
            "due": due,
            "status": "archived" if body["status"] == "cancelled" else "open",
        }

    async def place_event(self, thread, row):
        key = f"event:{row['id']}"
        old = self.state.item(key)
        source = {
            "record": row["id"],
            "version": row["version"],
            "source": row["source"],
            "revision": row["revision"],
        }
        body = {
            "key": key,
            **self.event_item(row),
            "sources": merge_sources(old["sources"] if old else [], [source]),
        }
        await self.upsert(body, thread)

    async def remove_record(self, record):
        for key in self.state.keys_citing(record):
            item = self.state.item(key)
            sources = [s for s in item["sources"] if s["record"] != record]
            body = {"key": key, "sources": sources}
            if not sources:
                body["status"] = "archived"
            await self.upsert(body, item["thread"])

    async def relabel(self, source):
        async with self.lock:
            for key in self.state.keys_from_source(source):
                item = self.state.item(key)
                ids = [s["record"] for s in item["sources"]]
                try:
                    rows = (await self.raw("records.get", {"ids": ids}))["records"]
                except Denied:
                    # Still closed: the item stays hidden until the source opens again.
                    continue
                current = {r["id"]: r for r in rows}
                sources = [
                    {**s, "revision": current[s["record"]]["revision"]}
                    if s["record"] in current
                    else s
                    for s in item["sources"]
                ]
                if sources != item["sources"]:
                    await self.upsert({"key": key, "sources": sources}, item["thread"])


def create_app(*, data_dir: Path = Path("/data"), window: float = 60.0) -> Module:
    app = Module()
    builder = None

    @app.on_start
    async def start():
        nonlocal builder
        data_dir.mkdir(parents=True, exist_ok=True)
        builder = Builder(app, State(data_dir / "builder.sqlite"), window)
        builder.start()

    @app.on_stop
    async def stop():
        await builder.close()

    @app.on_config
    async def configure(config):
        builder.wake.set()

    @app.on_restored
    async def restored():
        # The volume came back with its own cursor and queue: continue from there.
        builder.wake.set()

    @app.event("raw.stored.v1")
    async def stored(event):
        builder.wake.set()

    @app.event("raw.relabeled.v1")
    async def relabeled(event):
        source = event.body.get("source_id") if isinstance(event.body, dict) else None
        if isinstance(source, str):
            await builder.relabel(source)

    @app.event("ai.job-done.v1")
    async def job_done(event):
        body = event.body if isinstance(event.body, dict) else {}
        if body.get("op") == "knowledge.import" and isinstance(body.get("job"), str):
            await builder.finish_job(body["job"])

    @app.check("builder")
    async def check():
        if builder.task is None or builder.task.done():
            return "failing", "Построитель остановлен"
        if builder.problem == "blocked":
            return "degraded", "Нет маршрута модели для этих сфер, письма ждут в очереди"
        if builder.problem == "journal":
            return "degraded", "Журнал сырья временно недоступен"
        return "ok"

    return app


if __name__ == "__main__":
    create_app().run()
