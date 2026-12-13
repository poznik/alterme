"""The builder's own state on its volume: journal position, queue and produced items.

Texts are never stored here. The queue keeps only record ids, versions and threads;
the builder reads the letter again, under its current pass, when it processes it.
"""

import json
import sqlite3
import time


class State:
    def __init__(self, path):
        self.db = sqlite3.connect(path, timeout=1)
        self.db.executescript("""
            CREATE TABLE IF NOT EXISTS position (
                id INTEGER PRIMARY KEY CHECK (id = 1), cursor TEXT NOT NULL
            );
            INSERT OR IGNORE INTO position VALUES (1, '0');
            CREATE TABLE IF NOT EXISTS seen (
                record TEXT NOT NULL, version INTEGER NOT NULL, PRIMARY KEY (record, version)
            );
            CREATE TABLE IF NOT EXISTS pending (
                record TEXT PRIMARY KEY, version INTEGER NOT NULL, thread TEXT NOT NULL,
                deleted INTEGER NOT NULL, history INTEGER NOT NULL, due REAL NOT NULL,
                tries INTEGER NOT NULL DEFAULT 0
            );
            CREATE INDEX IF NOT EXISTS pending_due ON pending(due);
            CREATE TABLE IF NOT EXISTS jobs (
                job TEXT PRIMARY KEY, thread TEXT NOT NULL, anchor TEXT NOT NULL,
                batch TEXT NOT NULL, refs TEXT NOT NULL
            );
            CREATE TABLE IF NOT EXISTS items (
                key TEXT PRIMARY KEY, id TEXT NOT NULL, thread TEXT NOT NULL,
                sources TEXT NOT NULL, archived INTEGER NOT NULL DEFAULT 0
            );
            CREATE INDEX IF NOT EXISTS items_thread ON items(thread);
            CREATE TABLE IF NOT EXISTS item_sources (
                key TEXT NOT NULL, record TEXT NOT NULL, source TEXT NOT NULL,
                PRIMARY KEY (key, record)
            );
            CREATE INDEX IF NOT EXISTS item_sources_record ON item_sources(record);
            CREATE INDEX IF NOT EXISTS item_sources_source ON item_sources(source);
            CREATE TABLE IF NOT EXISTS failures (
                anchor TEXT PRIMARY KEY, reason TEXT NOT NULL, at REAL NOT NULL
            );
        """)

    def close(self):
        self.db.close()

    # -- journal -----------------------------------------------------------------------

    @property
    def cursor(self):
        return self.db.execute("SELECT cursor FROM position").fetchone()[0]

    def restart_journal(self):
        """Read the journal from the start: seen versions cost no model call."""
        with self.db:
            self.db.execute("UPDATE position SET cursor = '0'")

    def enqueue(self, versions, cursor, window, now=None):
        """Queue unseen versions and move the cursor in one transaction.

        A newer version of a queued letter replaces the older one, and the batch
        of a thread closes ``window`` seconds after its first queued version.
        """
        now = time.time() if now is None else now
        added = 0
        with self.db:
            for item in versions:
                hit = self.db.execute(
                    "INSERT OR IGNORE INTO seen VALUES (?, ?) RETURNING 1",
                    (item["record"], item["version"]),
                ).fetchone()
                if hit is None:
                    continue
                added += 1
                first = self.db.execute(
                    "SELECT min(due) FROM pending WHERE thread = ?", (item["thread"],)
                ).fetchone()[0]
                self.db.execute(
                    """INSERT INTO pending (record, version, thread, deleted, history, due)
                       VALUES (?, ?, ?, ?, ?, ?)
                       ON CONFLICT(record) DO UPDATE SET version = excluded.version,
                           deleted = excluded.deleted, history = excluded.history,
                           tries = 0
                       WHERE excluded.version > pending.version""",
                    (
                        item["record"],
                        item["version"],
                        item["thread"],
                        int(item["deleted"]),
                        int(item["history"]),
                        first if first is not None else now + window,
                    ),
                )
            self.db.execute("UPDATE position SET cursor = ?", (cursor,))
        return added

    def due_thread(self, now=None):
        now = time.time() if now is None else now
        row = self.db.execute(
            "SELECT thread FROM pending WHERE due <= ? ORDER BY due LIMIT 1", (now,)
        ).fetchone()
        if row is None:
            return None, []
        rows = self.db.execute(
            """SELECT record, version, deleted, history, tries FROM pending
               WHERE thread = ? ORDER BY rowid""",
            (row[0],),
        ).fetchall()
        return row[0], [
            {"record": r, "version": v, "deleted": bool(d), "history": bool(h), "tries": t}
            for r, v, d, h, t in rows
        ]

    def next_due(self):
        return self.db.execute("SELECT min(due) FROM pending").fetchone()[0]

    def postpone(self, thread, delay, now=None):
        now = time.time() if now is None else now
        with self.db:
            self.db.execute(
                "UPDATE pending SET due = ?, tries = tries + 1 WHERE thread = ?",
                (now + delay, thread),
            )

    def done(self, batch):
        """Drop processed versions unless a newer version replaced them meanwhile."""
        with self.db:
            for item in batch:
                self.db.execute(
                    "DELETE FROM pending WHERE record = ? AND version = ?",
                    (item["record"], item["version"]),
                )

    def fail(self, anchor, reason):
        with self.db:
            self.db.execute(
                "INSERT OR REPLACE INTO failures VALUES (?, ?, ?)", (anchor, reason, time.time())
            )

    def failures(self):
        return self.db.execute("SELECT count(*) FROM failures").fetchone()[0]

    # -- background jobs ---------------------------------------------------------------

    def wait_job(self, job, thread, anchor, batch, refs):
        with self.db:
            self.db.execute(
                "INSERT OR REPLACE INTO jobs VALUES (?, ?, ?, ?, ?)",
                (job, thread, anchor, json.dumps(batch), json.dumps(refs)),
            )
            for item in batch:
                self.db.execute(
                    "DELETE FROM pending WHERE record = ? AND version = ?",
                    (item["record"], item["version"]),
                )

    def job(self, job):
        row = self.db.execute(
            "SELECT thread, anchor, batch, refs FROM jobs WHERE job = ?", (job,)
        ).fetchone()
        if row is None:
            return None
        thread, anchor, batch, refs = row
        return {
            "job": job,
            "thread": thread,
            "anchor": anchor,
            "batch": json.loads(batch),
            "refs": json.loads(refs),
        }

    def jobs(self):
        return [r[0] for r in self.db.execute("SELECT job FROM jobs ORDER BY rowid")]

    def forget_job(self, job):
        with self.db:
            self.db.execute("DELETE FROM jobs WHERE job = ?", (job,))

    # -- produced items ----------------------------------------------------------------

    def open_items(self, thread):
        return [
            {"key": k, "id": i}
            for k, i in self.db.execute(
                "SELECT key, id FROM items WHERE thread = ? AND NOT archived ORDER BY rowid",
                (thread,),
            )
        ]

    def item(self, key):
        row = self.db.execute(
            "SELECT id, thread, sources, archived FROM items WHERE key = ?", (key,)
        ).fetchone()
        if row is None:
            return None
        return {
            "key": key,
            "id": row[0],
            "thread": row[1],
            "sources": json.loads(row[2]),
            "archived": bool(row[3]),
        }

    def save_item(self, key, item_id, thread, sources, archived=False):
        with self.db:
            self.db.execute(
                """INSERT INTO items VALUES (?, ?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET
                   id = excluded.id, sources = excluded.sources, archived = excluded.archived""",
                (key, item_id, thread, json.dumps(sources), int(archived)),
            )
            self.db.execute("DELETE FROM item_sources WHERE key = ?", (key,))
            for source in sources:
                self.db.execute(
                    "INSERT OR IGNORE INTO item_sources VALUES (?, ?, ?)",
                    (key, source["record"], source["source"]),
                )

    def keys_citing(self, record):
        return [
            r[0]
            for r in self.db.execute(
                "SELECT DISTINCT key FROM item_sources WHERE record = ? ORDER BY key", (record,)
            )
        ]

    def keys_from_source(self, source):
        return [
            r[0]
            for r in self.db.execute(
                "SELECT DISTINCT key FROM item_sources WHERE source = ? ORDER BY key", (source,)
            )
        ]
