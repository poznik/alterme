"""Route synchronous language model requests under the current operator policy."""

import asyncio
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
        self.publisher = asyncio.create_task(self.publish_usage())

    def configure(self, config):
        # A broken replacement must not leave the previous permissions active.
        self.providers, self.routes = {}, {}
        self.providers, self.routes = validation.policy(config)

    async def publish_usage(self):
        while True:
            try:
                item = self.ledger.next_event()
                if item is None:
                    if self.closing:
                        return
                    self.ready.clear()
                    await self.ready.wait()
                    continue
                event_id, event = item
                await self.app.publish("ai.usage.v1", event, event_id=event_id)
                self.ledger.acknowledge(event_id)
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
        self.publisher.cancel()
        await asyncio.gather(self.publisher, return_exceptions=True)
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
                    self.ledger.release(event_id)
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

    return app


if __name__ == "__main__":
    create_app().run()
