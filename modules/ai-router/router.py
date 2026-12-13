"""Route language model requests under the current operator policy.

complete answers at once. submit queues a background job; the worker runs it under
the provider's separate daily_jobs limit, and the caller fetches the answer with
result after the content-free ai.job-done.v1 event.
"""

import asyncio
import contextlib
import logging
import sqlite3
from pathlib import Path
from time import monotonic

from alterme import BadRequest, Denied, Module, Request, Timeout, Unavailable

import validation
from ledger import Ledger

_REASONS = (
    "auth",
    "quota",
    "rate",
    "timeout",
    "provider_error",
    "policy",
    "bad_output",
)
log = logging.getLogger(__name__)
JOB_TRIES = 5
JOB_RETRY_S = 60
QUOTA_WAIT_S = 60


def _elapsed(start):
    return round((monotonic() - start) * 1000)


async def _attempt(app, provider, body, timeout):
    try:
        async with asyncio.timeout(timeout):
            result = await app.call(
                "llm-provider.v1", "complete", body, instance=provider, timeout=timeout
            )
    except (TimeoutError, Timeout):
        return None, "timeout", {}
    except Unavailable as exc:
        usage = exc.details.get("usage") if isinstance(exc.details, dict) else None
        if not isinstance(usage, dict) or not all(
            type(usage.get(key)) is int and usage[key] >= 0 for key in ("input", "output")
        ):
            usage = {}
        return None, exc.code if exc.code in _REASONS else "provider_error", usage
    except Exception:
        # Never forward error bodies, headers or connector exceptions.
        return None, "provider_error", {}
    try:
        validation.response(result, body["tools"])
    except BadRequest:
        return None, "bad_output", {}
    return result, "ok", result["usage"]


