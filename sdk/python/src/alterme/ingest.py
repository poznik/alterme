"""Collector side of raw.v1 and pure checks for the receiving store."""

from __future__ import annotations

import hashlib
import json
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from time import monotonic
from typing import Any

from . import schemas, ulid
from .files import FileRef
from .module import Event, Module


@dataclass(frozen=True)
class SourceRule:
    key: str
    mode: str
    revision: int
    sphere: str | None
    expires_at: float
    _check: object = field(repr=False)

    def require_read(self, app: Module) -> str:
        """Check immediately before fetching data and again before publication."""
        if (
            self.mode != "read"
            or not self.sphere
            or app._source_checks.get(self.key) is not self._check
            or monotonic() >= self.expires_at
        ):
            raise PermissionError("a current read rule is required")
        return self.sphere


async def check_source(app: Module, key: str, kind: str, *, title: str | None = None) -> SourceRule:
    """A new check supersedes the last one, even if the request fails."""
    body = {"key": key, "kind": kind}
    if title is not None:
        body["title"] = title
    check = object()
    app._source_checks[key] = check
    start = monotonic()
    result = await app.call("raw.v1", "sources.check", body)
    return SourceRule(
        key,
        result["mode"],
        result["revision"],
        result.get("sphere"),
        start + result["ttl_seconds"],
        check,
    )


@dataclass(frozen=True)
class Message:
    at: str
    body: dict[str, Any]
    attachments: tuple[FileRef, ...] = ()
    deleted: bool = False
    kind: str = "message"


async def publish_message(
    app: Module,
    rule: SourceRule,
    *,
    event_id: str,
    external_id: str,
    external_version: str,
    load: Callable[[], Awaitable[Message]],
) -> str:
    """Load only after authorization. A stream ack does not advance the cursor."""
    if not ulid.PATTERN.fullmatch(event_id) or not external_id or not external_version:
        raise ValueError("invalid attempt or version identifier")
    rule.require_read(app)
    message = await load()
    record = {
        "source_key": rule.key,
        "revision": rule.revision,
        "external_id": external_id,
        "external_version": external_version,
        "kind": message.kind,
        "at": message.at,
        "body": message.body,
        "attachments": [ref.to_json() for ref in message.attachments],
    }
    if message.deleted:
        record["deleted"] = message.deleted
    if not schemas.valid_record(record):
        raise ValueError("invalid raw.record.v1")
    sphere = rule.require_read(app)
    return await app.publish("raw.record.v1", record, spheres=[sphere], event_id=event_id)


@dataclass(frozen=True)
class Receipt:
    status: str
    missing: tuple[int, ...] = ()

    @property
    def stored(self) -> bool:
        return self.status == "stored"


async def get_receipt(app: Module, event_id: str) -> Receipt:
    result = await app.call("raw.v1", "receipts.get", {"event_id": event_id})
    return Receipt(result["status"], tuple(result.get("missing", ())))


def accepts_record(event: Event, *, mode: str, revision: int, sphere: str | None) -> bool:
    """Recheck the current rule for (event.source, source_key) in the write transaction."""
    return (
        mode == "read"
        and sphere is not None
        and event.spheres == (sphere,)
        and event.body["revision"] == revision
    )


def version_key(event: Event) -> tuple[str, str, str, str]:
    body = event.body
    return event.source, body["source_key"], body["external_id"], body["external_version"]


def content_hash(event: Event) -> str:
    """Ignore transient file addresses and attempts, keeping attachment order."""
    body = event.body
    files = [
        [item["ref"][field] for field in ("size", "sha256", "content_type")]
        for item in body["attachments"]
    ]
    # A restored collector may observe the same deletion at a different time.
    # Normal messages always have a timestamp, so empty messages remain distinct.
    content = [body["kind"], None if body.get("deleted") else body["at"], body["body"], files]
    data = json.dumps(content, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    return hashlib.sha256(data.encode("utf-8")).hexdigest()
