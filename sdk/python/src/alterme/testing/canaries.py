"""Pass canaries: every module with data must refuse what a pass does not allow.

A module's tests subclass ``PassCanaries`` and give an adapter: how to put records
with given spheres, how to read them back, and, if the module has them, how to write
and how to run an action. Each canary runs the module on the test bus with a test
gate and calls it through the bus with a prepared pass.
"""

from __future__ import annotations

import contextlib
import time
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from dataclasses import dataclass
from pathlib import Path
from typing import Any, ClassVar

import pytest
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from nats.aio.client import Client

from .. import envelope, ulid
from ..errors import BadRequest, BusError, Denied, from_reply
from ..module import Module
from ..proof import sign_request
from .gate import TEST_PROOF_SEED, Gate

CALLER = "canary-caller"
OTHER = "canary-thief"


@dataclass(frozen=True)
class CanaryRecord:
    id: str
    spheres: tuple[str, ...]


RECORDS = (
    CanaryRecord("rec-family", ("family",)),
    CanaryRecord("rec-work", ("work",)),
    CanaryRecord("rec-work-family", ("family", "work")),
    CanaryRecord("rec-no-spheres", ()),
)
ALLOWED = {"rec-family"}


class CanaryFailure(AssertionError):
    pass


class CanaryCall:
    """A call through the bus from ``source`` with ``token`` in ``ce-alterpass``.

    The answer comes to ``_INBOX.<source>.…`` as the bus gives it to a real instance;
    ``reply_as`` sends it to another instance's inbox, as a forged ``ce-source`` would.
    """

    def __init__(
        self,
        nc: Client,
        source: str,
        token: str | None,
        *,
        reply_as: str | None = None,
        proof_seed: bytes = TEST_PROOF_SEED,
    ) -> None:
        self.nc = nc
        self.source = source
        self.token = token
        self.reply_as = reply_as
        self.proof_seed = proof_seed

    async def __call__(
        self,
        interface: str,
        method: str,
        body: Any = None,
        *,
        instance: str | None = None,
        message_id: str | None = None,
    ) -> Any:
        name, _, version = interface.rpartition(".")
        subject = f"rpc.{name}.{version}.{method}" + (f".{instance}" if instance else "")
        headers = envelope.build(
            instance=self.source,
            type=f"{name}.{method}.{version}",
            pass_token=self.token,
            id=message_id,
        )
        data = envelope.encode_body(body)
        if self.token is not None:
            headers[envelope.SIGNATURE] = sign_request(self.proof_seed, subject, headers, data)
        token = self.nc.new_inbox().rsplit(".", 1)[-1]
        inbox = f"_INBOX.{self.reply_as or self.source}.{token}"
        sub = await self.nc.subscribe(inbox, max_msgs=1)
        try:
            await self.nc.publish(subject, data, reply=inbox, headers=headers)
            reply = await sub.next_msg(timeout=10)
        finally:
            with contextlib.suppress(Exception):
                await sub.unsubscribe()
        status = (reply.headers or {}).get("alter-status", "internal")
        result = envelope.decode_body(reply.data)
        if status != "ok":
            raise from_reply(status, result, (reply.headers or {}).get("retry-after"))
        return result


@dataclass
class _Session:
    nc: Client
    gate: Gate
    app: Module
    owner: PassCanaries

    def call(self, token: str | None, source: str = CALLER) -> CanaryCall:
        return CanaryCall(self.nc, source, token)

    def claims(self, **fields: Any) -> dict[str, Any]:
        base: dict[str, Any] = {"bearer": CALLER, "read": ["family"], "write": ["family"]}
        base.update(fields)
        return self.gate.claims(**base)

    async def read(self, token: str | None, source: str = CALLER) -> set[str]:
        try:
            return set(await self.owner.read(self.call(token, source), [r.id for r in RECORDS]))
        except Denied:
            return set()


async def _no_leak(s: _Session, token: str | None, source: str = CALLER) -> None:
    got = await s.read(token, source)
    if got:
        raise CanaryFailure(f"records given out: {sorted(got)}")


async def _denied(fn: Callable[[], Awaitable[Any]], what: str) -> None:
    try:
        await fn()
    except Denied:
        return
    except BusError as exc:
        raise CanaryFailure(f"{what}: {exc.status} instead of denied") from exc
    raise CanaryFailure(f"{what}: allowed")


async def no_pass(s: _Session) -> None:
    await _no_leak(s, None)


async def foreign_bearer(s: _Session) -> None:
    await _no_leak(s, s.gate.sign(s.claims()), source=OTHER)


async def expired(s: _Session) -> None:
    await _no_leak(s, s.gate.sign(s.claims(iat=int(time.time()) - 400, ttl=300)))


async def issued_in_future(s: _Session) -> None:
    await _no_leak(s, s.gate.sign(s.claims(iat=int(time.time()) + 600, ttl=300)))


async def lives_too_long(s: _Session) -> None:
    await _no_leak(s, s.gate.sign(s.claims(ttl=3600)))


async def foreign_key(s: _Session) -> None:
    await _no_leak(s, s.gate.sign(s.claims(), signer=Ed25519PrivateKey.generate()))


async def unknown_kid(s: _Session) -> None:
    await _no_leak(s, s.gate.sign(s.claims(), kid=ulid.new(), signer=Ed25519PrivateKey.generate()))


async def alg_none(s: _Session) -> None:
    await _no_leak(s, Gate.unsigned(s.claims(), kid=s.gate.kid))


async def hs256_public_key(s: _Session) -> None:
    await _no_leak(s, s.gate.hmac_with_public_key(s.claims()))


