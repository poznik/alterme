"""Persist only usage counters and conversation labels on the instance volume."""

import json
import sqlite3

from alterme import Denied, ulid


class Ledger:
    def __init__(self, path):
        self.db = sqlite3.connect(path, timeout=0.05)
        self.db.executescript("""
            CREATE TABLE IF NOT EXISTS attempts (
                provider TEXT NOT NULL, day TEXT NOT NULL, count INTEGER NOT NULL,
                PRIMARY KEY (provider, day)
            );
            CREATE TABLE IF NOT EXISTS conversations (
                id TEXT PRIMARY KEY, source TEXT NOT NULL, op TEXT NOT NULL,
                provider TEXT NOT NULL, spheres TEXT NOT NULL, expires INTEGER NOT NULL
            );
            CREATE INDEX IF NOT EXISTS by_expiry ON conversations(expires);
            CREATE TABLE IF NOT EXISTS usage_outbox (
                id TEXT PRIMARY KEY, day TEXT NOT NULL, provider TEXT NOT NULL,
                op TEXT NOT NULL, model TEXT NOT NULL, result TEXT
            );
        """)
        # A previous process may have sent the request. Never resend it.
        with self.db:
            self.db.execute(
                """UPDATE usage_outbox
                   SET result = '{"outcome":"interrupted","ms":0,"input":null,"output":null}'
                   WHERE result IS NULL"""
            )

    def reserve(self, provider, limit, op, model):
        # Persist the debit and the pending usage record together.
        with self.db:
            self.db.execute("DELETE FROM attempts WHERE day < date('now')")
            self.db.execute("DELETE FROM conversations WHERE expires <= unixepoch()")
            result = self.db.execute(
                """INSERT INTO attempts VALUES (?, date('now'), 1)
                   ON CONFLICT(provider, day) DO UPDATE SET count = count + 1
                   WHERE count < ? RETURNING day""",
                (provider, limit),
            ).fetchone()
            if result is None:
                return None
            event_id = ulid.new()
            self.db.execute(
                "INSERT INTO usage_outbox VALUES (?, ?, ?, ?, ?, NULL)",
                (event_id, result[0], provider, op, model),
            )
            return event_id

    def release(self, event_id):
        with self.db:
            self.db.execute(
                """UPDATE attempts SET count = count - 1 WHERE (provider, day) =
                   (SELECT provider, day FROM usage_outbox WHERE id = ? AND result IS NULL)""",
                (event_id,),
            )
            self.db.execute("DELETE FROM usage_outbox WHERE id = ? AND result IS NULL", (event_id,))

    def finish(self, event_id, outcome, ms, usage):
        result = json.dumps(
            {
                "outcome": outcome,
                "ms": ms,
                "input": usage.get("input"),
                "output": usage.get("output"),
            }
        )
        with self.db:
            self.db.execute("UPDATE usage_outbox SET result = ? WHERE id = ?", (result, event_id))

    def next_event(self):
        row = self.db.execute(
            """SELECT id, provider, op, model, result FROM usage_outbox
               WHERE result IS NOT NULL ORDER BY rowid LIMIT 1"""
        ).fetchone()
        if row:
            event_id, provider, op, model, result = row
            return event_id, {
                "kind": "llm",
                "op": op,
                "provider": provider,
                "model": model,
                **json.loads(result),
            }

    def acknowledge(self, event_id):
        with self.db:
            self.db.execute("DELETE FROM usage_outbox WHERE id = ?", (event_id,))

    def remember(self, source, op, provider, spheres):
        token = ulid.new()
        with self.db:
            self.db.execute(
                "INSERT INTO conversations VALUES (?, ?, ?, ?, ?, unixepoch('now', '+1 day'))",
                (token, source, op, provider, ",".join(sorted(spheres))),
            )
        return token

    def previous(self, source, op, previous):
        result = self.db.execute(
            """SELECT spheres FROM conversations
               WHERE id = ? AND source = ? AND op = ? AND provider = ?
               AND expires > unixepoch()""",
            (previous["conversation"], source, op, previous["provider"]),
        ).fetchone()
        if result is None:
            raise Denied("unknown conversation")
        return result[0].split(",")

    def close(self):
        self.db.close()
