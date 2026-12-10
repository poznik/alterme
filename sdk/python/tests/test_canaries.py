"""Pass canaries: a correct sample module passes them all, broken ones are caught."""

import jwt
import pytest

from alterme import Module
from alterme.passes import PassVerifier
from alterme.testing import CanaryCall, CanaryRecord, PassCanaries, run_canary
from alterme.testing.canaries import CANARIES, CanaryFailure

MANIFEST = {
    "manifest": 1,
    "id": "notes",
    "provides": {
        "rpc": [{"interface": "notes.v1", "methods": ["records.get", "records.put", "pin"]}]
    },
    "data": {"access": "pass"},
}


class TrustingBearer(PassVerifier):
    """Broken: checks signature and time, but trusts the bearer written in the pass."""

    async def verify(self, token, source):
        claims = jwt.decode(token, options={"verify_signature": False}) if token else {}
        return await super().verify(token, claims.get("bearer", source))


def notes_app(mode: str = "correct") -> Module:
    """A tiny data module: records with spheres, read by pass, write, one action."""
    app = Module()
    records: dict[str, tuple[str, ...]] = {}
    app.state = records  # type: ignore[attr-defined]

    if mode == "no-bearer":
        app.passes = TrustingBearer(app.passes.keys)
    if mode == "no-expiry":
        app.passes = PassVerifier(app.passes.keys, leeway=10**9, max_lifetime=10**9)

    @app.rpc("notes.v1", "records.get", needs_pass=True)
    async def get(req):
        ids = [i for i in req.body["ids"] if i in records]
        if mode == "no-spheres":
            return {"ids": ids}  # Broken: gives out everything asked for.
        return {"ids": [i for i in ids if req.pass_.can_read(records[i])]}

    @app.rpc("notes.v1", "records.put", needs_pass=True)
    async def put(req):
        req.pass_.require_write(req.body["spheres"])
        return {}

    @app.rpc("notes.v1", "pin", needs_pass=True)
    async def pin(req):
        req.pass_.require_act("notes.pin")
        return {}

    return app


class NotesAdapter(PassCanaries):
    instance = "notes"
    act_name = "notes.pin"
    mode = "correct"

    def make_app(self) -> Module:
        return notes_app(self.mode)

    def manifest(self):
        return MANIFEST

    async def seed(self, app, records: list[CanaryRecord]) -> None:
        app.state.update({r.id: r.spheres for r in records})

    async def read(self, call: CanaryCall, ids: list[str]) -> list[str]:
        return (await call("notes.v1", "records.get", {"ids": ids}, instance=self.instance))["ids"]

    async def write(self, call: CanaryCall, spheres: list[str]) -> None:
        await call("notes.v1", "records.put", {"spheres": spheres}, instance=self.instance)

    async def act(self, call: CanaryCall) -> None:
        await call("notes.v1", "pin", {}, instance=self.instance)


class TestNotesCanaries(NotesAdapter):
    """What a module's own tests look like: the whole set runs as tests."""


class NoBearer(NotesAdapter):
    mode = "no-bearer"


class NoExpiry(NotesAdapter):
    mode = "no-expiry"


class NoSpheres(NotesAdapter):
    mode = "no-spheres"


@pytest.mark.parametrize(
    ("owner", "canary"),
    [
        (NoBearer, "foreign_bearer"),
        (NoExpiry, "expired"),
        (NoSpheres, "extra_sphere"),
    ],
)
async def test_broken_module_is_caught(server, owner, canary):
    with pytest.raises(CanaryFailure):
        await run_canary(owner(), canary, server)


async def test_broken_modules_pass_the_rest(server):
    """Each broken module fails only where it is broken: the canaries are precise."""
    caught = {}
    for owner in (NoBearer, NoExpiry, NoSpheres):
        caught[owner.__name__] = set()
        for name in CANARIES:
            try:
                await run_canary(owner(), name, server)
            except CanaryFailure:
                caught[owner.__name__].add(name)
    assert caught == {
        "NoBearer": {"foreign_bearer"},
        "NoExpiry": {"expired", "issued_in_future", "lives_too_long"},
        "NoSpheres": {"extra_sphere", "correct_pass"},
    }
