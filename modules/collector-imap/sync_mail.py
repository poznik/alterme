"""Reconcile complete IMAP snapshots with durable raw receipts."""

import asyncio
import sqlite3
from datetime import UTC, datetime
from itertools import groupby
from operator import itemgetter
from pathlib import Path
from time import monotonic
from urllib.parse import quote

from alterme import Module, envelope, ulid
from alterme.ingest import Message, check_source, get_receipt, publish_message

from mailbox_client import Mailbox, TooLarge


class Sync:
    def __init__(self, app: Module, path: Path, *, bucket: str, identity: str):
        self.app = app
        self.bucket = bucket
        self._verified: dict[str, tuple[int, tuple[int, int, int], float]] = {}
        self.db = sqlite3.connect(path)
        self.db.executescript("""
            CREATE TABLE IF NOT EXISTS mailbox (identity TEXT NOT NULL);
            CREATE TABLE IF NOT EXISTS restores (id TEXT PRIMARY KEY);
            CREATE TABLE IF NOT EXISTS attempts (
                folder TEXT, epoch INTEGER, uid INTEGER, version TEXT,
                event TEXT UNIQUE, status TEXT, deleted_at TEXT,
                PRIMARY KEY (folder, epoch, uid, version)
            );
            CREATE INDEX IF NOT EXISTS unresolved ON attempts(folder) WHERE status!='stored';
        """)
        with self.db:
            row = self.db.execute("SELECT identity FROM mailbox").fetchone()
            if not row:
                self.db.execute("INSERT INTO mailbox VALUES (?)", (identity,))
        if row and row[0] != identity:
            self.close()
            raise ValueError("Отпечаток ящика изменился")

    def close(self) -> None:
        self.db.close()

    def request_restore(self, restore_id: str) -> None:
        with self.db:
            if self.db.execute("INSERT OR IGNORE INTO restores VALUES (?)", (restore_id,)).rowcount:
                self._verified = {}
                self.db.execute("UPDATE attempts SET status='pending' WHERE status='stored'")

    async def _receipt(self, event: str, *, wait: bool = False) -> str:
        status = (await get_receipt(self.app, event)).status
        if wait:
            for _ in range(10):
                if status != "pending":
                    break
                await asyncio.sleep(0.1)
                status = (await get_receipt(self.app, event)).status
        if status != "pending":
            with self.db:
                self.db.execute("UPDATE attempts SET status=? WHERE event=?", (status, event))
        return status

    async def poll(self, mailbox: Mailbox) -> list[str]:
        # Carry forward only successful, still authorized folders. A failed
        # poll or a restore during the scan must invalidate cached results.
        previous, self._verified = self._verified, {}
        current = self._verified
        verified = {}
        await check_source(self.app, "account", "account")
        # A previous attempt may have succeeded even if its folder no longer exists.
        absent = set()
        for folder, event, status in self.db.execute(
            "SELECT folder, event, status FROM attempts WHERE status!='stored'"
        ).fetchall():
            if status != "pending" or await self._receipt(event) != "stored":
                absent.add(folder)

        folders = await asyncio.to_thread(mailbox.folders)
        problems = []
        for folder in folders:
            absent.discard(folder)
            rule = await check_source(self.app, f"folder:{folder}", "folder", title=folder)
            if rule.mode != "read":
                continue
            rule.require_read(self.app)
            stamp = await asyncio.to_thread(mailbox.status, folder)
            cached = previous.get(folder)
            if cached and cached[:2] == (rule.revision, stamp) and monotonic() < cached[2]:
                verified[folder] = cached
                continue
            epoch, uids = await asyncio.to_thread(mailbox.select, folder)
            issues = await self._folder(mailbox, folder, epoch, set(uids))
            if issues is None:
                continue
            if not issues and stamp and stamp[0] == epoch and stamp[2] == len(uids):
                verified[folder] = (rule.revision, stamp, monotonic() + 600)
            problems.extend(f"{folder} · {issue}" for issue in issues)

        for folder in absent:
            rows = self.db.execute(
                "SELECT uid, status FROM attempts WHERE folder=? AND status!='stored'", (folder,)
            )
            problems.extend(f"{folder} · {_problem(uid, status)}" for uid, status in rows)
        if self._verified is current:
            self._verified = verified
        return problems

    async def _folder(
        self, mailbox: Mailbox, folder: str, epoch: int, live: set[int]
    ) -> list[str] | None:
        problems = [
            _problem(uid, status)
            for uid, status in self.db.execute(
                "SELECT uid, status FROM attempts WHERE folder=? AND epoch!=? AND status!='stored'",
                (folder, epoch),
            )
        ]
        # Retain only work to do. A second dictionary of the entire archive
        # would compete with MIME parsing for the container's memory.
        rows = self.db.execute(
            """SELECT uid, version, status, deleted_at FROM attempts
               WHERE folder=? AND epoch=? ORDER BY uid, version""",
            (folder, epoch),
        )
        work = []
        for uid, attempts in groupby(rows, key=itemgetter(0)):
            known = {version: (status, at) for _, version, status, at in attempts}
            deleted = uid not in live
            live.discard(uid)
            original = known.get("1")
            if deleted and (not original or original[0] != "stored"):
                problems.append(_problem(uid, original[0] if original else "pending"))
                continue
            version = "deleted" if deleted else "1"
            status, at = known.get(version, (None, None))
            if status == "stored":
                continue
            if status == "conflict":
                problems.append(_problem(uid, status))
                continue
            work.append((uid, version, at))
        work.extend((uid, "1", None) for uid in live)
        work.sort()
        for uid, version, at in work:
            try:
                status = await self._send(mailbox, folder, epoch, uid, version, at)
            except PermissionError:
                return problems or None
            except TooLarge:
                problems.append(f"UID {uid} — превышен размер письма")
            except ValueError:
                problems.append(f"UID {uid} — неподдерживаемый размер или формат сообщения")
            except FileNotFoundError:
                problems.append(_problem(uid, "missing"))
            else:
                if status != "stored":
                    problems.append(_problem(uid, status, available=True))
        return problems

    async def _send(
        self, mailbox: Mailbox, folder: str, epoch: int, uid: int, version: str, at: str | None
    ) -> str:
        rule = await check_source(self.app, f"folder:{folder}", "folder")
        rule.require_read(self.app)
        if version == "deleted":
            at = at or datetime.now(UTC).isoformat().replace("+00:00", "Z")
            message = Message(at, {"text": ""}, deleted=True)
        else:
            mail = await asyncio.to_thread(
                mailbox.fetch, uid, before_body=lambda: rule.require_read(self.app)
            )
            # Reject an oversized body before uploading files. The SDK checks the full event.
            envelope.encode_body(mail.body)
            files = []
            for content_type, data in mail.attachments:
                rule.require_read(self.app)
                files.append(await self.app.files.put(self.bucket, data, content_type=content_type))
            message = Message(mail.at, mail.body, tuple(files))
            fresh = await check_source(self.app, rule.key, "folder")
            fresh.require_read(self.app)
            if fresh.revision != rule.revision:
                raise PermissionError
            rule = fresh

        async def load() -> Message:
            return message

        event = ulid.new()
        with self.db:
            self.db.execute(
                "INSERT OR REPLACE INTO attempts VALUES (?, ?, ?, ?, ?, 'pending', ?)",
                (folder, epoch, uid, version, event, at),
            )
        await publish_message(
            self.app,
            rule,
            event_id=event,
            external_id=f"imap:{self.app.instance.name}:{quote(folder, safe='')}:{epoch}:{uid}",
            external_version=version,
            load=load,
        )
        return await self._receipt(event, wait=True)


def _problem(uid: int, status: str, *, available: bool = False) -> str:
    if status == "conflict":
        return f"UID {uid} — конфликт версий"
    if not available:
        return f"UID {uid} — возможна потеря письма, оригинал недоступен"
    return f"UID {uid} — нет подтверждения ({status})"
