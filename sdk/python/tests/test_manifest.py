import json

import pytest

from alterme import ManifestMismatch, instance
from alterme.instance import Manifest

MANIFEST = {
    "manifest": 1,
    "id": "notes",
    "provides": {"events": ["notes.changed.v1"], "rpc": [{"interface": "notes.v1"}]},
    "uses": {
        "rpc": [{"interface": "raw.v1", "methods": ["records.get"]}],
        "events": ["raw.stored.v1"],
    },
    "data": {"access": "pass"},
}


def test_handlers_match():
    Manifest.from_dict(MANIFEST).check({"notes.v1"}, {"raw.stored.v1"})


@pytest.mark.parametrize(
    ("rpc", "events", "problem"),
    [
        ({"notes.v1", "other.v1"}, {"raw.stored.v1"}, "@rpc other.v1 is not in provides.rpc"),
        (set(), {"raw.stored.v1"}, "provides.rpc notes.v1 has no @rpc"),
        ({"notes.v1"}, set(), "uses.events raw.stored.v1 has no @event"),
        ({"notes.v1"}, {"raw.stored.v1", "x.y.v1"}, "@event x.y.v1 is not in uses.events"),
    ],
)
def test_mismatch(rpc, events, problem):
    with pytest.raises(ManifestMismatch, match=problem):
        Manifest.from_dict(MANIFEST).check(rpc, events)


def test_instance_files(tmp_path):
    (tmp_path / "instance.json").write_text(
        json.dumps({"instance": "notes", "nats_url": "nats://alterme-nats:4222", "contract": 1})
    )
    (tmp_path / "secrets").mkdir()
    (tmp_path / "secrets" / "api_hash").write_text("test-secret\n")
    inst = instance.load(tmp_path)
    assert inst.name == "notes"
    assert inst.read_config() == {}
    assert inst.secret("api_hash") == "test-secret"
    with pytest.raises(ValueError, match="secret"):
        inst.secret("../instance.json")


def test_unknown_contract(tmp_path):
    (tmp_path / "instance.json").write_text(
        json.dumps({"instance": "notes", "nats_url": "nats://x:4222", "contract": 2})
    )
    with pytest.raises(ValueError, match="contract"):
        instance.load(tmp_path)
