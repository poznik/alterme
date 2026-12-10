"""SDK for AlterMe modules: see docs/sdk-python.md."""

from importlib.metadata import PackageNotFoundError, version

from .errors import (
    BadRequest,
    BusError,
    Conflict,
    Denied,
    EnvelopeError,
    FileCorrupted,
    Internal,
    ManifestMismatch,
    NotFound,
    RestartRequired,
    Timeout,
    Unavailable,
)
from .files import FileRef
from .module import Event, Module, Request
from .passes import IssuedPass, Pass

try:
    __version__ = version("alterme-sdk")
except PackageNotFoundError:  # running from a source tree without installation
    __version__ = "0.0.0"

__all__ = [
    "BadRequest",
    "BusError",
    "Conflict",
    "Denied",
    "EnvelopeError",
    "Event",
    "FileCorrupted",
    "FileRef",
    "Internal",
    "IssuedPass",
    "ManifestMismatch",
    "Module",
    "NotFound",
    "Pass",
    "Request",
    "RestartRequired",
    "Timeout",
    "Unavailable",
    "__version__",
]
