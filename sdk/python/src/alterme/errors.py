"""Reply statuses as exceptions, and the other errors of the SDK."""

from __future__ import annotations

from typing import Any, ClassVar


class BusError(Exception):
    """An error reply: raise it from a handler, catch it around ``Module.call``."""

    status: ClassVar[str] = "internal"
    default_message: ClassVar[str] = "internal error"

    def __init__(
        self, message: str | None = None, *, code: str | None = None, details: Any = None
    ) -> None:
        self.message = message or self.default_message
        self.code = code or self.status
        self.details = details
        super().__init__(self.message)

    def body(self) -> dict[str, Any]:
        body: dict[str, Any] = {"code": self.code, "message": self.message}
        if self.details is not None:
            body["details"] = self.details
        return body

    def headers(self) -> dict[str, str]:
        return {"alter-status": self.status}


class BadRequest(BusError):
    status = "bad_request"
    default_message = "the request does not match its schema"


class Denied(BusError):
    """No pass, or it does not allow this. The reason goes to the log, never to the reply."""

    status = "denied"
    default_message = "access denied"

    def __init__(self, reason: str = "denied") -> None:
        super().__init__()
        self.reason = reason


class NotFound(BusError):
    status = "not_found"
    default_message = "not found"


class Conflict(BusError):
    status = "conflict"
    default_message = "the object has changed"


class Unavailable(BusError):
    status = "unavailable"
    default_message = "unavailable"

    def __init__(
        self,
        message: str | None = None,
        *,
        retry_after: int | None = None,
        code: str | None = None,
        details: Any = None,
    ) -> None:
        super().__init__(message, code=code, details=details)
        self.retry_after = retry_after

    def headers(self) -> dict[str, str]:
        headers = super().headers()
        if self.retry_after is not None:
            headers["retry-after"] = str(self.retry_after)
        return headers


class Timeout(BusError):
    status = "timeout"
    default_message = "timed out"


class Internal(BusError):
    status = "internal"
    default_message = "internal error"


STATUSES: dict[str, type[BusError]] = {
    cls.status: cls
    for cls in (BadRequest, Denied, NotFound, Conflict, Unavailable, Timeout, Internal)
}


def from_reply(status: str, body: Any, retry_after: str | None = None) -> BusError:
    """Rebuild the error a reply carries."""
    cls = STATUSES.get(status, Internal)
    message = body.get("message") if isinstance(body, dict) else None
    code = body.get("code") if isinstance(body, dict) else None
    details = body.get("details") if isinstance(body, dict) else None
    if cls is Denied:
        return Denied("reply")
    if cls is Unavailable:
        seconds = int(retry_after) if retry_after and retry_after.isdigit() else None
        return Unavailable(message, retry_after=seconds, code=code, details=details)
    if status not in STATUSES:
        return Internal(f"unknown reply status {status!r}")
    return cls(message, code=code, details=details)


class RestartRequired(Exception):
    """Raised by ``on_config``: the instance cannot apply new settings without a restart."""


class EnvelopeError(ValueError):
    """The message headers or body break the bus contract."""


class FileCorrupted(Exception):
    """A file in a bucket does not match its reference."""


class ManifestMismatch(Exception):
    """The handlers of the module do not match its manifest."""
