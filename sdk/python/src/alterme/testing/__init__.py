"""Helpers for testing modules and the SDK on a real bus: see docs/sdk-python.md.

The test NATS comes from ``tools/test-nats.sh up``. Tests find it through
``ALTERME_TEST_NATS`` and ``ALTERME_TEST_NATS_SEED``, or through the files the script
leaves in ``sdk/python/.test-nats``. Without a server bus tests are skipped; with
``ALTERME_REQUIRE_NATS=1`` they fail instead.
"""

from __future__ import annotations

import json
import os
import tempfile
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import nats
import yaml
from nats.aio.client import Client
from nats.js.api import (
    AckPolicy,
    ConsumerConfig,
    DeliverPolicy,
    ObjectStoreConfig,
    StorageType,
    StreamConfig,
)
from nats.js.client import JetStreamContext

from ..instance import Manifest
from ..module import MAX_DELIVER, Module, consumer_name
from .canaries import CanaryCall, CanaryRecord, PassCanaries, run_canary
from .gate import Gate

__all__ = [
    "Bus",
    "CanaryCall",
    "CanaryRecord",
    "Gate",
    "NatsServer",
    "NoTestNats",
    "PassCanaries",
    "connect",
    "nats_server",
    "run_canary",
    "run_module",
]

DEFAULT_DIR = Path(__file__).resolve().parents[3] / ".test-nats"

# Consumer parameters from docs/contracts/bus.md: the core will use the same.
ACK_WAIT = 30.0
MAX_ACK_PENDING = 64
INBOX_TTL = 24 * 3600.0


@dataclass(frozen=True)
class NatsServer:
    url: str
    seed: Path


class NoTestNats(Exception):
    """No test server; the caller skips or fails."""


def nats_server() -> NatsServer:
    """The test server, or ``NoTestNats``."""
    url = os.environ.get("ALTERME_TEST_NATS")
    seed = os.environ.get("ALTERME_TEST_NATS_SEED")
    if not url and (DEFAULT_DIR / "url").is_file():
        url = (DEFAULT_DIR / "url").read_text(encoding="utf-8").strip()
    if not seed and (DEFAULT_DIR / "user.seed").is_file():
        seed = str(DEFAULT_DIR / "user.seed")
    if not url or not seed:
        raise NoTestNats("no test NATS: run tools/test-nats.sh up")
    return NatsServer(url, Path(seed))


def require_nats() -> bool:
    return os.environ.get("ALTERME_REQUIRE_NATS") == "1"


async def connect(server: NatsServer, name: str = "alterme-test") -> Client:
    return await nats.connect(server.url, nkeys_seed=str(server.seed), name=name)


class Bus:
    """Streams, consumers and buckets made as the core will make them, cleaned up after."""

    def __init__(self, nc: Client) -> None:
        self.nc = nc
        self.js: JetStreamContext = nc.jetstream()

    async def reset(self) -> None:
        """Delete every stream: the test server belongs to the tests."""
        names = await self.js.streams_info()
        for info in names:
            if info.config.name:
                await self.js.delete_stream(info.config.name)

    async def stream(self, name: str, subjects: list[str]) -> None:
        await self.js.add_stream(
            StreamConfig(name=name, subjects=subjects, storage=StorageType.MEMORY)
        )

    async def events(self, event_type: str, stream: str | None = None) -> str:
        """A stream for one event type from every sender."""
        name = stream or event_type.replace(".", "_").replace("-", "_").upper()
        await self.stream(name, [f"evt.{event_type}.*"])
        return name

    async def dead_letters(self) -> None:
        await self.stream("DEAD_LETTER", ["evt.sys.dead-letter.v1.*"])

    async def consumer(
        self, stream: str, instance: str, event_type: str, *, ack_wait: float = ACK_WAIT
    ) -> str:
        name = consumer_name(instance, event_type)
        await self.js.add_consumer(
            stream,
            ConsumerConfig(
                durable_name=name,
                ack_policy=AckPolicy.EXPLICIT,
                ack_wait=ack_wait,
                max_deliver=MAX_DELIVER,
                max_ack_pending=MAX_ACK_PENDING,
                deliver_policy=DeliverPolicy.ALL,
                filter_subject=f"evt.{event_type}.*",
            ),
        )
        return name

    async def inbox(self, instance: str) -> str:
        bucket = f"in-{instance}"
        await self.js.create_object_store(
            bucket, config=ObjectStoreConfig(ttl=INBOX_TTL, storage=StorageType.FILE)
        )
        return bucket


def write_run_dir(
    folder: Path,
    *,
    instance: str,
    server: NatsServer,
    config: dict[str, Any] | None = None,
    secrets: dict[str, str] | None = None,
    timezone: str = "UTC",
) -> None:
    """Fill a folder the way the core fills /run/alterme."""
    folder.mkdir(parents=True, exist_ok=True)
    info = {"instance": instance, "nats_url": server.url, "contract": 1}
    (folder / "instance.json").write_text(json.dumps(info), encoding="utf-8")
    (folder / "nats.creds").write_text(server.seed.read_text(encoding="utf-8"), encoding="utf-8")
    (folder / "config.json").write_text(json.dumps(config or {}), encoding="utf-8")
    installation = json.dumps({"timezone": timezone})
    (folder / "installation.json").write_text(installation, encoding="utf-8")
    if secrets:
        (folder / "secrets").mkdir(exist_ok=True)
        for key, value in secrets.items():
            (folder / "secrets" / key).write_text(value, encoding="utf-8")


@asynccontextmanager
async def run_module(
    app: Module,
    *,
    instance: str,
    manifest: dict[str, Any] | Path,
    server: NatsServer | None = None,
    config: dict[str, Any] | None = None,
    secrets: dict[str, str] | None = None,
    grace: float = 5.0,
    timezone: str = "UTC",
) -> AsyncIterator[Module]:
    """Run a module in this process on the test NATS with a temporary /run/alterme."""
    srv = server or nats_server()
    with tempfile.TemporaryDirectory(prefix="alterme-run-") as tmp:
        run = Path(tmp) / "run"
        write_run_dir(
            run, instance=instance, server=srv, config=config, secrets=secrets, timezone=timezone
        )
        if isinstance(manifest, Path):
            parsed = Manifest.load(manifest)
        else:
            parsed = Manifest.from_dict(yaml.safe_load(yaml.safe_dump(manifest)))
        await app.start(run=run, manifest=parsed)
        try:
            yield app
        finally:
            await app.stop(grace=grace)
