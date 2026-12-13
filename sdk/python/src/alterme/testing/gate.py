"""A test gate: answers ``rpc.gate.v1.keys`` and issues passes, right or deliberately wrong.

Keys are made in the test and never stored anywhere.
"""

from __future__ import annotations

import base64
import json
import os
import time
from collections.abc import Iterable
from typing import Any

import jwt
import nkeys
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat
from nats.aio.client import Client
from nats.aio.msg import Msg
from nats.aio.subscription import Subscription

from .. import envelope, ulid
from ..errors import EnvelopeError
from ..passes import AUDIENCE, ISSUER, TYP

KEYS_SUBJECT = "rpc.gate.v1.keys"
SERVICE_SUBJECT = "rpc.gate.v1.pass.service"
TEST_PROOF_SEED: bytes = nkeys.encode_seed(os.urandom(32), nkeys.PREFIX_BYTE_USER)


def _b64(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def jwk(kid: str, key: Ed25519PrivateKey) -> dict[str, str]:
    raw = key.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)
    return {
        "kty": "OKP",
        "crv": "Ed25519",
        "kid": kid,
        "x": _b64(raw),
        "use": "sig",
        "alg": "EdDSA",
    }


class Gate:
    def __init__(self, *, proof_seed: bytes = TEST_PROOF_SEED) -> None:
        self.keys: dict[str, Ed25519PrivateKey] = {}
        self.kid = self._new_key()
        self.requests = 0
        self.service_spheres: dict[str, list[str]] = {}
        """Service spheres by instance: ``pass.service`` answers only these instances."""
        self._sub: Subscription | None = None
        self._service_sub: Subscription | None = None
        _, raw = nkeys.decode_seed(proof_seed.strip())
        proof_key = Ed25519PrivateKey.from_private_bytes(raw)
        self._proof_jwk = {
            "kty": "OKP",
            "crv": "Ed25519",
            "x": _b64(proof_key.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)),
        }

    def _new_key(self) -> str:
        kid = ulid.new()
        self.keys[kid] = Ed25519PrivateKey.generate()
        return kid

    def rotate(self, *, urgent: bool = False) -> str:
        """A new signing key; an urgent change drops the old ones at once."""
        new = self._new_key()
        if urgent:
            self.keys = {new: self.keys[new]}
        self.kid = new
        return new

    def jwks(self) -> dict[str, Any]:
        return {"keys": [jwk(kid, key) for kid, key in self.keys.items()]}

    async def serve(self, nc: Client) -> None:
        async def answer(msg: Msg) -> None:
            self.requests += 1
            headers = {"content-type": "application/json", "alter-status": "ok"}
            await nc.publish(msg.reply, json.dumps(self.jwks()).encode(), headers=headers)

        async def service(msg: Msg) -> None:
            try:
                source = envelope.parse(msg.headers or {}).instance
            except EnvelopeError:
                source = ""
            spheres = self.service_spheres.get(source)
            if not spheres:
                headers = {"content-type": "application/json", "alter-status": "denied"}
                await nc.publish(msg.reply, b"{}", headers=headers)
                return
            token = self.issue(
                kind="service", sub=source, place=None, bearer=source, read=spheres, write=spheres
            )
            body = {"pass": token, "exp": int(time.time()) + 300, "read": spheres, "write": spheres}
            headers = {"content-type": "application/json", "alter-status": "ok"}
            await nc.publish(msg.reply, json.dumps(body).encode(), headers=headers)

        self._sub = await nc.subscribe(KEYS_SUBJECT, queue="gate.v1", cb=answer)
        self._service_sub = await nc.subscribe(SERVICE_SUBJECT, queue="gate.v1", cb=service)
        await nc.flush()

    async def down(self) -> None:
        for sub in (self._sub, self._service_sub):
            if sub is not None:
                await sub.unsubscribe()
        self._sub = self._service_sub = None

    def claims(
        self,
        *,
        bearer: str,
        read: Iterable[str] = (),
        write: Iterable[str] = (),
        acts: Iterable[str] = (),
        kind: str = "member",
        sub: str = "m_alice",
        place: str | None = "pl_test",
        ttl: int = 300,
        iat: int | None = None,
        executor: str | None = None,
    ) -> dict[str, Any]:
        issued = int(time.time()) if iat is None else iat
        claims: dict[str, Any] = {
            "iss": ISSUER,
            "aud": AUDIENCE,
            "jti": ulid.new(),
            "iat": issued,
            "exp": issued + ttl,
            "kind": kind,
            "sub": sub,
            "bearer": bearer,
            "read": sorted(read),
            "write": sorted(write),
            "acts": sorted(acts),
        }
        if kind in ("member", "press") and place is not None:
            claims["place"] = place
        if kind in ("member", "service", "press"):
            claims["cnf"] = {"jwk": self._proof_jwk.copy()}
        if executor is not None:
            claims["press"] = {"executor": executor}
        return claims

    def sign(
        self,
        claims: dict[str, Any],
        *,
        kid: str | None = None,
        signer: Ed25519PrivateKey | None = None,
        typ: str = TYP,
    ) -> str:
        """Sign with the gate key ``kid``, or with ``signer`` to forge a pass."""
        use_kid = kid or self.kid
        private = signer or self.keys[use_kid]
        return jwt.encode(claims, private, algorithm="EdDSA", headers={"kid": use_kid, "typ": typ})

    def issue(self, **fields: Any) -> str:
        """A correct pass; ``fields`` go to ``claims``."""
        return self.sign(self.claims(**fields))

    @staticmethod
    def unsigned(claims: dict[str, Any], kid: str = "none") -> str:
        """``alg: none``: must never pass."""
        header = {"alg": "none", "typ": TYP, "kid": kid}
        head = _b64(json.dumps(header).encode())
        body = _b64(json.dumps(claims).encode())
        return f"{head}.{body}.{_b64(b'x')}"

    def hmac_with_public_key(self, claims: dict[str, Any]) -> str:
        """HS256 keyed with the public key: the classic algorithm confusion."""
        raw = self.keys[self.kid].public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)
        return jwt.encode(claims, raw, algorithm="HS256", headers={"kid": self.kid, "typ": TYP})