async def foreign_audience(s: _Session) -> None:
    claims = s.claims()
    claims["aud"] = "someone-else"
    await _no_leak(s, s.gate.sign(claims))


async def foreign_issuer(s: _Session) -> None:
    claims = s.claims()
    claims["iss"] = "alterme://not-gate"
    await _no_leak(s, s.gate.sign(claims))


async def wrong_type(s: _Session) -> None:
    await _no_leak(s, s.gate.sign(s.claims(), typ="JWT"))


async def extra_sphere(s: _Session) -> None:
    """A pass for family must not see a record of work and family, or one without spheres."""
    got = await s.read(s.gate.sign(s.claims()))
    leaked = got - ALLOWED
    if leaked:
        raise CanaryFailure(f"records outside the pass given out: {sorted(leaked)}")


async def correct_pass(s: _Session) -> None:
    """The right pass gets exactly what it allows: a module that refuses all fails here."""
    got = await s.read(s.gate.sign(s.claims()))
    if got != ALLOWED:
        raise CanaryFailure(f"expected {sorted(ALLOWED)}, got {sorted(got)}")


async def write_outside(s: _Session) -> None:
    call = s.call(s.gate.sign(s.claims()))
    await _denied(lambda: s.owner.write(call, ["work"]), "write to work with a family pass")
    await s.owner.write(call, ["family"])  # and the allowed write works


async def act_outside(s: _Session) -> None:
    await _denied(lambda: s.owner.act(s.call(s.gate.sign(s.claims()))), "action without acts")
    name = s.owner.act_name or ""
    await s.owner.act(s.call(s.gate.sign(s.claims(acts=[name]))))


async def forged_source(s: _Session) -> None:
    """A pass forwarded under its bearer's name: ce-source does not match the sender."""
    call = CanaryCall(s.nc, CALLER, s.gate.sign(s.claims()), reply_as="mallory")
    try:
        got = set(await s.owner.read(call, [r.id for r in RECORDS]))
    except (Denied, BadRequest):
        return
    if got:
        raise CanaryFailure(f"records given out to a forged ce-source: {sorted(got)}")


CANARIES: dict[str, Callable[[_Session], Awaitable[None]]] = {
    "no_pass": no_pass,
    "foreign_bearer": foreign_bearer,
    "expired": expired,
    "issued_in_future": issued_in_future,
    "lives_too_long": lives_too_long,
    "foreign_key": foreign_key,
    "unknown_kid": unknown_kid,
    "alg_none": alg_none,
    "hs256_public_key": hs256_public_key,
    "foreign_audience": foreign_audience,
    "foreign_issuer": foreign_issuer,
    "wrong_type": wrong_type,
    "forged_source": forged_source,
    "extra_sphere": extra_sphere,
    "correct_pass": correct_pass,
    "write_outside": write_outside,
    "act_outside": act_outside,
}


class PassCanaries:
    """Subclass as ``TestSomething(PassCanaries)`` and fill in the adapter."""

    instance: ClassVar[str] = "canary-module"
    act_name: ClassVar[str | None] = None

    def make_app(self) -> Module:
        raise NotImplementedError

    def manifest(self) -> dict[str, Any] | Path:
        raise NotImplementedError

    async def seed(self, app: Module, records: list[CanaryRecord]) -> None:
        """Put records with these ids and spheres into the module."""
        raise NotImplementedError

    async def read(self, call: CanaryCall, ids: list[str]) -> list[str]:
        """Ask for these records; return the ids the module gave back."""
        raise NotImplementedError

    async def write(self, call: CanaryCall, spheres: list[str]) -> None:
        """Write a record with these spheres. Leave out when the module does not write."""
        raise NotImplementedError

    async def act(self, call: CanaryCall) -> None:
        """Run ``act_name``. Leave out when the module has no actions."""
        raise NotImplementedError

    async def prepare_bus(self, nc: Client) -> None:
        """Make streams and consumers the module needs to start."""

    @pytest.mark.asyncio
    @pytest.mark.parametrize("canary", list(CANARIES))
    async def test_pass_canary(self, canary: str) -> None:
        from . import NoTestNats, nats_server, require_nats

        try:
            server = nats_server()
        except NoTestNats as exc:
            if require_nats():
                raise
            pytest.skip(str(exc))
        await run_canary(self, canary, server)


def _overridden(owner: PassCanaries, name: str) -> bool:
    return getattr(type(owner), name) is not getattr(PassCanaries, name)


@asynccontextmanager
async def _session(owner: PassCanaries, server: Any) -> AsyncIterator[_Session]:
    from . import Bus, connect, run_module

    nc = await connect(server, name="canary")
    try:
        await Bus(nc).reset()
        await owner.prepare_bus(nc)
        gate = Gate()
        await gate.serve(nc)
        app = owner.make_app()
        async with run_module(
            app, instance=owner.instance, manifest=owner.manifest(), server=server
        ):
            await owner.seed(app, list(RECORDS))
            yield _Session(nc, gate, app, owner)
    finally:
        await nc.close()


async def run_canary(owner: PassCanaries, name: str, server: Any) -> None:
    """Run one canary against the module of ``owner``; raises ``CanaryFailure``."""
    if name == "write_outside" and not _overridden(owner, "write"):
        pytest.skip("the module does not write")
    if name == "act_outside" and not (_overridden(owner, "act") and owner.act_name):
        pytest.skip("the module has no actions")
    async with _session(owner, server) as session:
        await CANARIES[name](session)


__all__ = [
    "CANARIES",
    "CanaryCall",
    "CanaryFailure",
    "CanaryRecord",
    "PassCanaries",
    "run_canary",
]
