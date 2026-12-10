#!/usr/bin/env python3
"""Build and validate a catalog index JSON from module YAML manifests."""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

import jsonschema
import referencing
import yaml

ROOT = Path(__file__).resolve().parent.parent
CATALOG_SCHEMA = ROOT / "contracts" / "catalog" / "v1" / "index.schema.json"
MANIFEST_SCHEMA = ROOT / "contracts" / "manifest" / "v1" / "manifest.schema.json"
DIGEST_RE = re.compile(r"@sha256:[0-9a-f]{64}$")


def load_validator() -> jsonschema.Draft202012Validator:
    cat_schema = json.loads(CATALOG_SCHEMA.read_text(encoding="utf-8"))
    man_schema = json.loads(MANIFEST_SCHEMA.read_text(encoding="utf-8"))
    registry = referencing.Registry().with_resources(
        [
            (cat_schema["$id"], referencing.Resource.from_contents(cat_schema)),
            (man_schema["$id"], referencing.Resource.from_contents(man_schema)),
            (
                "../../manifest/v1/manifest.schema.json",
                referencing.Resource.from_contents(man_schema),
            ),
        ]
    )
    return jsonschema.Draft202012Validator(cat_schema, registry=registry)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default=str(ROOT / "catalog" / "index.json"))
    ap.add_argument(
        "--entry",
        action="append",
        default=[],
        metavar="MANIFEST=IMAGE@sha256:...",
        help="manifest YAML paired with a digest-pinned image reference",
    )
    args = ap.parse_args()

    modules: list[dict[str, object]] = []
    seen: set[tuple[str, str]] = set()
    for item in args.entry:
        if "=" not in item:
            sys.exit(f"bad --entry {item!r}: expected MANIFEST=IMAGE@sha256:...")
        path_str, image = item.split("=", 1)
        if not DIGEST_RE.search(image):
            sys.exit(f"image {image!r} must carry @sha256:<64 hex>")
        data = yaml.safe_load(Path(path_str).read_text(encoding="utf-8"))
        if not isinstance(data, dict):
            sys.exit(f"{path_str}: manifest must be a YAML mapping")
        data["image"] = image
        key = (str(data.get("id", "")), str(data.get("version", "")))
        if key in seen:
            sys.exit(f"duplicate module {key[0]}@{key[1]}")
        seen.add(key)
        modules.append(data)

    index = {"catalog": 1, "modules": modules}
    load_validator().validate(index)

    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(index, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
