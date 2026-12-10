"""A writer to an inbox is not trusted to describe its chunks correctly."""

import asyncio
import base64
import hashlib
import json

import pytest

from alterme import FileCorrupted, FileRef, Module, ulid
from alterme.testing import run_module


@pytest.mark.parametrize("chunk", [None, b"too much", b"b"])
async def test_missing_oversized_or_changed_chunk(bus, server, tmp_path, chunk):
    bucket = await bus.inbox("receiver")
    key = ulid.new()
    digest = hashlib.sha256(b"a")
    meta = {
        "bucket": bucket,
        "name": key,
        "size": 1,
        "chunks": 1,
        "nuid": "test",
        "digest": "SHA-256=" + base64.urlsafe_b64encode(digest.digest()).decode(),
    }
    if chunk:
        await bus.js.publish(f"$O.{bucket}.C.test", chunk)
    path = base64.urlsafe_b64encode(key.encode()).decode()
    await bus.js.publish(f"$O.{bucket}.M.{path}", json.dumps(meta).encode())
    ref = FileRef(bucket, key, 1, digest.hexdigest(), "text/plain")
    target = tmp_path / "existing"
    target.write_bytes(b"keep")
    async with run_module(
        Module(), instance="receiver", manifest={"id": "receiver"}, server=server
    ) as app:
        async with asyncio.timeout(3):
            with pytest.raises(FileCorrupted):
                await app.files.read(ref)
            with pytest.raises(FileCorrupted):
                await app.files.save(ref, target)
        assert target.read_bytes() == b"keep"
        assert not (tmp_path / "existing.partial").exists()
