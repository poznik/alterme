"""Pass checks: a JWT signed by the gate with Ed25519, see docs/contracts/pass.md.

The SDK checks the token itself; which records and actions it covers is checked by
the module through ``Pass.require_read`` and friends, because only the module knows
the spheres of its records.
"""

from __future__ import annotations

import asyncio
import logging
import time
from collections.abc import Awaitable, Callable, Iterable
from dataclasses import dataclass
from typing import Any

import jwt
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey

from .errors import Denied, Unavailable
from .proof import public_key_from_jwk

log = logging.getLogger("alterme.passes")

ISSUER = "alterme://gate"
AUDIENCE = "alterme"
TYP = "alterme-pass"
LEEWAY = 30
MAX_LIFETIME = 300
REQUIRED = ("iss", "aud", "jti", "iat", "exp", "kind", "sub", "bearer", "read", "write")


@dataclass(frozen=True)
class IssuedPass:
    token: str
    exp: int
    read: frozenset[str]
    write: frozenset[str]
    acts: frozenset[str]


@dataclass(frozen=True)
class Pass:
    token: str
    jti: str
    kind: str
    sub: str
    place: str | None
    bearer: str
    read: frozenset[str]
    write: frozenset[str]
    acts: frozenset[str]
    iat: int
    exp: int
    confirmation_key: Ed25519PublicKey | None = None
    executor: str | None = None
    """Only for ``kind: press``: the instance the button press is addressed to."""

    def can_read(self, spheres: Iterable[str]) -> bool:
        """A record is visible only when it has spheres and all of them are in ``read``."""
        wanted = set(spheres)
        return bool(wanted) and wanted <= self.read

    def require_read(self, spheres: Iterable[str]) -> None:
        if not self.can_read(spheres):
            raise Denied("read outside the pass")

    def require_write(self, spheres: Iterable[str]) -> None:
        wanted = set(spheres)
        if not wanted or not wanted <= self.write:
            raise Denied("write outside the pass")

    def require_act(self, name: str) -> None:
        if name not in self.acts:
            raise Denied("action outside the pass")


def parse_jwks(body: Any) -> dict[str, Ed25519PublicKey]:
    """The keys of a ``rpc.gate.v1.keys`` reply. Keys of other kinds are skipped."""
    keys: dict[str, Ed25519PublicKey] = {}
    if not isinstance(body, dict) or not isinstance(body.get("keys"), list):
        raise ValueError("not a JWKS")
    for jwk in body["keys"]:
        if not isinstance(jwk, dict) or not isinstance(jwk.get("kid"), str):
            continue
        if jwk.get("use", "sig") != "sig" or jwk.get("alg", "EdDSA") != "EdDSA":
            continue
        try:
            keys[jwk["kid"]] = public_key_from_jwk(jwk)
        except (KeyError, ValueError):
            continue
    return keys


class KeyCache:
    """Gate keys: read on first use, again for an unknown ``kid`` (at most every 5 s)
    and in full every 60 s, so that an urgent key change ends old passes within a minute.
    """

    def __init__(
        self,
        fetch: Callable[[], Awaitable[dict[str, Ed25519PublicKey]]],
        *,
        clock: Callable[[], float] = time.monotonic,
        refresh: float = 60.0,
        unknown_every: float = 5.0,
    ) -> None:
        self._fetch = fetch
        self._clock = clock
        self._refresh = refresh
        self._unknown_every = unknown_every
        self._keys: dict[str, Ed25519PublicKey] | None = None
        self._loaded_at = 0.0
        self._lock = asyncio.Lock()

    async def _load(self) -> None:
        try:
            keys = await self._fetch()
        except Exception as exc:
            log.warning("gate keys unavailable", extra={"error": type(exc).__name__})
            self._loaded_at = self._clock()  # do not hammer a gate that is down
            if self._keys is None:
                raise Unavailable("gate keys unavailable", retry_after=5) from exc
            return
        self._keys = keys
        self._loaded_at = self._clock()

    async def get(self, kid: str) -> Ed25519PublicKey | None:
        async with self._lock:
            now = self._clock()
            if (
                self._keys is None
                or now - self._loaded_at >= self._refresh
                or (kid not in self._keys and now - self._loaded_at >= self._unknown_every)
            ):
                await self._load()
            return (self._keys or {}).get(kid)


