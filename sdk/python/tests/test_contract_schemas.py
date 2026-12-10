"""Every contract schema accepts its valid examples and rejects its invalid ones."""

import json
from pathlib import Path

import pytest
import yaml
from jsonschema import Draft202012Validator

CONTRACTS = Path(__file__).resolve().parents[3] / "contracts"
SCHEMAS = sorted(CONTRACTS.glob("*/v*/*.schema.json"))


def _load(path: Path):
    text = path.read_text(encoding="utf-8")
    return yaml.safe_load(text) if path.suffix in {".yaml", ".yml"} else json.loads(text)


def _examples(schema: Path, kind: str) -> list[Path]:
    name = schema.name.removesuffix(".schema.json")
    folder = schema.parent / "examples" / name / kind
    return sorted(p for p in folder.glob("*") if p.suffix in {".json", ".yaml", ".yml"})


def _cases(kind: str):
    return [
        pytest.param(schema, example, id=f"{schema.relative_to(CONTRACTS)}::{example.name}")
        for schema in SCHEMAS
        for example in _examples(schema, kind)
    ]


def test_schemas_found():
    assert SCHEMAS, f"no schemas under {CONTRACTS}"


@pytest.mark.parametrize("schema", SCHEMAS, ids=lambda p: str(p.relative_to(CONTRACTS)))
def test_schema_is_valid_and_has_examples(schema: Path):
    Draft202012Validator.check_schema(_load(schema))
    assert _examples(schema, "valid"), "needs at least one valid example"
    assert _examples(schema, "invalid"), "needs at least one invalid example"


@pytest.mark.parametrize(("schema", "example"), _cases("valid"))
def test_valid_example_passes(schema: Path, example: Path):
    validator = Draft202012Validator(_load(schema))
    errors = [e.message for e in validator.iter_errors(_load(example))]
    assert not errors


@pytest.mark.parametrize(("schema", "example"), _cases("invalid"))
def test_invalid_example_fails(schema: Path, example: Path):
    validator = Draft202012Validator(_load(schema))
    assert not validator.is_valid(_load(example))
