"""Pass checks without the bus: every canary as a function call, and the key cache."""

import time

import pytest
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

from alterme import Denied, Unavailable, ulid
from alterme.passes import KeyCache, PassVerifier, parse_jwks
from alterme.testing.gate import Gate

SOURCE = "assistant-home"


class Clock:
    def __init__(self) -> None:
        self.now = 1000.0

    def __call__(self) -> float:
        return self.now


@pytest.fixture
def gate():
    return Gate()


def verifier(gate: Gate, **kwargs) -> PassVerifier:
    async def fetch():
        return parse_jwks(gate.jwks())

    return PassVerifier(KeyCache(fetch), **kwargs)


def claims(gate: Gate, **fields):
    base = {"bearer": SOURCE, "read": ["family"], "write": ["family"]}
    return gate.claims(**(base | fields))


async def test_correct_pass(gate):
    p = await verifier(gate).verify(gate.sign(claims(gate, acts=["calendar.write"])), SOURCE)
    assert p.read == {"family"}
    assert p.can_read(["family"])
    assert not p.can_read(["family", "work"])
    assert not p.can_read([])
    p.require_write(["family"])
    p.require_act("calendar.write")
    with pytest.raises(Denied):
        p.require_write(["work"])
    with pytest.raises(Denied):
        p.require_write([])
    with pytest.raises(Denied):
        p.require_act("rooms.book")


def tampered(gate: Gate, field: str, value):
    c = claims(gate)
    c[field] = value
    return gate.sign(c)


BAD = {
    "no pass": lambda g: None,
    "garbage": lambda g: "a.b.c",
    "expired": lambda g: g.sign(claims(g, iat=int(time.time()) - 400)),
    "future": lambda g: g.sign(claims(g, iat=int(time.time()) + 600)),
    "too long": lambda g: g.sign(claims(g, ttl=3600)),
    "foreign key": lambda g: g.sign(claims(g), signer=Ed25519PrivateKey.generate()),
    "unknown kid": lambda g: g.sign(claims(g), kid=ulid.new(), signer=Ed25519PrivateKey.generate()),
    "alg none": lambda g: Gate.unsigned(claims(g), kid=g.kid),
    "hs256": lambda g: g.hmac_with_public_key(claims(g)),
    "typ": lambda g: g.sign(claims(g), typ="JWT"),
    "aud": lambda g: tampered(g, "aud", "other"),
    "iss": lambda g: tampered(g, "iss", "alterme://other"),
    "bearer": lambda g: g.sign(claims(g, bearer="thief")),
    "member without place": lambda g: g.sign(claims(g, place=None)),
    "service with place": lambda g: tampered(g, "kind", "service"),
    "read not a list": lambda g: tampered(g, "read", "family"),
    "no jti": lambda g: g.sign({k: v for k, v in claims(g).items() if k != "jti"}),
}


@pytest.mark.parametrize("case", list(BAD))
async def test_refused(gate, case):
    with pytest.raises(Denied):
        await verifier(gate).verify(BAD[case](gate), SOURCE)


async def test_leeway(gate):
    now = time.time()
    v = verifier(gate, clock=lambda: now)
    await v.verify(gate.sign(claims(gate, iat=int(now) - 320, ttl=300)), SOURCE)  # 20 s late
    with pytest.raises(Denied):
        await v.verify(gate.sign(claims(gate, iat=int(now) - 340, ttl=300)), SOURCE)


async def test_key_cache_rereads_unknown_kid_at_most_every_5s():
    gate = Gate()
    clock = Clock()
    calls = 0

    async def fetch():
        nonlocal calls
        calls += 1
        return parse_jwks(gate.jwks())

    cache = KeyCache(fetch, clock=clock)
    assert await cache.get(gate.kid) is not None
    new = gate.rotate()
    assert await cache.get(new) is None  # read 0 s ago
    clock.now += 5
    assert await cache.get(new) is not None
    assert calls == 2
    for _ in range(10):
        await cache.get("garbage")
    assert calls == 2


async def test_urgent_rotation_drops_old_key_within_a_minute():
    gate = Gate()
    clock = Clock()

    async def fetch():
        return parse_jwks(gate.jwks())

    cache = KeyCache(fetch, clock=clock)
    old = gate.kid
    assert await cache.get(old) is not None
    gate.rotate(urgent=True)
    clock.now += 30
    assert await cache.get(old) is not None
    clock.now += 30
    assert await cache.get(old) is None


async def test_gate_down():
    gate = Gate()
    clock = Clock()
    up = True

    async def fetch():
        if not up:
            raise ConnectionError
        return parse_jwks(gate.jwks())

    cold = KeyCache(fetch, clock=clock)
    up = False
    with pytest.raises(Unavailable) as info:
        await cold.get(gate.kid)
    assert info.value.retry_after == 5

    up = True
    warm = KeyCache(fetch, clock=clock)
    await warm.get(gate.kid)
    up = False
    clock.now += 120
    assert await warm.get(gate.kid) is not None  # keeps the keys it has


def test_jwks_skips_foreign_keys(gate):
    jwks = gate.jwks()
    jwks["keys"].append({"kty": "RSA", "kid": "r", "n": "x", "e": "AQAB"})
    jwks["keys"].append({"kty": "OKP", "crv": "Ed25519", "kid": "enc", "x": "AA", "use": "enc"})
    assert set(parse_jwks(jwks)) == {gate.kid}
