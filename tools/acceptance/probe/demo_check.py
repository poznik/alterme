"""Step 7 checks using the probe-a account and the same SDK as a module."""

# ruff: noqa: S101

from __future__ import annotations

import asyncio
import hashlib
import json
import secrets
from collections import defaultdict
from dataclasses import replace
from typing import Any

import nkeys

from alterme import BadRequest, Denied, Event, FileRef, IssuedPass, Module, Request, envelope, ulid
from alterme.proof import sign_request

CREATED = "demo.created.v1"
UPDATED = "demo.updated.v1"
RELEASE = "audit.release.v1"
VERSIONS = {"demo-v10": "1.0.0", "demo-v11": "1.1.0", "demo-v20": "2.0.0"}
ATTACHMENT = b"demo attachment fixture\x00\xff\n"
TEXT = "demo private note fixture"
UPDATED_TEXT = "demo private update fixture"
SPHERES = ["family", "work"]
TAGS = ["fixture", "updated"]


def register(app: Module) -> None:
    events: dict[tuple[str, str], asyncio.Queue[Event]] = defaultdict(asyncio.Queue)

    @app.event(CREATED)
    @app.event(UPDATED)
    @app.event(RELEASE)
    async def record(ev: Event) -> None:
        if ev.source in VERSIONS or ev.source == "demo-up":
            events[ev.source, ev.type].put_nowait(ev)

    async def expect_event(target: str, event_type: str, key: str, body: dict[str, Any]) -> Event:
        queue = events[target, event_type]
        async with asyncio.timeout(5):
            while True:
                event = await queue.get()
                if event.body.get(key) == body[key]:
                    assert event.body == body, (event_type, event.body, body)
                    return event

    async def expect_audit(target: str, pass_: IssuedPass, *, denied: bool) -> None:
        verified = await app.passes.verify(pass_.token, app.instance.name)
        event = await expect_event(
            target,
            RELEASE,
            "jti",
            {
                "jti": verified.jti,
                "method": "demo.v1.notes.get",
                "released": int(not denied),
                "denied": int(denied),
            },
        )
        assert type(event.body["released"]) is type(event.body["denied"]) is int, event.body

    async def denied_reply(
        target: str, method: str, body: dict[str, Any], pass_: IssuedPass | None
    ) -> dict[str, Any]:
        # Compare the real refusal body. Module.call normalizes Denied replies.
        headers = envelope.build(
            instance=app.instance.name,
            type=f"demo.{method}.v1",
            pass_token=pass_.token if pass_ else None,
        )
        subject = f"rpc.demo.v1.{method}.{target}"
        data = envelope.encode_body(body)
        if pass_:
            headers["ce-altersig"] = sign_request(
                app.instance.creds.read_bytes().strip(), subject, headers, data
            )
        reply = await app.nc.request(subject, data, headers=headers, timeout=5)
        data = json.loads(reply.data)
        assert reply.headers.get("alter-status") == "denied", (target, method, data)
        return data

    async def signed_update(target: str, body: dict[str, Any], pass_: IssuedPass) -> None:
        # Correct bearer, reply prefix and a real pass, but a different NKey.
        subject = f"rpc.demo.v1.notes.update.{target}"
        headers = envelope.build(
            instance=app.instance.name, type="demo.notes.update.v1", pass_token=pass_.token
        )
        data = envelope.encode_body(body)

        async def send(payload: bytes, status: str) -> None:
            reply = await app.nc.request(subject, payload, headers=headers, timeout=5)
            assert reply.headers.get("alter-status") == status, (status, reply.data)
            if status == "ok":
                assert json.loads(reply.data) == {"id": body["id"]}

        await send(data, "denied")
        other = nkeys.encode_seed(secrets.token_bytes(32), nkeys.PREFIX_BYTE_USER)
        headers["ce-altersig"] = sign_request(other, subject, headers, data)
        await send(data, "denied")
        headers["ce-altersig"] = sign_request(
            app.instance.creds.read_bytes().strip(), subject, headers, data
        )
        await send(envelope.encode_body({**body, "text": "tampered"}), "denied")
        await send(data, "ok")
        await send(data, "conflict")

    async def get_note(
        target: str,
        version: str,
        note: str,
        pass_: IssuedPass,
        *,
        updated: bool,
        expect_tags: list[str] | None = None,
    ) -> FileRef:
        body = await app.call("demo.v1", "notes.get", {"id": note}, instance=target, pass_=pass_)
        assert body["id"] == note and body["text"] == (UPDATED_TEXT if updated else TEXT), body
        assert sorted(body["spheres"]) == SPHERES, body
        if version == "1.0.0":
            assert "tags" not in body, body
        else:
            want_tags = (
                expect_tags if expect_tags is not None else (TAGS if updated else ["fixture"])
            )
            assert body["tags"] == want_tags, body
        assert set(body["attachment"]) == {"ref"}, body
        out_ref = FileRef.from_json(body["attachment"])
        assert out_ref.bucket == f"in-{app.instance.name}", out_ref
        assert out_ref.size == len(ATTACHMENT), out_ref
        assert out_ref.sha256 == hashlib.sha256(ATTACHMENT).hexdigest(), out_ref
        assert out_ref.content_type == "application/octet-stream", out_ref
        assert await app.files.read(out_ref) == ATTACHMENT
        await expect_audit(target, pass_, denied=False)
        return out_ref

    @app.rpc("probe.v1", "demo.check")
    async def check(req: Request) -> dict[str, Any]:
        if req.source != app.instance.name:
            raise Denied("test driver is restricted to this instance")
        target = req.body["target"]
        version = str(req.body.get("version") or VERSIONS[target])
        full = await app.passes.issue("pl_demo_full", "m_demo")
        all_spheres = frozenset(SPHERES)
        assert full.read == full.write == all_spheres
        if "saved" in req.body:
            saved = req.body["saved"]
            ref = await get_note(
                target,
                version,
                saved["id"],
                full,
                updated=True,
                expect_tags=saved.get("tags"),
            )
            assert ref.key != saved["attachment_key"], ref
            return {"id": saved["id"], "attachment_key": ref.key}

        blob = await app.files.put(
            f"in-{target}", ATTACHMENT, content_type="application/octet-stream"
        )
        create = {"text": TEXT, "spheres": SPHERES, "attachment": blob.to_json()}
        if version != "1.0.0":
            create["tags"] = ["fixture"]
        result = await app.call("demo.v1", "notes.create", create, instance=target, pass_=full)
        note = result["id"]
        assert ulid.is_valid(note), result
        await expect_event(target, CREATED, "id", {"id": note})

        if version == "2.0.0":
            only_read = await app.passes.issue("pl_demo_full", "m_bob")
            only_write = await app.passes.issue("pl_demo_blind", "m_demo")
            family = frozenset({"family"})
            assert only_read.read == only_write.write == all_spheres
            assert only_read.write == only_write.read == family
            update = {"id": note, "text": "refused update fixture"}

            for pass_ in (only_read, only_write):
                await denied_reply(target, "notes.update", update, pass_)
            await denied_reply(target, "notes.create", create, only_read)
            await denied_reply(target, "notes.update", update, None)
            await denied_reply(target, "notes.create", create, None)
            await denied_reply(target, "notes.get", {"id": note}, None)
            foreign = await denied_reply(target, "notes.get", {"id": note}, only_write)
            await expect_audit(target, only_write, denied=True)
            missing = await denied_reply(target, "notes.get", {"id": ulid.new()}, only_write)
            await expect_audit(target, only_write, denied=True)
            assert foreign == missing == {"code": "denied", "message": "access denied"}

            corrupt = replace(blob, sha256="0" * 64)
            try:
                await app.call(
                    "demo.v1",
                    "notes.create",
                    {**create, "attachment": corrupt.to_json()},
                    instance=target,
                    pass_=full,
                )
            except BadRequest:
                pass
            else:
                raise AssertionError("note with an incorrect attachment checksum was accepted")

        first_ref = await get_note(target, version, note, full, updated=False)
        assert first_ref.key != blob.key, first_ref
        update = {"id": note, "text": UPDATED_TEXT}
        if version != "1.0.0":
            update["tags"] = TAGS
        if version == "2.0.0":
            await signed_update(target, update, full)
            await expect_event(target, UPDATED, "id", {"id": note})
        else:
            result = await app.call("demo.v1", "notes.update", update, instance=target, pass_=full)
            assert result == {"id": note}, result
        ref = await get_note(target, version, note, full, updated=True)
        assert ref.key not in (blob.key, first_ref.key), ref
        if version != "2.0.0":
            queue = events[target, UPDATED]
            try:
                async with asyncio.timeout(1):
                    while True:
                        event = await queue.get()
                        assert event.body.get("id") != note, event.body
            except TimeoutError:
                pass
        return {"id": note, "attachment_key": ref.key}