class PassVerifier:
    def __init__(
        self,
        keys: KeyCache,
        *,
        clock: Callable[[], float] = time.time,
        leeway: int = LEEWAY,
        max_lifetime: int = MAX_LIFETIME,
        rpc_call: Callable[[str, str, Any], Awaitable[Any]] | None = None,
    ) -> None:
        self.keys = keys
        self._clock = clock
        self._leeway = leeway
        self._max_lifetime = max_lifetime
        self._rpc_call = rpc_call
        self._service_cache: IssuedPass | None = None
        self._service_lock = asyncio.Lock()

    async def issue(self, place: str, member: str) -> IssuedPass:
        """Request a member pass from the gatekeeper for ``place`` and ``member``."""
        if self._rpc_call is None:
            raise RuntimeError("PassVerifier has no bus connection")
        body = await self._rpc_call("gate.v1", "pass.issue", {"place": place, "member": member})
        return _parse_issued(body)

    async def service(self) -> IssuedPass:
        """Request (and cache until ``exp - 30s``) a service pass from the gatekeeper."""
        if self._rpc_call is None:
            raise RuntimeError("PassVerifier has no bus connection")
        async with self._service_lock:
            now = self._clock()
            if self._service_cache is not None and now < self._service_cache.exp - 30:
                return self._service_cache
            body = await self._rpc_call("gate.v1", "pass.service", {})
            issued = _parse_issued(body)
            self._service_cache = issued
            return issued

    async def verify(self, token: str | None, source: str) -> Pass:
        """Check a pass presented by instance ``source`` (from ``ce-source``).

        Raises ``Denied`` with the reason for the log, or ``Unavailable`` when the gate
        keys cannot be read at all.
        """
        if not token:
            raise Denied("no pass")
        try:
            header = jwt.get_unverified_header(token)
        except jwt.PyJWTError as exc:
            raise Denied("malformed pass") from exc
        if header.get("alg") != "EdDSA":
            raise Denied("pass algorithm is not EdDSA")
        if header.get("typ") != TYP:
            raise Denied("pass type is wrong")
        kid = header.get("kid")
        if not isinstance(kid, str) or not kid:
            raise Denied("pass has no kid")
        key = await self.keys.get(kid)
        if key is None:
            raise Denied("unknown pass key")
        try:
            claims = jwt.decode(
                token,
                key,
                algorithms=["EdDSA"],
                audience=AUDIENCE,
                issuer=ISSUER,
                options={
                    "require": list(REQUIRED),
                    "verify_exp": False,
                    "verify_iat": False,
                    "verify_nbf": False,
                },
            )
        except jwt.PyJWTError as exc:
            raise Denied(f"pass rejected: {type(exc).__name__}") from exc
        result = self._claims(token, claims)
        now = self._clock()
        if result.iat > now + self._leeway:
            raise Denied("pass issued in the future")
        if result.exp <= now - self._leeway:
            raise Denied("pass expired")
        if result.exp - result.iat > self._max_lifetime:
            raise Denied("pass lives too long")
        if result.bearer != source:
            raise Denied("pass belongs to another instance")
        return result

    @staticmethod
    def _claims(token: str, claims: dict[str, Any]) -> Pass:
        def spheres(name: str) -> frozenset[str]:
            value = claims.get(name, [])
            if not isinstance(value, list) or not all(isinstance(v, str) for v in value):
                raise Denied(f"pass field {name} is not a list of strings")
            return frozenset(value)

        kind = claims["kind"]
        place = claims.get("place")
        if kind not in ("member", "service", "canary", "press"):
            raise Denied("pass kind is unknown")
        if kind in ("member", "press") and not isinstance(place, str):
            raise Denied(f"{kind} pass without place")
        executor = None
        if kind == "press":
            press = claims.get("press")
            executor = press.get("executor") if isinstance(press, dict) else None
            if not isinstance(executor, str) or not executor:
                raise Denied("press pass without executor")
            if spheres("read"):
                raise Denied("press pass with read")
        elif "press" in claims:
            raise Denied(f"{kind} pass names an executor")
        if kind in ("service", "canary") and place is not None:
            raise Denied(f"{kind} pass with place")
        for name in ("jti", "sub", "bearer"):
            if not isinstance(claims[name], str) or not claims[name]:
                raise Denied(f"pass field {name} is empty")
        for name in ("iat", "exp"):
            if not isinstance(claims[name], int) or isinstance(claims[name], bool):
                raise Denied(f"pass field {name} is not a number")
        confirmation_key = None
        if kind in ("member", "service", "press"):
            confirmation = claims.get("cnf")
            jwk = confirmation.get("jwk") if isinstance(confirmation, dict) else None
            if not isinstance(jwk, dict):
                raise Denied("pass has no proof key")
            try:
                confirmation_key = public_key_from_jwk(jwk)
            except ValueError as exc:
                raise Denied("invalid pass proof key") from exc
        elif "cnf" in claims:
            raise Denied("canary pass has a proof key")
        return Pass(
            token=token,
            jti=claims["jti"],
            kind=kind,
            sub=claims["sub"],
            place=place,
            bearer=claims["bearer"],
            read=spheres("read"),
            write=spheres("write"),
            acts=spheres("acts"),
            iat=claims["iat"],
            exp=claims["exp"],
            confirmation_key=confirmation_key,
            executor=executor,
        )


def _parse_issued(body: Any) -> IssuedPass:
    if not isinstance(body, dict) or not isinstance(body.get("pass"), str):
        raise ValueError("malformed pass reply")
    exp = body.get("exp")
    if not isinstance(exp, int) or isinstance(exp, bool):
        raise ValueError("malformed pass exp")
    return IssuedPass(
        token=body["pass"],
        exp=exp,
        read=frozenset(str(x) for x in (body.get("read") or [])),
        write=frozenset(str(x) for x in (body.get("write") or [])),
        acts=frozenset(str(x) for x in (body.get("acts") or [])),
    )
