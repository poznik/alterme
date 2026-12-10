import json

import pytest

from alterme import ManifestMismatch, instance
from alterme.instance import Manifest

MANIFEST = {
    "manifest": 1,
    "id": "notes",
    "provides": {
        "events": ["notes.changed.v1"],
        "rpc": [{"interface": "notes.v1", "methods": ["records.get"]}],
    },
    "uses": {
        "rpc": [{"interface": "raw.v1", "methods": ["records.get"]}],
        "events": ["raw.stored.v1"],
    },
    "data": {"access": "pass"},
}


NOTES = ("notes.v1", "records.get")


def test_handlers_match():
    Manifest.from_dict(MANIFEST).check({NOTES}, {"raw.stored.v1"})


@pytest.mark.parametrize(
    ("rpc", "events", "problem"),
    [
        (
            {NOTES, ("other.v1", "x")},
            {"raw.stored.v1"},
            "@rpc other.v1 x is not in provides.rpc",
        ),
        (
            {NOTES, ("notes.v1", "records.put")},
            {"raw.stored.v1"},
            "@rpc notes.v1 records.put is not in provides.rpc",
        ),
        (set(), {"raw.stored.v1"}, "provides.rpc notes.v1 records.get has no @rpc"),
        ({NOTES}, set(), "uses.events raw.stored.v1 has no @event"),
        ({NOTES}, {"raw.stored.v1", "x.y.v1"}, "@event x.y.v1 is not in uses.events"),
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


def test_data_owner_requires_canary():
    owner_manifest = {**MANIFEST, "data": {"access": "none", "owner": True}}
    with pytest.raises(ManifestMismatch, match="@canary"):
        Manifest.from_dict(owner_manifest).check({NOTES}, {"raw.stored.v1"})
    Manifest.from_dict(owner_manifest).check({NOTES}, {"raw.stored.v1"}, has_canary=True)
