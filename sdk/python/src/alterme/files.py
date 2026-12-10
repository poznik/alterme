"""Files through inbox buckets: the sender puts a file into ``in-<recipient>`` and sends
a reference; the recipient checks it and copies the file to its volume. Objects live
24 hours (``max_age`` of the bucket, set by the core) and are not deleted after the
copy: a redelivered event must still find its file.
"""

from __future__ import annotations

import asyncio
import base64
import hashlib
import io
import json
import os
import re
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any, BinaryIO

from nats.js.errors import NotFoundError

from . import ulid
from .errors import FileCorrupted

if TYPE_CHECKING:
    from .module import Module

BUCKET = re.compile(r"^in-[a-z0-9]+(-[a-z0-9]+)*$")
CONTENT_TYPE = re.compile(r"^[a-z]+/[a-z0-9.+-]+$")
SHA256 = re.compile(r"^[0-9a-f]{64}$")
CHUNK = 128 * 1024  # the chunk size of the object store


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
        if isinstance(data, bytes):
            return await self._put(bucket, key, io.BytesIO(data), content_type)
        if isinstance(data, (str, os.PathLike)):
            with open(data, "rb") as stream:
                return await self._put(bucket, key, stream, content_type)
        return await self._put(bucket, key, data, content_type)

    async def _put(self, bucket: str, key: str, data: BinaryIO, content_type: str) -> FileRef:
        """Chunks and then the meta record, as the object store lays them out.

        Not ``ObjectStore.put``: it first reads the meta of the name, and a sender may
        only write into someone else's bucket, never read it. The key is a new ULID,
        so there is nothing to replace.
        """
        js = self._module.js
        nuid = self._module.nc.new_inbox().rsplit(".", 1)[-1]
        chunks = f"$O.{bucket}.C.{nuid}"
        digest = hashlib.sha256()
        size = count = 0
        loop = asyncio.get_running_loop()
        while True:
            chunk = await loop.run_in_executor(None, data.read, CHUNK)
            if not chunk:
                break
            digest.update(chunk)
            await js.publish(chunks, chunk)
            size += len(chunk)
            count += 1
        info = {
            "name": key,
            "headers": {"Content-Type": [content_type]},
            "bucket": bucket,
            "nuid": nuid,
            "size": size,
            "chunks": count,
            "mtime": datetime.now(UTC).isoformat(),
            "digest": "SHA-256=" + base64.urlsafe_b64encode(digest.digest()).decode(),
        }
        meta = f"$O.{bucket}.M.{base64.urlsafe_b64encode(key.encode()).decode()}"
        await js.publish(meta, json.dumps(info).encode(), headers={"Nats-Rollup": "sub"})
        return FileRef(bucket, key, size, digest.hexdigest(), content_type)

    def _own(self, ref: FileRef) -> None:
        own = f"in-{self._module.instance.name}"
        if ref.bucket != own:
            raise PermissionError(f"only {own} can be read by this instance")

    async def _copy(self, ref: FileRef, output: BinaryIO) -> None:
        """Read the exact chunk subject from one metadata snapshot, without following links."""
        self._own(ref)
        store = await self._module.js.object_store(ref.bucket)
        try:
            info = await store.get_info(ref.key)
        except NotFoundError as exc:
            raise FileNotFoundError(ref.key) from exc
        if (
            info.is_link()
            or info.name != ref.key
            or info.bucket != ref.bucket
            or not isinstance(info.nuid, str)
            or not re.fullmatch(r"[A-Za-z0-9_-]+", info.nuid)
            or info.size != ref.size
            or _hex_digest(info.digest) != ref.sha256
        ):
            raise FileCorrupted("object does not match its reference")

        # Untrusted senders can understate size, omit chunks or replace metadata.
        # Fetch one message at a time so excess bytes cannot build up in a subscription.
        subject = f"$O.{ref.bucket}.C.{info.nuid}"
        digest = hashlib.sha256()
        seq = 1
        remaining = ref.size
        chunks = 0
        while remaining:
            try:
                msg = await self._module.js.get_msg(
                    f"OBJ_{ref.bucket}", seq=seq, subject=subject, next=True
                )
            except NotFoundError as exc:
                raise FileCorrupted("missing object chunk") from exc
            data = msg.data
            if not data or len(data) > remaining or msg.subject != subject or not msg.seq:
                raise FileCorrupted("invalid object chunk")
            output.write(data)
            digest.update(data)
            remaining -= len(data)
            seq = msg.seq + 1
            chunks += 1
        if chunks != info.chunks or digest.hexdigest() != ref.sha256:
            raise FileCorrupted("object chunks do not match the reference")

    async def read(self, ref: FileRef) -> bytes:
        """The whole file in memory: for small files."""
        with io.BytesIO() as output:
            await self._copy(ref, output)
            return output.getvalue()

    async def save(self, ref: FileRef, path: str | os.PathLike[str]) -> Path:
        """Copy the file to ``path`` (on the volume). A broken copy is removed."""
        target = Path(path)
        self._own(ref)
        partial = target.with_name(target.name + ".partial")
        try:
            with open(partial, "wb") as stream:
                await self._copy(ref, stream)
            os.replace(partial, target)
        except BaseException:
            partial.unlink(missing_ok=True)
            raise
        return target


__all__ = ["FileRef", "Files"]
