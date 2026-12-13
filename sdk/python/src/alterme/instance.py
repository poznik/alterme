"""What the core gives an instance: files in /run/alterme and the manifest in the image."""

from __future__ import annotations

import json
import os
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

import yaml

from .envelope import INSTANCE
from .errors import ManifestMismatch

CONTRACT = 1
DEFAULT_RUN = Path("/run/alterme")
DEFAULT_MANIFEST = Path("/alterme/manifest.yaml")


def run_dir() -> Path:
    return Path(os.environ.get("ALTERME_RUN", DEFAULT_RUN))


def manifest_path() -> Path:
    return Path(os.environ.get("ALTERME_MANIFEST", DEFAULT_MANIFEST))


@dataclass(frozen=True)
class Instance:
    name: str
    nats_url: str
    contract: int
    run: Path

    @property
    def creds(self) -> Path:
        return self.run / "nats.creds"

    @property
    def config_file(self) -> Path:
        return self.run / "config.json"

    def read_config(self) -> dict[str, Any]:
        if not self.config_file.exists():
            return {}
        data = json.loads(self.config_file.read_text(encoding="utf-8"))
        if not isinstance(data, dict):
            raise ValueError("config.json is not an object")
        return data

    def read_timezone(self) -> ZoneInfo:
        """The installation timezone from installation.json (decision 119).

        A core without the file predates the setting: its modules work in UTC.
        """
        path = self.run / "installation.json"
        if not path.exists():
            return ZoneInfo("UTC")
        data = json.loads(path.read_text(encoding="utf-8"))
        name = data.get("timezone") if isinstance(data, dict) else None
        if not isinstance(name, str) or not name or name.startswith(("+", "-")):
            raise ValueError("installation.json: bad timezone")
        try:
            return ZoneInfo(name)
        except (ZoneInfoNotFoundError, ValueError) as exc:
            raise ValueError("installation.json: unknown timezone") from exc

    def secret(self, key: str) -> str:
        """A secret by its manifest key; secrets are files, never environment variables."""
        if "/" in key or "\\" in key or key.startswith("."):
            raise ValueError(f"bad secret key {key!r}")
        return (self.run / "secrets" / key).read_text(encoding="utf-8").rstrip("\n")

    def database(self) -> dict[str, Any]:
        return dict(json.loads((self.run / "db.json").read_text(encoding="utf-8")))


def load(run: Path | None = None) -> Instance:
    folder = run or run_dir()
    data = json.loads((folder / "instance.json").read_text(encoding="utf-8"))
    name = data.get("instance")
    if not isinstance(name, str) or not INSTANCE.match(name):
        raise ValueError("instance.json: bad instance name")
    if data.get("contract") != CONTRACT:
        raise ValueError(f"instance.json: contract {data.get('contract')!r}, SDK knows {CONTRACT}")
    url = data.get("nats_url")
    if not isinstance(url, str) or not url.startswith(("nats://", "tls://")):
        raise ValueError("instance.json: bad nats_url")
    return Instance(name=name, nats_url=url, contract=CONTRACT, run=folder)


@dataclass(frozen=True)
class Manifest:
    id: str
    access: str
    owner: bool = False
    provides_events: frozenset[str] = frozenset()
    provides_rpc: frozenset[tuple[str, str]] = frozenset()  # (interface, method)
    uses_events: frozenset[str] = frozenset()
    uses_rpc: dict[str, frozenset[str]] = field(default_factory=dict)
    llm_operations: frozenset[str] = frozenset()
    llm_jobs: frozenset[str] = frozenset()

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> Manifest:
        provides = data.get("provides") or {}
        uses = data.get("uses") or {}
        data_sec = data.get("data") or {}
        return cls(
            id=str(data["id"]),
            access=str(data_sec.get("access", "none")),
            owner=bool(data_sec.get("owner", False)),
            provides_events=frozenset(provides.get("events") or []),
            provides_rpc=frozenset(
                (item["interface"], method)
                for item in provides.get("rpc") or []
                for method in item.get("methods") or []
            ),
            uses_events=frozenset(uses.get("events") or []),
            uses_rpc={
                item["interface"]: frozenset(item.get("methods") or [])
                for item in uses.get("rpc") or []
            },
            llm_operations=frozenset(
                item["op"]
                for item in uses.get("ai") or []
                if item["kind"] == "llm" and item.get("mode", "sync") == "sync"
            ),
            llm_jobs=frozenset(
                item["op"]
                for item in uses.get("ai") or []
                if item["kind"] == "llm" and item.get("mode") == "job"
            ),
        )

    @classmethod
    def load(cls, path: Path | None = None) -> Manifest:
        data = yaml.safe_load((path or manifest_path()).read_text(encoding="utf-8"))
        if not isinstance(data, dict):
            raise ValueError("manifest is not a mapping")
        return cls.from_dict(data)

    def check(
        self,
        rpc_methods: set[tuple[str, str]],
        event_types: set[str],
        *,
        has_canary: bool = False,
    ) -> None:
        """Handlers and manifest must match both ways: otherwise NATS would quietly refuse.

        ``rpc_methods`` holds (interface, method) pairs of the ``@rpc`` handlers.
        """
        found = []
        found += [
            f"@rpc {i} {m} is not in provides.rpc"
            for i, m in sorted(rpc_methods - self.provides_rpc)
        ]
        found += [
            f"provides.rpc {i} {m} has no @rpc" for i, m in sorted(self.provides_rpc - rpc_methods)
        ]
        found += [
            f"@event {t} is not in uses.events" for t in sorted(event_types - self.uses_events)
        ]
        found += [f"uses.events {t} has no @event" for t in sorted(self.uses_events - event_types)]
        if self.owner and not has_canary:
            found.append("data.owner is true but @canary is not registered")
        if found:
            raise ManifestMismatch("; ".join(found))
