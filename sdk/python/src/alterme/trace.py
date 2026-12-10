"""W3C Trace Context: the trace of the message being handled, kept in a context var."""

from __future__ import annotations

import re
import secrets
from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass

PATTERN = re.compile(r"^00-([0-9a-f]{32})-([0-9a-f]{16})-([0-9a-f]{2})$")


@dataclass(frozen=True)
class TraceParent:
    trace_id: str
    span_id: str
    flags: str = "01"

    def header(self) -> str:
        return f"00-{self.trace_id}-{self.span_id}-{self.flags}"

    def child(self) -> TraceParent:
        """The same trace with a new span: for a message sent while handling this one."""
        return TraceParent(self.trace_id, _span_id(), self.flags)


_current: ContextVar[TraceParent | None] = ContextVar("alterme_trace", default=None)


def _span_id() -> str:
    while True:
        value = secrets.token_hex(8)
        if value != "0" * 16:
            return value


def new_root() -> TraceParent:
    while True:
        trace_id = secrets.token_hex(16)
        if trace_id != "0" * 32:
            return TraceParent(trace_id, _span_id())


def parse(header: str | None) -> TraceParent | None:
    if not header:
        return None
    match = PATTERN.match(header)
    if not match or match[1] == "0" * 32 or match[2] == "0" * 16:
        return None
    return TraceParent(match[1], match[2], match[3])


def current() -> TraceParent | None:
    return _current.get()


def current_trace_id() -> str | None:
    tp = _current.get()
    return tp.trace_id if tp else None


def outgoing() -> TraceParent:
    """The traceparent for a message sent now: a child of the current one or a new root."""
    tp = _current.get()
    return tp.child() if tp else new_root()


@contextmanager
def use(tp: TraceParent | None) -> Iterator[None]:
    token = _current.set(tp)
    try:
        yield
    finally:
        _current.reset(token)
