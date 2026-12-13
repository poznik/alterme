"""Persist usage counters, conversation labels and background jobs on the instance volume.

Texts are kept only for jobs: the request until the model answers, the answer until
the caller fetches it or a day passes.
"""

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
            CREATE TABLE IF NOT EXISTS jobs (
                id TEXT PRIMARY KEY, source TEXT NOT NULL, op TEXT NOT NULL, key TEXT,
                spheres TEXT NOT NULL, request TEXT, status TEXT NOT NULL,
                tries INTEGER NOT NULL DEFAULT 0, not_before INTEGER NOT NULL DEFAULT 0,
                result TEXT, reason TEXT, expires INTEGER NOT NULL,
                UNIQUE (source, op, key)
            );
            CREATE INDEX IF NOT EXISTS jobs_queue ON jobs(status, not_before);
            CREATE TABLE IF NOT EXISTS job_outbox (
                id TEXT PRIMARY KEY, job TEXT NOT NULL, op TEXT NOT NULL,
                status TEXT NOT NULL, spheres TEXT NOT NULL
            );
        """)
        # A previous process may have sent the request. Never resend it.
        with self.db:
            self.db.execute(
                """UPDATE usage_outbox
                   SET result = '{"outcome":"interrupted","ms":0,"input":null,"output":null}'
                   WHERE result IS NULL"""
            )
            for (job,) in self.db.execute(
                "SELECT id FROM jobs WHERE status = 'running'"
            ).fetchall():
                self._finish_job(job, "failed", None, "interrupted")

    def reserve(self, provider, limit, op, model, bucket=None):
        # Persist the debit and the pending usage record together. Jobs count in their
        # own bucket so a spent background limit never blocks conversations.
        with self.db:
            self.db.execute("DELETE FROM attempts WHERE day < date('now')")
            self.db.execute("DELETE FROM conversations WHERE expires <= unixepoch()")
            result = self.db.execute(
                """INSERT INTO attempts VALUES (?, date('now'), 1)
                   ON CONFLICT(provider, day) DO UPDATE SET count = count + 1
                   WHERE count < ? RETURNING day""",
                (bucket or provider, limit),
            ).fetchone()
            if result is None:
                return None
            event_id = ulid.new()
            self.db.execute(
                "INSERT INTO usage_outbox VALUES (?, ?, ?, ?, ?, NULL)",
                (event_id, result[0], provider, op, model),
            )
            return event_id

    def release(self, event_id, bucket):
        with self.db:
            self.db.execute(
                """UPDATE attempts SET count = count - 1 WHERE provider = ? AND day =
                   (SELECT day FROM usage_outbox WHERE id = ? AND result IS NULL)""",
                (bucket, event_id),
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

    # -- jobs ------------------------------------------------------------------------

    def submit(self, source, op, key, spheres, request):
        """A new queued job, or the existing one for the same caller, operation and key."""
        with self.db:
            self._expire()
            if key is not None:
                row = self.db.execute(
                    "SELECT id FROM jobs WHERE source = ? AND op = ? AND key = ?",
                    (source, op, key),
                ).fetchone()
                if row:
                    return row[0]
            job = ulid.new()
            self.db.execute(
                """INSERT INTO jobs (id, source, op, key, spheres, request, status, expires)
                   VALUES (?, ?, ?, ?, ?, ?, 'queued', unixepoch('now', '+7 days'))""",
                (job, source, op, key, ",".join(sorted(spheres)), json.dumps(request)),
            )
            return job

    def take(self):
        """Mark the oldest due job running. After a crash it ends as interrupted."""
        with self.db:
            self._expire()
            row = self.db.execute(
                """SELECT id, op, spheres, request, tries FROM jobs
                   WHERE status = 'queued' AND not_before <= unixepoch()
                   ORDER BY rowid LIMIT 1"""
            ).fetchone()
            if row is None:
                return None
            self.db.execute("UPDATE jobs SET status = 'running' WHERE id = ?", (row[0],))
        job, op, spheres, request, tries = row
        return {
            "id": job,
            "op": op,
            "spheres": set(spheres.split(",")),
            "request": json.loads(request),
            "tries": tries,
        }

    def _expire(self):
        # A queued job not run within a week ends with a notice; finished ones vanish.
        self.db.execute(
            "DELETE FROM jobs WHERE expires <= unixepoch() AND status IN ('done', 'failed')"
        )
        for (job,) in self.db.execute(
            "SELECT id FROM jobs WHERE expires <= unixepoch() AND status = 'queued'"
        ).fetchall():
            self._finish_job(job, "failed", None, "expired")

    def requeue(self, job, delay, tries):
        with self.db:
            self.db.execute(
                """UPDATE jobs SET status = 'queued', tries = ?,
                   not_before = unixepoch() + ? WHERE id = ?""",
                (tries, delay, job),
            )

    def finish_job(self, job, status, result, reason=None):
        with self.db:
            self._finish_job(job, status, result, reason)

    def _finish_job(self, job, status, result, reason):
        row = self.db.execute(
            """UPDATE jobs SET status = ?, result = ?, reason = ?, request = NULL,
               expires = unixepoch('now', '+1 day') WHERE id = ? RETURNING op, spheres""",
            (status, None if result is None else json.dumps(result), reason, job),
        ).fetchone()
        if row:
            self.db.execute(
                "INSERT INTO job_outbox VALUES (?, ?, ?, ?, ?)",
                (ulid.new(), job, row[0], status, row[1]),
            )

    def job(self, job, source, op):
        row = self.db.execute(
            """SELECT status, result, reason FROM jobs
               WHERE id = ? AND source = ? AND op = ? AND expires > unixepoch()""",
            (job, source, op),
        ).fetchone()
        if row is None:
            raise Denied("unknown job")
        status, result, reason = row
        reply = {"job": job, "status": status}
        if result is not None:
            reply["result"] = json.loads(result)
        if reason is not None:
            reply["reason"] = reason
        return reply

    def next_job_event(self):
        row = self.db.execute(
            "SELECT id, job, op, status, spheres FROM job_outbox ORDER BY rowid LIMIT 1"
        ).fetchone()
        if row:
            event_id, job, op, status, spheres = row
            return event_id, {"job": job, "op": op, "status": status}, spheres.split(",")

    def acknowledge_job_event(self, event_id):
        with self.db:
            self.db.execute("DELETE FROM job_outbox WHERE id = ?", (event_id,))

    def close(self):
        self.db.close()
