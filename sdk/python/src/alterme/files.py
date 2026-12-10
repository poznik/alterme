"""Files through inbox buckets: the sender puts a file into ``in-<recipient>`` and sends
a reference; the recipient checks it and copies the file to its volume. Objects live
24 hours (``max_age`` of the bucket, set by the core) and are not deleted after the
copy: a redelivered event must still find its file.
"""

from __future__ import annotations

import base64
import os
import re
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any, BinaryIO

from nats.js.api import ObjectMeta
from nats.js.errors import DigestMismatchError, NotFoundError

from . import ulid
from .errors import FileCorrupted

if TYPE_CHECKING:
    from .module import Module

BUCKET = re.compile(r"^in-[a-z0-9]+(-[a-z0-9]+)*$")
CONTENT_TYPE = re.compile(r"^[a-z]+/[a-z0-9.+-]+$")
SHA256 = re.compile(r"^[0-9a-f]{64}$")


@dataclass(frozen=True)
class FileRef:
    bucket: str
    key: str
    size: int
    sha256: str
    content_type: str

    def to_json(self) -> dict[str, Any]:
        """``{"ref": {...}}`` as in ``contracts/bus/v1/file-ref.schema.json``."""
        return {
            "ref": {
                "bucket": self.bucket,
                "key": self.key,
                "size": self.size,
                "sha256": self.sha256,
                "content_type": self.content_type,
            }
        }

    @classmethod
    def from_json(cls, data: dict[str, Any]) -> FileRef:
        ref = data.get("ref", data)
        result = cls(
            bucket=str(ref["bucket"]),
            key=str(ref["key"]),
            size=int(ref["size"]),
            sha256=str(ref["sha256"]),
            content_type=str(ref["content_type"]),
        )
        if not (
            BUCKET.match(result.bucket)
            and ulid.is_valid(result.key)
            and result.size >= 0
            and SHA256.match(result.sha256)
            and CONTENT_TYPE.match(result.content_type)
        ):
            raise ValueError("bad file reference")
        return result


def _hex_digest(digest: str | None) -> str:
    """``SHA-256=<base64url>`` of the object store → hex."""
    if not digest or not digest.startswith("SHA-256="):
        raise FileCorrupted("object has no SHA-256 digest")
    value = digest.removeprefix("SHA-256=")
    return base64.urlsafe_b64decode(value + "=" * (-len(value) % 4)).hex()


class Files:
    def __init__(self, module: Module) -> None:
        self._module = module

    async def put(
        self,
        bucket: str,
        data: bytes | str | os.PathLike[str] | BinaryIO,
        *,
        content_type: str,
    ) -> FileRef:
        """Put a file into the inbox bucket of the recipient. ``str`` is a path."""
        if not BUCKET.match(bucket):
            raise ValueError(f"not an inbox bucket: {bucket!r}")
        if not CONTENT_TYPE.match(content_type):
            raise ValueError(f"bad content type {content_type!r}")
        key = ulid.new()
        store = await self._module.js.object_store(bucket)
        meta = ObjectMeta(name=key, headers={"Content-Type": content_type})
        if isinstance(data, bytes):
            info = await store.put(key, data, meta=meta)
        elif isinstance(data, (str, os.PathLike)):
            with open(data, "rb") as stream:
                info = await store.put(key, stream, meta=meta)
        else:
            info = await store.put(key, data, meta=meta)  # type: ignore[arg-type]
        return FileRef(bucket, key, int(info.size or 0), _hex_digest(info.digest), content_type)

    def _own(self, ref: FileRef) -> None:
        own = f"in-{self._module.instance.name}"
        if ref.bucket != own:
            raise PermissionError(f"only {own} can be read by this instance")

    async def _checked_store(self, ref: FileRef) -> Any:
        self._own(ref)
        store = await self._module.js.object_store(ref.bucket)
        try:
            info = await store.get_info(ref.key)
        except NotFoundError as exc:
            raise FileNotFoundError(ref.key) from exc
        if int(info.size or 0) != ref.size or _hex_digest(info.digest) != ref.sha256:
            raise FileCorrupted("object does not match its reference")
        return store

    async def read(self, ref: FileRef) -> bytes:
        """The whole file in memory: for small files."""
        store = await self._checked_store(ref)
        try:
            result = await store.get(ref.key)
        except DigestMismatchError as exc:
            raise FileCorrupted("object chunks do not match the digest") from exc
        data = bytes(result.data or b"")
        if len(data) != ref.size:
            raise FileCorrupted("object size does not match its reference")
        return data

    async def save(self, ref: FileRef, path: str | os.PathLike[str]) -> Path:
        """Copy the file to ``path`` (on the volume). A broken copy is removed."""
        target = Path(path)
        store = await self._checked_store(ref)
        partial = target.with_name(target.name + ".partial")
        try:
            with open(partial, "wb") as stream:
                await store.get(ref.key, writeinto=stream)
            if partial.stat().st_size != ref.size:
                raise FileCorrupted("object size does not match its reference")
            os.replace(partial, target)
        except DigestMismatchError as exc:
            partial.unlink(missing_ok=True)
            raise FileCorrupted("object chunks do not match the digest") from exc
        except BaseException:
            partial.unlink(missing_ok=True)
            raise
        return target


__all__ = ["FileRef", "Files"]
