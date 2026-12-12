"""JSON Schemas of the contracts: shipped in the package, used to check incoming bodies."""

from __future__ import annotations

import json
from datetime import date
from functools import cache
from pathlib import Path
from typing import Any

from jsonschema import Draft202012Validator


def contracts_root() -> Path:
    """``alterme/contracts`` in a built package, ``contracts/`` in the source tree."""
    packaged = Path(__file__).resolve().parent / "contracts"
    if packaged.is_dir():
        return packaged
    return Path(__file__).resolve().parents[4] / "contracts"


@cache
def _validator(path: Path) -> Draft202012Validator | None:
    if not path.is_file():
        return None
    schema = json.loads(path.read_text(encoding="utf-8"))
    return Draft202012Validator(schema)


def split_versioned(name: str) -> tuple[str, str, str]:
    """``raw.records.get.v1`` → (``raw``, ``records.get``, ``v1``)."""
    head, _, version = name.rpartition(".")
    first, _, rest = head.partition(".")
    return first, rest, version


def find(roots: list[Path], interface: str, version: str, name: str) -> Draft202012Validator | None:
    for root in [*roots, contracts_root()]:
        validator = _validator(root / interface / version / f"{name}.schema.json")
        if validator is not None:
            return validator
    return None


def valid_record(body: Any) -> bool:
    """The bundled schema checks UTC syntax. Also reject impossible calendar dates."""
    validator = find([], "raw", "v1", "record")
    if validator is None or not validator.is_valid(body):
        return False
    try:
        date.fromisoformat(body["at"][:10])
    except ValueError:
        return False
    return True


def errors(validator: Draft202012Validator, body: Any) -> list[str]:
    found = []
    for error in sorted(validator.iter_errors(body), key=lambda e: list(e.path)):
        where = "/".join(str(p) for p in error.path) or "(root)"
        found.append(f"{where}: {error.message}")
    return found
