"""Pass checks without the bus: every canary as a function call, and the key cache."""

import json
import time
from pathlib import Path

import pytest
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

from alterme import Denied, Unavailable, ulid
from alterme.passes import IssuedPass, KeyCache, PassVerifier, parse_jwks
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
    "canary with place": lambda g: tampered(g, "kind", "canary"),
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


async def test_canary_pass_and_service_cache(gate):
    tok = gate.issue(kind="canary", sub="gate", place=None, bearer="gate", read=["family"])
    p = await verifier(gate).verify(tok, "gate")
    assert p.kind == "canary"
    assert p.place is None
    assert p.read == {"family"}

    clock = Clock()
    clock.now = 1000.0
    calls = 0

    async def rpc_call(iface: str, method: str, body: object):
        nonlocal calls
        calls += 1
        assert iface == "gate.v1"
        if method == "pass.issue":
            return {"pass": "tok-m", "exp": 1300, "read": ["family"], "write": [], "acts": []}
        assert method == "pass.service"
        return {
            "pass": f"tok-s-{calls}",
            "exp": int(clock.now) + 300,
            "read": ["work"],
            "write": ["work"],
            "acts": [],
        }

    v = PassVerifier(KeyCache(lambda: _jwks_from_gate(gate)), clock=clock, rpc_call=rpc_call)
    issued = await v.issue("pl_test", "m_alice")
    assert isinstance(issued, IssuedPass) and issued.token == "tok-m"

    s1 = await v.service()
    s2 = await v.service()
    assert s1.token == s2.token == "tok-s-2"
    clock.now += 271  # within 30 s of expiry -> refreshes
    s3 = await v.service()
    assert s3.token == "tok-s-3"


async def _jwks_from_gate(gate: Gate):
    return parse_jwks(gate.jwks())


async def test_go_signed_sample_passes():
    sample_path = (
        Path(__file__).resolve().parents[3]
        / "core"
        / "internal"
        / "gate"
        / "testdata"
        / "sample.json"
    )
    if not sample_path.is_file():
        pytest.skip("go gate sample not present outside the repository")
    sample = json.loads(sample_path.read_text(encoding="utf-8"))

    async def fetch():
        return parse_jwks(sample["jwks"])

    v = PassVerifier(KeyCache(fetch), clock=lambda: float(sample["now"]))
    pm = await v.verify(".".join(sample["member"]), "assistant")
    assert pm.kind == "member" and pm.sub == "m_alice" and pm.place == "pl_family-group"
    assert pm.read == {"family"} and pm.acts == {"calendar.write"}

    ps = await v.verify(".".join(sample["service"]), "summary")
    assert ps.kind == "service" and ps.place is None and ps.read == {"work"}

    pc = await v.verify(".".join(sample["canary"]), "gate")
    assert pc.kind == "canary" and pc.place is None and pc.read == {"family"}


def press(gate: Gate, **fields):
    base = {"bearer": SOURCE, "kind": "press", "read": [], "write": ["family"], "executor": "notes"}
    return gate.claims(**(base | fields))


async def test_press_pass(gate):
    p = await verifier(gate).verify(gate.sign(press(gate)), SOURCE)
    assert p.kind == "press" and p.executor == "notes" and p.place == "pl_test"
    assert p.read == frozenset() and not p.can_read(["family"])
    assert p.confirmation_key is not None
    member = await verifier(gate).verify(gate.sign(claims(gate)), SOURCE)
    assert member.executor is None


PRESS_BAD = {
    "no executor": lambda g: g.sign(press(g, executor=None)),
    "empty executor": lambda g: g.sign(press(g, executor="")),
    "reads": lambda g: g.sign(press(g, read=["family"])),
    "no place": lambda g: g.sign(press(g, place=None)),
    "member names executor": lambda g: g.sign(claims(g, executor="notes")),
    "service names executor": lambda g: g.sign(
        claims(g, kind="service", place=None, executor="notes")
    ),
}


@pytest.mark.parametrize("case", list(PRESS_BAD))
async def test_press_refused(gate, case):
    with pytest.raises(Denied):
        await verifier(gate).verify(PRESS_BAD[case](gate), SOURCE)
