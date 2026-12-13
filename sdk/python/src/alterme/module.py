"""A module instance on the bus: requests, events, health, settings and shutdown."""

from __future__ import annotations

import asyncio
import contextlib
import logging
import os
import re
import signal
import sys
import time
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, TypeVar
from zoneinfo import ZoneInfo

import nats
from nats.aio.client import Client
from nats.aio.msg import Msg
from nats.aio.subscription import Subscription
from nats.errors import NoRespondersError
from nats.errors import TimeoutError as NatsTimeout
from nats.js.client import JetStreamContext
from nats.js.errors import NotFoundError

from . import envelope, proof, schemas, trace, ulid
from . import instance as instance_files
from . import log as json_log
from .errors import (
    BadRequest,
    BusError,
    Denied,
    EnvelopeError,
    Internal,
    ManifestMismatch,
    RestartRequired,
    Timeout,
    Unavailable,
    from_reply,
)
from .files import Files
from .instance import Instance, Manifest
from .passes import IssuedPass, KeyCache, Pass, PassVerifier, parse_jwks

log = logging.getLogger("alterme")

REQUEST_TIMEOUT = 10.0
MAX_DELIVER = 5
RETRY_DELAYS = (1.0, 10.0, 60.0, 300.0)
IN_PROGRESS_EVERY = 10.0
HEALTH_EVERY = 30.0
CHECK_TIMEOUT = 5.0
STOP_GRACE = 25.0
FETCH_WAIT = 1.0
DEAD_LETTER = "evt.sys.dead-letter.v1.{instance}"
STATES = ("ok", "degraded", "failing")

F = TypeVar("F", bound=Callable[..., Awaitable[Any]])


def consumer_name(instance: str, event_type: str) -> str:
    """``summary`` + ``raw.stored.v1`` → ``summary--raw-stored-v1``."""
    return f"{instance}--{event_type.replace('.', '-')}"


def split_interface(interface: str) -> tuple[str, str]:
    """``channel-history.v1`` → (``channel-history``, ``v1``)."""
    name, _, version = interface.rpartition(".")
    if not name or not version.startswith("v"):
        raise ValueError(f"bad interface {interface!r}: want name.vN")
    return name, version


def event_subject(event_type: str, instance: str) -> str:
    return f"evt.{event_type}.{instance}"


def _collector_rpc(interface: str, method: str) -> bool:
    return interface == "raw.v1" and method in ("sources.check", "receipts.get")


def _check_collector_body(method: str, body: Any, *, response: bool = False) -> None:
    # These schemas are mandatory. Never echo values from validation errors.
    direction = "response" if response else "request"
    validator = schemas.find([], "raw", "v1", f"{method}.{direction}")
    if validator is None:
        raise Internal("missing collector schema")
    if not validator.is_valid(body):
        if response:
            raise Internal("invalid collector response")
        raise BadRequest()


@dataclass
class Request:
    """A request being handled."""

    interface: str
    method: str
    body: Any
    envelope: envelope.Envelope
    pass_: Pass | None = None
    addressed: bool = False

    @property
    def source(self) -> str:
        """The calling instance."""
        return self.envelope.instance


@dataclass
class Event:
    """An event being handled. Handlers must be idempotent by ``id``."""

    type: str
    body: Any
    envelope: envelope.Envelope
    delivery: int

    @property
    def id(self) -> str:
        return self.envelope.id

    @property
    def source(self) -> str:
        return self.envelope.instance

    @property
    def spheres(self) -> tuple[str, ...]:
        return self.envelope.spheres


@dataclass
class _Rpc:
    interface: str
    method: str
    fn: Callable[[Request], Awaitable[Any]]
    needs_pass: bool


@dataclass
class _EventHandler:
    type: str
    fn: Callable[[Event], Awaitable[None]]
    concurrency: int


@dataclass
class _Running:
    subs: list[Subscription] = field(default_factory=list)
    pulls: list[JetStreamContext.PullSubscription] = field(default_factory=list)
    loops: list[asyncio.Task[None]] = field(default_factory=list)
    tasks: set[asyncio.Task[Any]] = field(default_factory=set)
    health: asyncio.Task[None] | None = None


