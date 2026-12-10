"""ULID: 48 bits of Unix milliseconds and 80 random bits in Crockford base32."""

from __future__ import annotations

import re
import secrets
import time

ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
PATTERN = re.compile(r"^[0-7][0-9A-HJKMNP-TV-Z]{25}$")


def new(now_ms: int | None = None) -> str:
    """Return a new ULID. Order within one millisecond is not guaranteed."""
    ms = time.time_ns() // 1_000_000 if now_ms is None else now_ms
    if not 0 <= ms < 1 << 48:
        raise ValueError("time out of the ULID range")
    value = (ms << 80) | int.from_bytes(secrets.token_bytes(10), "big")
    chars = []
    for _ in range(26):
        chars.append(ALPHABET[value & 31])
        value >>= 5
    return "".join(reversed(chars))


def is_valid(value: str) -> bool:
    return bool(PATTERN.match(value))


def timestamp_ms(value: str) -> int:
    """Milliseconds of a valid ULID."""
    if not is_valid(value):
        raise ValueError("not a ULID")
    number = 0
    for char in value[:10]:
        number = number * 32 + ALPHABET.index(char)
    return number
