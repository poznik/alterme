"""The bus envelope: CloudEvents 1.0 in binary mode over NATS headers.

The checks follow ``contracts/bus/v1/envelope.schema.json``; a test keeps them equal.
"""

from __future__ import annotations

import json
import re
from collections.abc import Iterable, Mapping
from dataclasses import dataclass
from datetime import UTC, datetime
from typing import Any

from . import trace, ulid
from .errors import EnvelopeError

MAX_BODY = 256 * 1024

SPECVERSION = "ce-specversion"
ID = "ce-id"
SOURCE = "ce-source"
TYPE = "ce-type"
TIME = "ce-time"
SUBJECT = "ce-subject"
DATASCHEMA = "ce-dataschema"
CONTENT_TYPE = "content-type"
SPHERES = "ce-alterspheres"
PASS = "ce-alterpass"  # noqa: S105 - a header name
SIGNATURE = "ce-altersig"
TRACEPARENT = "traceparent"
MSG_ID = "Nats-Msg-Id"

REQUIRED = (SPECVERSION, ID, SOURCE, TYPE, TIME, CONTENT_TYPE, TRACEPARENT)
KNOWN = {*REQUIRED, SUBJECT, DATASCHEMA, SPHERES, PASS, SIGNATURE, MSG_ID}

NAME = r"[a-z0-9]+(-[a-z0-9]+)*"
INSTANCE = re.compile(rf"^{NAME}$")
SOURCE_RE = re.compile(rf"^alterme://({NAME})$")
TYPE_RE = re.compile(rf"^{NAME}(\.{NAME})+\.v[1-9][0-9]*$")
TIME_RE = re.compile(r"^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$")
SPHERES_RE = re.compile(rf"^{NAME}(,{NAME})*$")
SPHERE_RE = re.compile(rf"^{NAME}$")
PASS_RE = re.compile(r"^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$")
URI_RE = re.compile(r"^[A-Za-z][A-Za-z0-9+.-]*:\S+$")


@dataclass(frozen=True)
class Envelope:
    id: str
    source: str
    type: str
    time: str
    traceparent: trace.TraceParent
    subject: str | None = None
    dataschema: str | None = None
    spheres: tuple[str, ...] = ()
    pass_token: str | None = None

    @property
    def instance(self) -> str:
        """The sending instance: ``ce-source`` without ``alterme://``."""
        return self.source.removeprefix("alterme://")


def now() -> str:
    """UTC time with milliseconds, as the bus wants it."""
    stamp = datetime.now(UTC)
    return stamp.strftime("%Y-%m-%dT%H:%M:%S.") + f"{stamp.microsecond // 1000:03d}Z"


def build(
    *,
    instance: str,
    type: str,
    spheres: Iterable[str] | None = None,
    subject: str | None = None,
    pass_token: str | None = None,
    dataschema: str | None = None,
    msg_id: bool = False,
    id: str | None = None,
) -> dict[str, str]:
    """Headers of a new message sent by ``instance``."""
    if not INSTANCE.match(instance):
        raise ValueError(f"bad instance name {instance!r}")
    if not TYPE_RE.match(type):
        raise ValueError(f"bad message type {type!r}")
    message_id = id or ulid.new()
    headers = {
        SPECVERSION: "1.0",
        ID: message_id,
        SOURCE: f"alterme://{instance}",
        TYPE: type,
        TIME: now(),
        CONTENT_TYPE: "application/json",
        TRACEPARENT: trace.outgoing().header(),
    }
    if subject is not None:
        if not 1 <= len(subject) <= 256:
            raise ValueError("subject must be 1 to 256 characters")
        headers[SUBJECT] = subject
    if dataschema is not None:
        headers[DATASCHEMA] = dataschema
    if spheres is not None:
        values = sorted(set(spheres))
        if values:
            if not all(SPHERE_RE.match(s) for s in values):
                raise ValueError(f"bad sphere in {values!r}")
            headers[SPHERES] = ",".join(values)
    if pass_token is not None:
        if not PASS_RE.match(pass_token):
            raise ValueError("a pass is a compact JWS")
        headers[PASS] = pass_token
    if msg_id:
        headers[MSG_ID] = message_id
    return headers


def problems(
    headers: Mapping[str, str] | None, *, check_signature_format: bool = True
) -> list[str]:
    """Everything wrong with these headers; empty when they are a valid envelope.

    Unknown headers are wrong, as in the schema; server headers ``Nats-*`` are skipped.
    """
    h = dict(headers or {})
    found = [f"missing {name}" for name in REQUIRED if name not in h]
    for name in h:
        if name not in KNOWN and not name.startswith("Nats-"):
            found.append(f"unknown header {name}")
    checks = {
        SPECVERSION: lambda v: v == "1.0",
        ID: ulid.is_valid,
        SOURCE: lambda v: bool(SOURCE_RE.match(v)) and len(v) <= 64,
        TYPE: lambda v: bool(TYPE_RE.match(v)),
        TIME: lambda v: bool(TIME_RE.match(v)),
        SUBJECT: lambda v: 1 <= len(v) <= 256,
        DATASCHEMA: lambda v: bool(URI_RE.match(v)),
        CONTENT_TYPE: lambda v: v == "application/json",
        SPHERES: lambda v: bool(SPHERES_RE.match(v)),
        PASS: lambda v: bool(PASS_RE.match(v)),
        TRACEPARENT: lambda v: bool(trace.PATTERN.match(v)),
        MSG_ID: ulid.is_valid,
    }
    for name, ok in checks.items():
        if name in h and not ok(h[name]):
            found.append(f"bad {name}")
    if SIGNATURE in h and PASS not in h:
        found.append(f"{SIGNATURE} requires {PASS}")
    if check_signature_format and PASS in h:
        if SIGNATURE not in h:
            found.append(f"missing {SIGNATURE}")
        elif not re.fullmatch(r"[A-Za-z0-9_-]{86}", h[SIGNATURE]):
            found.append(f"bad {SIGNATURE}")
    return found


def parse(headers: Mapping[str, str] | None, *, check_signature_format: bool = True) -> Envelope:
    """Check the headers of a received message and return its envelope."""
    found = problems(headers, check_signature_format=check_signature_format)
    if found:
        raise EnvelopeError("; ".join(found))
    h = dict(headers or {})
    tp = trace.parse(h[TRACEPARENT]) or trace.new_root()
    spheres = tuple(h[SPHERES].split(",")) if SPHERES in h else ()
    return Envelope(
        id=h[ID],
        source=h[SOURCE],
        type=h[TYPE],
        time=h[TIME],
        traceparent=tp,
        subject=h.get(SUBJECT),
        dataschema=h.get(DATASCHEMA),
        spheres=spheres,
        pass_token=h.get(PASS),
    )


def encode_body(body: Any) -> bytes:
    data = json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode()
    if len(data) > MAX_BODY:
        raise ValueError(f"body is {len(data)} bytes, over 256 KiB: send a file instead")
    return data


def decode_body(data: bytes) -> Any:
    if not data:
        return None
    try:
        return json.loads(data)
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise EnvelopeError("body is not JSON in UTF-8") from exc