class Router:
    def __init__(self, app, ledger):
        self.app = app
        self.ledger = ledger
        self.providers = {}
        self.routes = {}
        self.ready = asyncio.Event()
        self.closing = False
        self.delivery_failed = False
        self.jobs_ready = asyncio.Event()
        self.publisher = asyncio.create_task(self.publish_usage())
        self.worker = asyncio.create_task(self.run_jobs())

    def configure(self, config):
        # A broken replacement must not leave the previous permissions active.
        self.providers, self.routes = {}, {}
        self.providers, self.routes = validation.policy(config)

    async def publish_usage(self):
        while True:
            try:
                item = self.ledger.next_event()
                done = self.ledger.next_job_event()
                if item is None and done is None:
                    if self.closing:
                        return
                    self.ready.clear()
                    await self.ready.wait()
                    continue
                if item is not None:
                    event_id, event = item
                    await self.app.publish("ai.usage.v1", event, event_id=event_id)
                    self.ledger.acknowledge(event_id)
                if done is not None:
                    event_id, event, spheres = done
                    await self.app.publish(
                        "ai.job-done.v1", event, event_id=event_id, spheres=spheres
                    )
                    self.ledger.acknowledge_job_event(event_id)
                self.delivery_failed = False
            except Exception:
                if not self.delivery_failed:
                    log.warning("usage event not acknowledged")
                self.delivery_failed = True
                if self.closing:
                    return
                await asyncio.sleep(1)

    async def close(self):
        self.closing = True
        self.ready.set()
        if not self.publisher.done() and not self.delivery_failed:
            await asyncio.wait([self.publisher], timeout=0.5)
        self.worker.cancel()
        self.publisher.cancel()
        await asyncio.gather(self.publisher, self.worker, return_exceptions=True)
        self.ledger.close()

    async def complete(self, req: Request):
        start = monotonic()
        messages, tools, spheres = validation.request(req.body, req.envelope.spheres)
        op = req.body["op"]
        route = self.routes.get(op)
        if route is None:
            raise Denied("unknown operation")
        deadline = start + route["timeout_ms"] / 1000
        chain = route["chain"]
        previous = req.body.get("continue")
        if previous:
            spheres.update(self.ledger.previous(req.source, op, previous))
            chain = sorted(chain, key=lambda item: item["provider"] != previous["provider"])

        fallback = []
        failure = None
        for index, target in enumerate(chain):
            provider = target["provider"]
            current = self.routes.get(op)
            allowed = [
                candidate
                for candidate in chain[index:]
                if current is not None
                and candidate in current["chain"]
                and spheres.issubset(self.providers[candidate["provider"]]["spheres"])
            ]
            if target not in allowed:
                fallback.append({"provider": provider, "reason": "policy"})
                continue

            deadline = min(deadline, start + current["timeout_ms"] / 1000)
            if deadline <= monotonic():
                failure = "timeout"
                break
            event_id = self.ledger.reserve(
                provider, self.providers[provider]["daily_requests"], op, target["model"]
            )
            sent = monotonic()
            if sent >= deadline:
                if event_id:
                    self.ledger.release(event_id, provider)
                failure = "timeout"
                break
            if not event_id:
                failure = "quota"
                fallback.append({"provider": provider, "reason": failure})
                continue

            # Share unused time with the remaining permitted candidates.
            remaining = (deadline - sent) / len(allowed)
            body = {
                "model": target["model"],
                "messages": messages,
                "tools": tools,
                "max_tokens": int(min(route["max_tokens"], current["max_tokens"])),
                "timeout_ms": max(1, int(remaining * 1000)),
            }
            outcome, usage = "timeout", {}
            try:
                result, outcome, usage = await _attempt(self.app, provider, body, remaining)
            finally:
                # Cancellation after dispatch is also a charged attempt.
                self.ledger.finish(event_id, outcome, _elapsed(sent), usage)
                self.ready.set()
            if result is None:
                failure = outcome
                fallback.append({"provider": provider, "reason": failure})
                continue
            token = self.ledger.remember(req.source, op, provider, spheres)
            return {
                "content": result["content"],
                "tool_calls": result["tool_calls"],
                "provider": provider,
                "model": target["model"],
                "conversation": token,
                "fallback": fallback,
                "usage": {**result["usage"], "ms": _elapsed(start)},
            }

        if failure is None:
            raise Denied("no provider permits all spheres")
        raise Unavailable(code=failure, retry_after=1)

    # -- background jobs -------------------------------------------------------------

    def job_targets(self, op, spheres):
        """Chain entries whose provider takes jobs and is allowed all spheres now."""
        route = self.routes.get(op)
        if route is None:
            return None, []
        return route, [
            target
            for target in route["chain"]
            if self.providers[target["provider"]].get("daily_jobs", 0) > 0
            and spheres.issubset(self.providers[target["provider"]]["spheres"])
        ]

    def submit(self, req: Request):
        messages, spheres = validation.job(req.body, req.envelope.spheres)
        op = req.body["op"]
        route, allowed = self.job_targets(op, spheres)
        if route is None:
            raise Denied("unknown operation")
        if not allowed:
            # The same sphere policy as for a conversation, checked again before each attempt.
            raise Denied("no provider permits all spheres")
        job = self.ledger.submit(req.source, op, req.body.get("key"), spheres, messages)
        self.jobs_ready.set()
        return {"job": job}

    def result(self, req: Request):
        validation.result(req.body)
        return self.ledger.job(req.body["job"], req.source, req.body["op"])

    async def run_jobs(self):
        while not self.closing:
            try:
                job = self.ledger.take()
                if job is None:
                    self.jobs_ready.clear()
                    with contextlib.suppress(TimeoutError):
                        await asyncio.wait_for(self.jobs_ready.wait(), timeout=QUOTA_WAIT_S)
                    continue
                await self.run_job(job)
            except asyncio.CancelledError:
                raise
            except Exception:
                log.exception("background job failed")
                await asyncio.sleep(1)

    async def run_job(self, job):
        start = monotonic()
        op, spheres = job["op"], job["spheres"]
        route, allowed = self.job_targets(op, spheres)
        if not allowed:
            self.ledger.finish_job(job["id"], "failed", None, "policy")
            self.ready.set()
            return
        deadline = start + route["timeout_ms"] / 1000
        fallback, failure, attempted = [], None, False
        for index, target in enumerate(allowed):
            provider = target["provider"]
            settings = self.providers.get(provider)
            if settings is None or not spheres.issubset(settings["spheres"]):
                fallback.append({"provider": provider, "reason": "policy"})
                continue
            if deadline <= monotonic():
                failure = failure or "timeout"
                break
            event_id = self.ledger.reserve(
                provider, settings.get("daily_jobs", 0), op, target["model"], f"{provider}#jobs"
            )
            if not event_id:
                fallback.append({"provider": provider, "reason": "quota"})
                continue
            attempted = True
            sent = monotonic()
            remaining = (deadline - sent) / (len(allowed) - index)
            body = {
                "model": target["model"],
                "messages": job["request"],
                "tools": [],
                "max_tokens": int(route["max_tokens"]),
                "timeout_ms": max(1, int(remaining * 1000)),
            }
            outcome, usage = "timeout", {}
            try:
                result, outcome, usage = await _attempt(self.app, provider, body, remaining)
            finally:
                self.ledger.finish(event_id, outcome, _elapsed(sent), usage)
                self.ready.set()
            if result is None:
                failure = outcome
                fallback.append({"provider": provider, "reason": outcome})
                continue
            answer = {
                "content": result["content"],
                "provider": provider,
                "model": target["model"],
                "fallback": fallback,
                "usage": {**result["usage"], "ms": _elapsed(start)},
            }
            self.ledger.finish_job(job["id"], "done", answer)
            self.ready.set()
            return
        if not attempted:
            # Background limit spent: wait in the queue instead of spending anything else.
            self.ledger.requeue(job["id"], QUOTA_WAIT_S, job["tries"])
            return
        tries = job["tries"] + 1
        if tries >= JOB_TRIES:
            self.ledger.finish_job(job["id"], "failed", None, failure or "provider_error")
            self.ready.set()
        else:
            self.ledger.requeue(job["id"], JOB_RETRY_S * tries, tries)


def create_app(*, data_dir: Path = Path("/data")) -> Module:
    app = Module()
    router = None

    @app.on_start
    async def start():
        nonlocal router
        data_dir.mkdir(parents=True, exist_ok=True)
        router = Router(app, Ledger(data_dir / "usage.sqlite"))
        router.configure(app.config)

    @app.on_config
    async def configure(config):
        router.configure(config)

    @app.check("usage")
    async def usage():
        if router.delivery_failed or router.publisher.done():
            return "degraded", "Отправка данных учёта приостановлена"
        return "ok"

    @app.on_stop
    async def stop():
        await router.close()

    @app.rpc("llm.v1", "complete")
    async def complete(req):
        try:
            return await router.complete(req)
        except sqlite3.Error:
            raise Unavailable(code="provider_error", retry_after=1) from None

    @app.rpc("llm.v1", "submit")
    async def submit(req):
        try:
            return router.submit(req)
        except sqlite3.Error:
            raise Unavailable(code="provider_error", retry_after=1) from None

    @app.rpc("llm.v1", "result")
    async def result(req):
        try:
            return router.result(req)
        except sqlite3.Error:
            raise Unavailable(code="provider_error", retry_after=1) from None

    @app.check("jobs")
    async def jobs():
        return "degraded" if router.worker.done() else "ok"

    return app


if __name__ == "__main__":
    create_app().run()
