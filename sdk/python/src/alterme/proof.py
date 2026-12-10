"""NKey proofs of possession for pass-bearing RPC requests."""

from __future__ import annotations

import base64
import hashlib
import re
from collections.abc import Mapping

import nkeys
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import (
    Ed25519PrivateKey,
    Ed25519PublicKey,
)

from . import envelope
from .errors import Denied


def _b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def _decode_b64url(value: object, size: int) -> bytes:
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9_-]+", value):
        raise ValueError("invalid base64url")
    if len(value) != (size * 8 + 5) // 6:
        raise ValueError("incorrect base64url length")
    raw = base64.urlsafe_b64decode(value + "=" * (-len(value) % 4))
    if _b64url(raw) != value:
        raise ValueError("noncanonical base64url")
    return raw


def public_key_from_jwk(jwk: Mapping[str, object]) -> Ed25519PublicKey:
    if jwk.get("kty") != "OKP" or jwk.get("crv") != "Ed25519":
        raise ValueError("not an Ed25519 key")
    return Ed25519PublicKey.from_public_bytes(_decode_b64url(jwk.get("x"), 32))


def _message(subject: str, headers: Mapping[str, str], body: bytes) -> bytes:
    fields = (
        "alterme-rpc-v1",
        subject,
        headers[envelope.ID],
        headers[envelope.SOURCE],
        headers[envelope.TYPE],
        headers[envelope.TIME],
        headers.get(envelope.SPHERES, ""),
        headers[envelope.PASS],
        hashlib.sha256(body).hexdigest(),
    )
    if any("\r" in field or "\n" in field for field in fields):
        raise ValueError("line break in RPC proof field")
    return "\n".join(fields).encode("utf-8")


def sign_request(seed: bytes, subject: str, headers: dict[str, str], body: bytes) -> str:
    """Return ce-altersig for the exact subject, headers and body about to be sent."""
    prefix, raw = nkeys.decode_seed(seed.strip())
    if prefix != nkeys.PREFIX_BYTE_USER:
        raise ValueError("RPC proof requires an NKey user seed")
    private = Ed25519PrivateKey.from_private_bytes(raw)
    return _b64url(private.sign(_message(subject, headers, body)))


def verify_request(
    key: Ed25519PublicKey, subject: str, headers: Mapping[str, str], body: bytes
) -> None:
    """Reject requests without a valid proof for the pass key."""
    try:
        signature = _decode_b64url(headers.get(envelope.SIGNATURE), 64)
        key.verify(signature, _message(subject, headers, body))
    except (InvalidSignature, ValueError) as exc:
        raise Denied("invalid RPC proof") from exc
