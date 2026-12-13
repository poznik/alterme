"""Follow calendars by sync token and confirm every event version with a raw receipt.

The token of a calendar moves only after every change it covers is stored in raw.
A lost receipt is checked again by its attempt; a resend of the same version gives
raw nothing new to store.
"""

import asyncio
import sqlite3
from datetime import UTC, datetime
from urllib.parse import quote

from alterme import Module, ulid
from alterme.ingest import Message, check_source, get_receipt, publish_message

import ics
from caldav_client import TokenInvalid


class Sync:
    def __init__(self, app: Module, path, *, identity: str):
        self.app = app
        self.db = sqlite3.connect(path)
        self.db.executescript("""
            CREATE TABLE IF NOT EXISTS account (identity TEXT NOT NULL);
            CREATE TABLE IF NOT EXISTS restores (id TEXT PRIMARY KEY);
            CREATE TABLE IF NOT EXISTS calendars (path TEXT PRIMARY KEY, token TEXT NOT NULL);
            CREATE TABLE IF NOT EXISTS components (
                external_id TEXT PRIMARY KEY, calendar TEXT NOT NULL, resource TEXT NOT NULL,
                version TEXT NOT NULL
            );
            CREATE INDEX IF NOT EXISTS by_resource ON components(calendar, resource);
            CREATE TABLE IF NOT EXISTS attempts (
                external_id TEXT NOT NULL, version TEXT NOT NULL, event TEXT UNIQUE NOT NULL,
                status TEXT NOT NULL, calendar TEXT NOT NULL, resource TEXT NOT NULL,
                deleted_at TEXT, PRIMARY KEY (external_id, version)
            );
        """)
        with self.db:
            row = self.db.execute("SELECT identity FROM account").fetchone()
            if not row:
                self.db.execute("INSERT INTO account VALUES (?)", (identity,))
        if row and row[0] != identity:
            self.close()
            raise ValueError("account changed")

    def close(self):
        self.db.close()

    def request_restore(self, restore_id):
        """Read every calendar from the start: raw keeps what it already has."""
        with self.db:
            if self.db.execute("INSERT OR IGNORE INTO restores VALUES (?)", (restore_id,)).rowcount:
                self.db.execute("UPDATE calendars SET token = ''")

    def external_id(self, calendar, uid, recurrence_id):
        parts = ["caldav", self.app.instance.name, quote(calendar, safe=""), quote(uid, safe="")]
        if recurrence_id:
            parts.append(quote(recurrence_id, safe=""))
        return ":".join(parts)

    async def poll(self, client):
        """Problems to show in health; empty when every calendar is in step."""
        await check_source(self.app, "account", "account")
        problems = []
        for path, title in await client.calendars():
            rule = await check_source(self.app, f"calendar:{path}", "calendar", title=title)
            if rule.mode != "read":
                continue
            try:
                left = await self._calendar(client, path)
            except PermissionError:
                continue
            problems.extend(f"{title} · {issue}" for issue in left)
        return problems

    async def _calendar(self, client, path):
        row = self.db.execute("SELECT token FROM calendars WHERE path = ?", (path,)).fetchone()
        token = row[0] if row else ""
        try:
            new_token, changed, removed = await client.changes(path, token)
        except TokenInvalid:
            token = ""
            new_token, changed, removed = await client.changes(path, "")
        if not token:
            # A full listing: what we stored and the server no longer lists is gone.
            known = {
                r[0]
                for r in self.db.execute(
                    "SELECT DISTINCT resource FROM components WHERE calendar = ?", (path,)
                )
            }
            removed |= known - set(changed)

        await self._settle(path)
        problems = []
        bodies = await client.fetch(path, changed) if changed else {}
        for resource in sorted(set(changed) | removed):
            current = {}
            if resource in bodies:
                try:
                    for uid, recurrence_id, at, body in ics.events(
                        bodies[resource], self.app.timezone
                    ):
                        external_id = self.external_id(path, uid, recurrence_id)
                        current[external_id] = (at, body)
                except (ValueError, KeyError, TypeError):
                    problems.append(f"{resource} — неподдерживаемый формат события")
                    continue
            elif resource in changed:
                # Listed as changed but not returned: try again next time.
                problems.append(f"{resource} — сервер не отдал событие")
                continue
            stored = dict(
                self.db.execute(
                    """SELECT external_id, version FROM components
                       WHERE calendar = ? AND resource = ?""",
                    (path, resource),
                ).fetchall()
            )
            for external_id, (at, body) in sorted(current.items()):
                version = ics.version(at, body)
                if stored.get(external_id) == version:
                    continue
                await self._send(path, resource, external_id, version, at, body)
            for external_id in sorted(set(stored) - set(current)):
                await self._send(path, resource, external_id, "deleted", None, None)

        # Any attempt without a stored receipt keeps the token: the next poll lists it again.
        for resource, status in self.db.execute(
            "SELECT resource, status FROM attempts WHERE calendar = ? AND status != 'stored'",
            (path,),
        ).fetchall():
            problems.append(_problem(resource, status))
        if not problems:
            with self.db:
                self.db.execute(
                    "INSERT OR REPLACE INTO calendars VALUES (?, ?)", (path, new_token or "")
                )
        return problems

    async def _settle(self, path):
        """Ask again for receipts a previous run did not get."""
        for (event,) in self.db.execute(
            "SELECT event FROM attempts WHERE calendar = ? AND status = 'pending'", (path,)
        ).fetchall():
            await self._receipt(event)

    async def _receipt(self, event, *, wait=False):
        status = (await get_receipt(self.app, event)).status
        if wait:
            for _ in range(20):
                if status != "pending":
                    break
                await asyncio.sleep(0.1)
                status = (await get_receipt(self.app, event)).status
        if status == "pending":
            return status
        with self.db:
            self.db.execute("UPDATE attempts SET status = ? WHERE event = ?", (status, event))
            if status == "stored":
                row = self.db.execute(
                    """SELECT external_id, version, calendar, resource FROM attempts
                       WHERE event = ?""",
                    (event,),
                ).fetchone()
                external_id, version, calendar, resource = row
                # Older attempts of this event are settled by the newer stored version.
                self.db.execute(
                    "DELETE FROM attempts WHERE external_id = ? AND event != ?",
                    (external_id, event),
                )
                if version == "deleted":
                    self.db.execute("DELETE FROM components WHERE external_id = ?", (external_id,))
                else:
                    self.db.execute(
                        "INSERT OR REPLACE INTO components VALUES (?, ?, ?, ?)",
                        (external_id, calendar, resource, version),
                    )
        return status

    async def _send(self, path, resource, external_id, version, at, body):
        rule = await check_source(self.app, f"calendar:{path}", "calendar")
        rule.require_read(self.app)
        previous = self.db.execute(
            "SELECT event, status, deleted_at FROM attempts WHERE external_id = ? AND version = ?",
            (external_id, version),
        ).fetchone()
        if previous and previous[1] == "stored":
            return await self._receipt(previous[0])
        if version == "deleted":
            # Keep the first time a deletion was seen, so a resend is the same version.
            at = (previous and previous[2]) or datetime.now(UTC).replace(
                microsecond=0
            ).isoformat().replace("+00:00", "Z")
            message = Message(at, {"text": ""}, deleted=True, kind="event")
        else:
            message = Message(at, body, kind="event")

        async def load():
            return message

        event = ulid.new()
        with self.db:
            self.db.execute(
                """INSERT OR REPLACE INTO attempts
                   VALUES (?, ?, ?, 'pending', ?, ?, ?)""",
                (external_id, version, event, path, resource, at if version == "deleted" else None),
            )
        await publish_message(
            self.app,
            rule,
            event_id=event,
            external_id=external_id,
            external_version=version,
            load=load,
        )
        return await self._receipt(event, wait=True)


def _problem(what, status):
    if status == "conflict":
        return f"{what} — конфликт версий"
    if status == "stale":
        return f"{what} — правило источника изменилось, повтор при следующей проверке"
    return f"{what} — нет подтверждения ({status})"