class Module:
    """A module: register handlers with the decorators, then ``run()``."""

    def __init__(
        self,
        *,
        schemas_dir: Path | None = None,
        key_refresh: float = 60.0,
        health_every: float | None = None,
    ) -> None:
        if key_refresh <= 0:
            raise ValueError("key_refresh must be positive")
        if health_every is not None and health_every <= 0:
            raise ValueError("health_every must be positive")
        self._rpc: dict[tuple[str, str], _Rpc] = {}
        self._events: dict[str, _EventHandler] = {}
        self._checks: dict[str, Callable[[], Awaitable[Any]]] = {}
        self._on_start: list[Callable[[], Awaitable[None]]] = []
        self._on_stop: list[Callable[[], Awaitable[None]]] = []
        self._on_config: Callable[[dict[str, Any]], Awaitable[None]] | None = None
        self._on_restored: Callable[[], Awaitable[None]] | None = None
        self._restore_ids: dict[asyncio.Task[Any], str] = {}
        self._canary: Callable[[Pass, list[str]], Awaitable[list[list[str]]]] | None = None
        self._schema_roots = [schemas_dir] if schemas_dir else []
        self._nc: Client | None = None
        self._js: JetStreamContext | None = None
        self._instance: Instance | None = None
        self._manifest: Manifest | None = None
        self._source_checks: dict[str, object] = {}
        self._running: _Running | None = None
        self._stopping = asyncio.Event()
        self._config_lock = asyncio.Lock()
        self._health_every = health_every
        self.config: dict[str, Any] = {}
        self._timezone = ZoneInfo("UTC")
        self.files = Files(self)
        self.log = logging.getLogger("alterme.module")
        self.passes = PassVerifier(
            KeyCache(self._fetch_gate_keys, refresh=key_refresh),
            rpc_call=self._call_gate,
        )

    # -- registration ------------------------------------------------------------------

    def rpc(self, interface: str, method: str, *, needs_pass: bool = False) -> Callable[[F], F]:
        split_interface(interface)

        def register(fn: F) -> F:
            if (interface, method) in self._rpc:
                raise ValueError(f"{interface} {method} is registered twice")
            self._rpc[(interface, method)] = _Rpc(interface, method, fn, needs_pass)
            return fn

        return register

    def event(self, event_type: str, *, concurrency: int = 1) -> Callable[[F], F]:
        if not envelope.TYPE_RE.match(event_type) or event_type.count(".") != 2:
            raise ValueError(f"bad event type {event_type!r}: want area.event.vN")
        if concurrency < 1:
            raise ValueError("concurrency must be at least 1")

        def register(fn: F) -> F:
            if event_type in self._events:
                raise ValueError(f"{event_type} is registered twice")
            self._events[event_type] = _EventHandler(event_type, fn, concurrency)
            return fn

        return register

    def check(self, name: str) -> Callable[[F], F]:
        def register(fn: F) -> F:
            self._checks[name] = fn
            return fn

        return register

    def on_start(self, fn: F) -> F:
        self._on_start.append(fn)
        return fn

    def on_stop(self, fn: F) -> F:
        self._on_stop.append(fn)
        return fn

    def on_config(self, fn: F) -> F:
        self._on_config = fn
        return fn

    def on_restored(self, fn: F) -> F:
        self._on_restored = fn
        return fn

    @property
    def restore_id(self) -> str | None:
        """The current restore key, scoped to the task running on_restored."""
        try:
            task = asyncio.current_task()
        except RuntimeError:  # No running event loop in this thread.
            return None
        return self._restore_ids.get(task) if task is not None else None

    def canary(
        self, fn: Callable[[Pass, list[str]], Awaitable[list[list[str]]]]
    ) -> Callable[[Pass, list[str]], Awaitable[list[list[str]]]]:
        if self._canary is not None:
            raise ValueError("canary handler is registered twice")
        self._canary = fn
        return fn

    # -- state -------------------------------------------------------------------------

    @property
    def timezone(self) -> ZoneInfo:
        """The installation timezone for schedules, quiet hours and text (decision 119).

        Times on the bus and in APIs stay in UTC; convert only at the edges.
        """
        return self._timezone

    def _check_press(self, rpc: _Rpc, subject: str, pass_: Pass | None) -> None:
        """A press pass reads nothing and is good only for one executor's button call."""
        name, version = split_interface(rpc.interface)
        button = rpc.interface == "button.v1" or (
            rpc.interface == "tool.v1" and rpc.method == "plan.commit"
        )
        if pass_ is None or pass_.kind != "press":
            if button:
                raise Denied("button calls need a press pass")
            return
        if not button:
            raise Denied("a press pass is good only for button calls")
        if (
            pass_.executor != self.instance.name
            or subject != f"rpc.{name}.{version}.{rpc.method}.{self.instance.name}"
        ):
            raise Denied("press pass for another executor")

    @property
    def instance(self) -> Instance:
        if self._instance is None:
            raise RuntimeError("the module is not started")
        return self._instance

    @property
    def nc(self) -> Client:
        if self._nc is None:
            raise RuntimeError("the module is not connected")
        return self._nc

    @property
    def js(self) -> JetStreamContext:
        if self._js is None:
            raise RuntimeError("the module is not connected")
        return self._js

    # -- running -----------------------------------------------------------------------

    def run(self) -> None:
        """Start, serve until SIGTERM or SIGINT, stop. The process entry point."""
        json_log.setup(None, os.environ.get("ALTERME_LOG_LEVEL", "info"))
        try:
            code = asyncio.run(self._main())
        except ManifestMismatch as exc:
            log.error("handlers do not match the manifest", extra={"error": str(exc)})
            code = 2
        sys.exit(code)

    async def _main(self) -> int:
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGTERM, signal.SIGINT):
            try:
                loop.add_signal_handler(sig, self._stopping.set)
            except (NotImplementedError, RuntimeError):  # Windows
                signal.signal(sig, lambda *_: loop.call_soon_threadsafe(self._stopping.set))
        await self.start()
        await self._stopping.wait()
        await self.stop()
        return 0

    async def start(
        self,
        *,
        run: Path | None = None,
        manifest: Manifest | None = None,
    ) -> None:
        """Connect and serve. ``run()`` calls it; tests call it directly."""
        inst = instance_files.load(run)
        self._instance = inst
        self._source_checks.clear()
        for log_handler in logging.getLogger().handlers:
            if isinstance(log_handler.formatter, json_log.JsonFormatter):
                log_handler.formatter.instance = inst.name
        self._manifest = manifest or Manifest.load()
        self._manifest.check(set(self._rpc), set(self._events), has_canary=self._canary is not None)
        self.config = inst.read_config()
        self._timezone = inst.read_timezone()
        self._stopping.clear()
        self._nc = await nats.connect(
            inst.nats_url,
            name=inst.name,
            nkeys_seed=str(inst.creds),
            inbox_prefix=f"_INBOX.{inst.name}",
            max_reconnect_attempts=-1,
        )
        self._js = self._nc.jetstream()
        try:
            await self._serve(inst)
        except BaseException:
            # Half started: close what is open, so a failed start leaks nothing.
            self._running = self._running or _Running()
            await self.stop(grace=0)
            raise

    async def _serve(self, inst: Instance) -> None:
        for hook in self._on_start:
            await hook()
        running = _Running()
        self._running = running
        for rpc in self._rpc.values():
            name, version = split_interface(rpc.interface)
            base = f"rpc.{name}.{version}.{rpc.method}"
            cb = self._request_cb(rpc)
            if rpc.interface == "assistant.v1" and rpc.method == "message":
                running.subs.append(await self.nc.subscribe(f"{base}._from.*.{inst.name}", cb=cb))
                continue
            if rpc.interface == "llm.v1":
                running.subs.append(
                    await self.nc.subscribe(f"{base}._from.*.>", queue=rpc.interface, cb=cb)
                )
                continue
            if rpc.interface == "llm-provider.v1":
                running.subs.append(await self.nc.subscribe(f"{base}.{inst.name}", cb=cb))
                continue
            if _collector_rpc(rpc.interface, rpc.method):
                running.subs.append(
                    await self.nc.subscribe(f"{base}._from.*", queue=rpc.interface, cb=cb)
                )
                continue
            running.subs.append(await self.nc.subscribe(base, queue=rpc.interface, cb=cb))
            running.subs.append(await self.nc.subscribe(f"{base}.{inst.name}", cb=cb))
        sys_base = f"sys.{inst.name}"
        running.subs.append(
            await self.nc.subscribe(f"{sys_base}.config.changed", cb=self._on_config_changed)
        )
        running.subs.append(
            await self.nc.subscribe(f"{sys_base}.restored", cb=self._on_restored_msg)
        )
        if self._canary is not None:
            running.subs.append(await self.nc.subscribe(f"{sys_base}.canary", cb=self._on_canary))
        for handler in self._events.values():
            sub = await self._bind(handler)
            running.pulls.append(sub)
            running.loops.append(asyncio.create_task(self._consume(sub, handler)))
        await self.nc.flush()
        running.health = asyncio.create_task(self._health_loop())
        log.info("started", extra={"rpc": len(self._rpc), "events": len(self._events)})

    async def stop(self, grace: float = STOP_GRACE) -> None:
        """Take nothing new, let started work finish for ``grace`` seconds, give the rest
        back to the bus and close."""
        running = self._running
        if running is None:
            return
        self._running = None
        self._stopping.set()
        if running.health:
            running.health.cancel()
        for sub in running.subs:
            with contextlib.suppress(Exception):
                await sub.unsubscribe()
        pending = [*running.loops, *running.tasks]
        if pending:
            _, late = await asyncio.wait(pending, timeout=grace)
            for task in late:
                task.cancel()  # an event handler gives its message back with nak
            if late:
                await asyncio.wait(late, timeout=2)
        for hook in self._on_stop:
            try:
                await hook()
            except Exception:
                log.exception("on_stop failed")
        for pull in running.pulls:
            with contextlib.suppress(Exception):
                await pull.unsubscribe()
        if self._nc is not None:
            # Everything is unsubscribed and finished: flush what was sent and close.
            # drain() would wait for pull requests the server still holds.
            with contextlib.suppress(Exception):
                await self._nc.flush(timeout=2)
            with contextlib.suppress(Exception):
                await self._nc.close()
        self._nc = None
        self._js = None
        log.info("stopped")

    def _spawn(self, coro: Awaitable[Any]) -> None:
        running = self._running
        task: asyncio.Task[Any] = asyncio.ensure_future(coro)
        if running is not None:
            running.tasks.add(task)
            task.add_done_callback(running.tasks.discard)

    # -- requests ----------------------------------------------------------------------

    def _request_cb(self, rpc: _Rpc) -> Callable[[Msg], Awaitable[None]]:
        async def cb(msg: Msg) -> None:
            if self._stopping.is_set():
                return
            self._spawn(self._handle_request(rpc, msg))

        return cb

    async def _handle_request(self, rpc: _Rpc, msg: Msg) -> None:
        if not msg.reply:
            return
        started = time.monotonic()
        name, version = split_interface(rpc.interface)
        expected_type = f"{name}.{rpc.method}.{version}"
        try:
            headers = msg.headers or {}
            # Proof failures on RPCs produce denied, distinct from a malformed envelope.
            env = envelope.parse(headers, check_signature_format=False)
        except EnvelopeError as exc:
            await self._reply_error(msg, BadRequest("bad envelope", details={"envelope": str(exc)}))
            return
        with trace.use(env.traceparent):
            status = "ok"
            try:
                if env.type != expected_type:
                    raise BadRequest(f"type {env.type} on the address of {expected_type}")
                if not msg.reply.startswith(f"_INBOX.{env.instance}."):
                    raise BadRequest("ce-source does not match the reply address")
                collector = _collector_rpc(rpc.interface, rpc.method)
                chat = rpc.interface == "assistant.v1" and rpc.method == "message"
                if chat and (
                    msg.subject
                    != f"rpc.assistant.v1.message._from.{env.instance}.{self.instance.name}"
                    or env.pass_token is not None
                ):
                    raise BadRequest("invalid channel or assistant address")
                if rpc.interface in ("llm.v1", "llm-provider.v1") and env.pass_token is not None:
                    raise BadRequest("model calls do not accept a pass")
                if collector:
                    if msg.subject != f"rpc.{rpc.interface}.{rpc.method}._from.{env.instance}":
                        raise BadRequest("ce-source does not match the collector address")
                    if env.pass_token is not None:
                        raise BadRequest("collector requests do not accept a pass")
                pass_ = None
                if env.pass_token is not None:
                    if not headers.get(envelope.SIGNATURE):
                        raise Denied("missing RPC proof")
                    pass_ = await self.passes.verify(env.pass_token, env.instance)
                    if pass_.confirmation_key is None:
                        raise Denied("this pass cannot be used for RPC")
                    proof.verify_request(pass_.confirmation_key, msg.subject, headers, msg.data)
                self._check_press(rpc, msg.subject, pass_)
                body = envelope.decode_body(msg.data)
                if rpc.interface == "llm.v1":
                    op = body.get("op") if isinstance(body, dict) else None
                    if not isinstance(op, str) or msg.subject != (
                        f"rpc.llm.v1.{rpc.method}._from.{env.instance}.{op}"
                    ):
                        raise BadRequest("operation or sender does not match the model address")
                if rpc.interface == "llm-provider.v1" and msg.subject != (
                    f"rpc.llm-provider.v1.{rpc.method}.{self.instance.name}"
                ):
                    raise BadRequest("model connector requires an instance")
                if collector:
                    _check_collector_body(rpc.method, body)
                else:
                    validator = schemas.find(
                        self._schema_roots, name, version, f"{rpc.method}.request"
                    )
                    if validator is not None:
                        found = schemas.errors(validator, body)
                        if found:
                            raise BadRequest(details={"errors": found})
                if rpc.needs_pass and pass_ is None:
                    raise Denied("no pass")
                addressed = (
                    chat or msg.subject == f"rpc.{name}.{version}.{rpc.method}.{self.instance.name}"
                )
                result = await rpc.fn(
                    Request(rpc.interface, rpc.method, body, env, pass_=pass_, addressed=addressed)
                )
                if collector:
                    _check_collector_body(rpc.method, result, response=True)
                await self._reply(msg, result)
            except EnvelopeError as exc:
                status = "bad_request"
                await self._reply_error(msg, BadRequest(str(exc)))
            except BusError as exc:
                status = exc.status
                if isinstance(exc, Denied):
                    log.info("denied", extra={"reason": exc.reason, "type": env.type, "id": env.id})
                await self._reply_error(msg, exc)
            except Exception:
                status = "internal"
                log.exception("request handler failed", extra={"type": env.type, "id": env.id})
                await self._reply_error(msg, Internal())
            log.debug(
                "request handled",
                extra={
                    "type": env.type,
                    "id": env.id,
                    "status": status,
                    "ms": round((time.monotonic() - started) * 1000),
                },
            )

    async def _reply(self, msg: Msg, body: Any) -> None:
        headers = {"content-type": "application/json", "alter-status": "ok"}
        await self.nc.publish(msg.reply, envelope.encode_body(body), headers=headers)

    async def _reply_error(self, msg: Msg, error: BusError) -> None:
        headers = {"content-type": "application/json", **error.headers()}
        with contextlib.suppress(Exception):
            await self.nc.publish(msg.reply, envelope.encode_body(error.body()), headers=headers)

    async def call(
        self,
        interface: str,
        method: str,
        body: Any = None,
        *,
        instance: str | None = None,
        pass_: Pass | IssuedPass | str | None = None,
        spheres: list[str] | tuple[str, ...] | None = None,
        timeout: float | None = None,
    ) -> Any:
        """Call a method of another module; returns the body of ``ok`` or raises."""
        if interface == "llm.v1":
            op = body.get("op") if isinstance(body, dict) else None
            allowed = (
                frozenset()
                if not self._manifest or not isinstance(op, str)
                else self._manifest.llm_operations
                if method == "complete"
                else self._manifest.llm_jobs
                if method in ("submit", "result")
                else frozenset()
            )
            if not isinstance(op, str) or op not in allowed:
                # complete serves sync operations; submit and result serve mode: job.
                raise PermissionError("operation is not in uses.ai of the manifest")
            if instance is not None or pass_ is not None:
                raise BadRequest("model calls do not accept an instance or a pass")
        elif self._manifest is not None and method not in self._manifest.uses_rpc.get(
            interface, frozenset()
        ):
            raise PermissionError(f"{interface} {method} is not in uses.rpc of the manifest")
        if interface == "llm-provider.v1":
            if not self._manifest or self._manifest.id != "ai-router":
                raise PermissionError("only the AI router may call a model connector")
            if not instance or not envelope.INSTANCE.fullmatch(instance) or pass_ is not None:
                raise BadRequest("model connectors require an instance and do not accept a pass")
        if timeout is None:
            # The longest configured conversation deadline is two minutes. A job
            # submit or result answers at once.
            timeout = 125.0 if (interface, method) == ("llm.v1", "complete") else REQUEST_TIMEOUT
        return await self._call(interface, method, body, instance, pass_, spheres, timeout)

    async def _call(
        self,
        interface: str,
        method: str,
        body: Any,
        instance: str | None,
        pass_: Pass | IssuedPass | str | None,
        spheres: list[str] | tuple[str, ...] | None,
        timeout: float,
    ) -> Any:
        name, version = split_interface(interface)
        subject = f"rpc.{name}.{version}.{method}"
        collector = _collector_rpc(interface, method)
        if interface == "assistant.v1" and method == "message":
            if not instance or not envelope.INSTANCE.fullmatch(instance) or pass_ is not None:
                raise BadRequest("assistant messages require an instance and do not accept a pass")
            subject += f"._from.{self.instance.name}.{instance}"
        elif interface == "llm.v1":
            subject += f"._from.{self.instance.name}.{body['op']}"
        elif collector:
            if instance is not None or pass_ is not None:
                raise BadRequest("collector requests do not accept an instance or a pass")
            _check_collector_body(method, body)
            subject += f"._from.{self.instance.name}"
        else:
            if interface == "raw.v1" and self._manifest and self._manifest.access == "none":
                raise PermissionError("reading raw data requires data access")
            if instance:
                subject += f".{instance}"
        token = pass_.token if isinstance(pass_, (Pass, IssuedPass)) else pass_
        headers = envelope.build(
            instance=self.instance.name,
            type=f"{name}.{method}.{version}",
            spheres=spheres,
            pass_token=token,
        )
        data = envelope.encode_body(body)
        if token is not None:
            headers[envelope.SIGNATURE] = proof.sign_request(
                self.instance.creds.read_bytes(), subject, headers, data
            )
        try:
            reply = await self.nc.request(subject, data, timeout=timeout, headers=headers)
        except NoRespondersError as exc:
            raise Unavailable(f"no one answers {subject}", retry_after=5) from exc
        except NatsTimeout as exc:
            raise Timeout(f"{subject} did not answer in {timeout} s") from exc
        reply_headers = reply.headers or {}
        status = reply_headers.get("alter-status", "internal")
        try:
            result = envelope.decode_body(reply.data)
        except EnvelopeError as exc:
            raise Internal("reply body is not JSON") from exc
        if status == "ok":
            if collector:
                _check_collector_body(method, result, response=True)
            return result
        raise from_reply(status, result, reply_headers.get("retry-after"))

    async def _fetch_gate_keys(self) -> dict[str, Any]:
        body = await self._call("gate.v1", "keys", None, None, None, None, REQUEST_TIMEOUT)
        return dict(parse_jwks(body))

    async def _call_gate(self, interface: str, method: str, body: Any) -> Any:
        return await self._call(interface, method, body, None, None, None, REQUEST_TIMEOUT)

    async def places(self) -> list[dict[str, Any]]:
        """Fetch current places visible to this channel or assistant. Never cache permissions."""
        reply = await self._call_gate("gate.v1", "places.list", {})
        places = reply.get("places") if isinstance(reply, dict) else None
        if not isinstance(places, list) or not all(isinstance(p, dict) for p in places):
            raise Internal("invalid places response")
        return places

    # -- events ------------------------------------------------------------------------

    async def audit_release(self, req: Request, *, released: int, denied: int) -> str:
        """Record an access decision before releasing data. Wait for the JetStream ack."""
        if req.pass_ is None:
            raise Denied("release audit requires a verified pass")
        if any(type(count) is not int or count < 0 for count in (released, denied)):
            raise ValueError("release counts must be non-negative integers")
        return await self.publish(
            "audit.release.v1",
            {
                "jti": req.pass_.jti,
                "method": f"{req.interface}.{req.method}",
                "released": released,
                "denied": denied,
            },
        )

    async def publish(
        self,
        event_type: str,
        body: Any,
        *,
        spheres: list[str] | tuple[str, ...] | None = None,
        subject: str | None = None,
        event_id: str | None = None,
    ) -> str:
        """Wait for the stream ack. Use a persisted event_id when retrying an outbox item."""
        if event_id is not None and not ulid.PATTERN.fullmatch(event_id):
            raise ValueError("event_id must be a ULID")
        if self._manifest is not None and event_type not in self._manifest.provides_events:
            raise PermissionError(f"{event_type} is not in provides.events of the manifest")
        headers = envelope.build(
            instance=self.instance.name,
            type=event_type,
            spheres=spheres,
            subject=subject,
            id=event_id,
            msg_id=True,
        )
        await self.js.publish(
            event_subject(event_type, self.instance.name),
            envelope.encode_body(body),
            headers=headers,
        )
        return headers[envelope.ID]

    async def _bind(self, handler: _EventHandler) -> JetStreamContext.PullSubscription:
        """Bind to the consumer the core made for this event type."""
        filter_subject = f"evt.{handler.type}.*"
        durable = consumer_name(self.instance.name, handler.type)
        try:
            stream = await self.js.find_stream_name_by_subject(filter_subject)
            await self.js.consumer_info(stream, durable)
        except NotFoundError as exc:
            raise RuntimeError(
                f"no stream or consumer {durable} for {handler.type}: "
                "the core makes them from the manifest"
            ) from exc
        return await self.js.pull_subscribe_bind(durable=durable, stream=stream)

    async def _consume(
        self, sub: JetStreamContext.PullSubscription, handler: _EventHandler
    ) -> None:
        while not self._stopping.is_set():
            try:
                msgs = await sub.fetch(batch=handler.concurrency, timeout=FETCH_WAIT)
            except NatsTimeout:
                continue
            except asyncio.CancelledError:
                raise
            except Exception:
                if self._stopping.is_set():
                    return
                log.exception("fetch failed", extra={"type": handler.type})
                await asyncio.sleep(1)
                continue
            if handler.concurrency == 1:
                for msg in msgs:
                    await self._handle_event(handler, msg)
            else:
                await asyncio.gather(*(self._handle_event(handler, m) for m in msgs))

    async def _handle_event(self, handler: _EventHandler, msg: Msg) -> None:
        deliveries = msg.metadata.num_delivered
        try:
            env = envelope.parse(msg.headers)
            if env.type != handler.type:
                raise EnvelopeError(f"type {env.type} in the stream of {handler.type}")
            if msg.subject.rsplit(".", 1)[-1] != env.instance:
                raise EnvelopeError("ce-source does not match the address")
            body = envelope.decode_body(msg.data)
            if handler.type == "raw.record.v1":
                valid = schemas.valid_record(body)
            else:
                area, event, version = schemas.split_versioned(handler.type)
                validator = schemas.find(self._schema_roots, area, version, event)
                valid = validator is None or validator.is_valid(body)
            if not valid:
                await self._dead_letter(msg, handler, "schema", "SchemaError", deliveries)
                return
        except EnvelopeError:
            await self._dead_letter(msg, handler, "envelope", "EnvelopeError", deliveries)
            return
        with trace.use(env.traceparent):
            beat = asyncio.create_task(self._in_progress(msg))
            try:
                await handler.fn(Event(handler.type, body, env, deliveries))
            except asyncio.CancelledError:
                with contextlib.suppress(Exception):
                    await msg.nak()
                raise
            except Exception as exc:
                log.warning(
                    "event handler failed",
                    exc_info=True,
                    extra={"type": handler.type, "id": env.id, "delivery": deliveries},
                )
                if deliveries >= MAX_DELIVER:
                    await self._dead_letter(msg, handler, "handler", type(exc).__name__, deliveries)
                else:
                    delay = RETRY_DELAYS[min(deliveries, len(RETRY_DELAYS)) - 1]
                    await msg.nak(delay=delay)
                return
            finally:
                beat.cancel()
            await msg.ack()
            log.debug("event handled", extra={"type": handler.type, "id": env.id})

    @staticmethod
    async def _in_progress(msg: Msg) -> None:
        while True:
            await asyncio.sleep(IN_PROGRESS_EVERY)
            with contextlib.suppress(Exception):
                await msg.in_progress()

    async def _dead_letter(
        self, msg: Msg, handler: _EventHandler, reason: str, error: str, deliveries: int
    ) -> None:
        meta = msg.metadata
        headers = dict(msg.headers or {})
        original_id = headers.get(envelope.ID, "unknown")
        consumer = consumer_name(self.instance.name, handler.type)
        headers.update(
            {
                envelope.MSG_ID: f"dl-{original_id}-{consumer}",
                "alter-dl-subject": msg.subject,
                "alter-dl-stream": meta.stream,
                "alter-dl-seq": str(meta.sequence.stream),
                "alter-dl-consumer": consumer,
                "alter-dl-deliveries": str(deliveries),
                "alter-dl-reason": reason,
                "alter-dl-error": error,
            }
        )
        try:
            await self.js.publish(
                DEAD_LETTER.format(instance=self.instance.name), msg.data, headers=headers
            )
        except Exception:
            log.exception("dead letter not stored; the message stays", extra={"type": handler.type})
            await msg.nak(delay=RETRY_DELAYS[-1])
            return
        await msg.term()
        log.warning(
            "dead letter",
            extra={"type": handler.type, "id": original_id, "reason": reason, "error": error},
        )

    # -- health, settings, restore -----------------------------------------------------

    async def health(self) -> dict[str, Any]:
        """Run every check: the body of ``sys.<instance>.health``."""

        async def one(name: str, fn: Callable[[], Awaitable[Any]]) -> dict[str, Any]:
            try:
                result = await asyncio.wait_for(fn(), timeout=CHECK_TIMEOUT)
            except TimeoutError:
                return {"name": name, "status": "failing", "message": "check timed out"}
            except Exception as exc:
                return {"name": name, "status": "failing", "message": type(exc).__name__}
            if isinstance(result, tuple):
                status, message = result
                item = {"name": name, "status": status, "message": message}
            else:
                item = {"name": name, "status": result}
            if item["status"] not in STATES:
                item = {"name": name, "status": "failing", "message": "bad check status"}
            return item

        checks = await asyncio.gather(*(one(n, f) for n, f in self._checks.items()))
        worst = max((STATES.index(c["status"]) for c in checks), default=0)
        body: dict[str, Any] = {"status": STATES[worst], "checks": list(checks)}
        bad = [c for c in checks if c["status"] != "ok"]
        if bad:
            body["message"] = "; ".join(
                f"{c['name']}: {c.get('message', c['status'])}" for c in bad
            )
        return body

    async def _health_loop(self) -> None:
        while True:
            try:
                body = await self.health()
                await self.nc.publish(
                    f"sys.{self.instance.name}.health",
                    envelope.encode_body(body),
                    headers={"content-type": "application/json"},
                )
            except asyncio.CancelledError:
                raise
            except Exception:
                log.exception("health not sent")
            await asyncio.sleep(HEALTH_EVERY if self._health_every is None else self._health_every)

    async def _on_config_changed(self, msg: Msg) -> None:
        async with self._config_lock:
            restart = True
            try:
                self._timezone = self.instance.read_timezone()
                new = self.instance.read_config()
                if self._on_config is not None:
                    await self._on_config(new)
                    self.config = new
                    restart = False
            except RestartRequired:
                pass
            except Exception:
                log.exception("new settings not applied")
            log.info("settings changed", extra={"restart": restart})
            if msg.reply:
                await self._reply(msg, {"restart": restart})

    async def _on_restored_msg(self, msg: Msg) -> None:
        if self._on_restored is not None:
            try:
                body = envelope.decode_body(msg.data) if msg.data else {}
                if not isinstance(body, dict):
                    raise EnvelopeError("expected an object")
                key = body.get("restore_id")
                if body and (not isinstance(key, str) or not re.fullmatch("[0-9a-f]{32}", key)):
                    raise EnvelopeError("invalid restore_id")
            except EnvelopeError as exc:
                if msg.reply:
                    await self._reply_error(msg, BadRequest(str(exc)))
                return
            task = asyncio.current_task()
            if task is not None and key is not None:
                self._restore_ids[task] = key
            try:
                await self._on_restored()
            except Exception:
                log.error("on_restored failed")
                if msg.reply:
                    await self._reply_error(msg, Internal())
                return
            finally:
                if task is not None:
                    self._restore_ids.pop(task, None)
        if msg.reply:
            await self._reply(msg, {})

    async def _on_canary(self, msg: Msg) -> None:
        if not msg.reply or self._canary is None:
            return
        try:
            env = envelope.parse(msg.headers)
        except EnvelopeError as exc:
            await self._reply_error(msg, BadRequest("bad envelope", details={"envelope": str(exc)}))
            return
        with trace.use(env.traceparent):
            try:
                if env.instance != "gate" or not msg.reply.startswith("_INBOX.gate."):
                    raise Denied("canary is restricted to gate")
                body = envelope.decode_body(msg.data)
                if not isinstance(body, dict):
                    raise BadRequest("canary payload must be an object")
                token = body.get("pass")
                foreign = body.get("foreign") or []
                if not isinstance(token, str) or not isinstance(foreign, list):
                    raise BadRequest("canary payload requires pass and foreign")
                pass_ = await self.passes.verify(token, "gate")
                if pass_.kind != "canary":
                    raise Denied("canary requires a canary pass")
                released = await self._canary(pass_, [str(x) for x in foreign])
                await self._reply(msg, {"released": released[:100]})
            except EnvelopeError as exc:
                await self._reply_error(msg, BadRequest(str(exc)))
            except BusError as exc:
                await self._reply_error(msg, exc)
            except Exception:
                log.exception("canary handler failed")
                await self._reply_error(msg, Internal())
