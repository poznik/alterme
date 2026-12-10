import asyncio
import hashlib
from pathlib import Path
from unittest.mock import AsyncMock

import pytest
from alterme import BadRequest, Conflict, Denied, Internal, Module, Timeout, envelope, ulid
from alterme.testing import (
    Bus,
    CanaryCall,
    CanaryRecord,
    Gate,
    NoTestNats,
    PassCanaries,
    connect,
    nats_server,
    run_module,
)
from alterme.testing.canaries import CALLER
from nats.aio.client import Client
from nats.js.api import RawStreamMsg
from nats.js.client import JetStreamContext
from nats.js.errors import NotFoundError

from app import INTERFACE, create_app
from store import Note, Notebook

MODULE_DIR = Path(__file__).resolve().parents[1]


async def prepare_events(nc: Client) -> None:
    bus = Bus(nc)
    for event_type in ("demo.created.v1", "demo.updated.v1", "audit.release.v1"):
        await bus.events(event_type)


async def read_event(js: JetStreamContext, event_type: str, instance: str) -> RawStreamMsg:
    stream = event_type.replace(".", "_").upper()
    async with asyncio.timeout(5):
        while True:
            try:
                return await js.get_last_msg(stream, f"evt.{event_type}.{instance}")
            except NotFoundError:
                await asyncio.sleep(0.02)


class TestNotebookPasses(PassCanaries):
    @pytest.fixture(autouse=True)
    def setup(self, demo_dsn: str, tmp_path: Path) -> None:
        self.store = Notebook(demo_dsn, tmp_path, has_tags=True)
        self.volume = tmp_path
        self.ids: dict[str, str] = {}

    def make_app(self) -> Module:
        return create_app("1.1.0", data_dir=self.volume, dsn=self.store.dsn, web_port=None)

    def manifest(self) -> Path:
        return MODULE_DIR / "alterme-1.1.0.yaml"

    async def prepare_bus(self, nc: Client) -> None:
        await prepare_events(nc)

    async def seed(self, app: Module, records: list[CanaryRecord]) -> None:
        for record in records:
            note_id = ulid.new()
            self.ids[record.id] = note_id
            async with self.store.write("canary-fixture", ulid.new()) as conn:
                await self.store.create(conn, Note(note_id, "Пример", list(record.spheres), []))

    async def read(self, call: CanaryCall, ids: list[str]) -> list[str]:
        released = []
        for record in ids:
            try:
                body = await call(
                    INTERFACE, "notes.get", {"id": self.ids[record]}, instance=self.instance
                )
            except Denied:
                continue
            if body["id"] == self.ids[record]:
                released.append(record)
        return released

    async def write(self, call: CanaryCall, spheres: list[str]) -> None:
        await call(
            INTERFACE,
            "notes.create",
            {"text": "Пример", "spheres": spheres},
            instance=self.instance,
        )


async def test_attachment_access_audit_and_update(
    demo_dsn: str, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    try:
        server = nats_server()
    except NoTestNats as exc:
        pytest.skip(str(exc))
    instance = "notebook"
    nc = await connect(server, name="demo-tests")
    try:
        bus = Bus(nc)
        await bus.reset()
        await prepare_events(nc)
        destination = await bus.inbox(CALLER)
        await bus.inbox(instance)
        gate = Gate()
        await gate.serve(nc)
        app = create_app("2.0.0", data_dir=tmp_path, dsn=demo_dsn, web_port=None)
        async with run_module(
            app, instance=instance, manifest=MODULE_DIR / "alterme-2.0.0.yaml", server=server
        ):
            allowed = CanaryCall(
                nc, CALLER, gate.sign(gate.claims(bearer=CALLER, read=["family"], write=["family"]))
            )
            foreign = CanaryCall(
                nc, CALLER, gate.sign(gate.claims(bearer=CALLER, read=["work"], write=["work"]))
            )
            write_only = CanaryCall(
                nc, CALLER, gate.sign(gate.claims(bearer=CALLER, read=[], write=["family"]))
            )
            content = b"example attachment"
            uploaded = await app.files.put(f"in-{instance}", content, content_type="text/plain")
            create = {"text": "Заметка", "spheres": ["family"], "tags": ["пример"]}
            with pytest.raises(Denied):
                await allowed(INTERFACE, "notes.create", create)
            corrupt = uploaded.to_json()
            corrupt["ref"]["sha256"] = hashlib.sha256(b"wrong").hexdigest()
            with pytest.raises(BadRequest):
                await allowed(
                    INTERFACE, "notes.create", {**create, "attachment": corrupt}, instance=instance
                )
            create = {**create, "attachment": uploaded.to_json()}
            create_id = ulid.new()
            with monkeypatch.context() as patches:
                patches.setattr(app.files, "read", AsyncMock(side_effect=TimeoutError))
                with pytest.raises(Timeout):
                    await allowed(
                        INTERFACE, "notes.create", create, instance=instance, message_id=create_id
                    )

            result = await allowed(
                INTERFACE, "notes.create", create, instance=instance, message_id=create_id
            )
            with monkeypatch.context() as patches:
                read = AsyncMock(wraps=app.files.read)
                patches.setattr(app.files, "read", read)
                with pytest.raises(Conflict):
                    await allowed(
                        INTERFACE, "notes.create", create, instance=instance, message_id=create_id
                    )
                read.assert_not_awaited()

            note_id = result["id"]
            created = await read_event(bus.js, "demo.created.v1", instance)
            assert envelope.decode_body(created.data) == {"id": note_id}

            async def latest_audit() -> dict:
                message = await bus.js.get_last_msg(
                    "AUDIT_RELEASE_V1", f"evt.audit.release.v1.{instance}"
                )
                return envelope.decode_body(message.data)

            with pytest.raises(Denied) as outside:
                await foreign(INTERFACE, "notes.get", result, instance=instance)
            denied = await latest_audit()
            assert (denied["released"], denied["denied"]) == (0, 1)
            with pytest.raises(Denied) as nonexistent:
                await allowed(INTERFACE, "notes.get", {"id": ulid.new()}, instance=instance)
            assert outside.value.body() == nonexistent.value.body()

            new_text = {"id": note_id, "text": "Исправлено"}
            with pytest.raises(Denied):
                await allowed(INTERFACE, "notes.update", new_text)
            with pytest.raises(Denied):
                await write_only(INTERFACE, "notes.update", new_text, instance=instance)
            update_id = ulid.new()
            assert (
                await allowed(
                    INTERFACE, "notes.update", new_text, instance=instance, message_id=update_id
                )
                == result
            )
            with pytest.raises(Conflict):
                await allowed(
                    INTERFACE, "notes.update", new_text, instance=instance, message_id=update_id
                )
            updated = await read_event(bus.js, "demo.updated.v1", instance)
            assert envelope.decode_body(updated.data) == {"id": note_id}
            for stream in ("DEMO_CREATED_V1", "DEMO_UPDATED_V1"):
                assert (await bus.js.stream_info(stream)).state.messages == 1

            response = await allowed(INTERFACE, "notes.get", result, instance=instance)
            audit = await latest_audit()
            assert audit["method"] == "demo.v1.notes.get"
            assert (audit["released"], audit["denied"]) == (1, 0)
            assert set(audit) == {"jti", "method", "released", "denied"}
            assert response["text"] == "Исправлено"
            assert response["spheres"] == ["family"]
            assert response["tags"] == ["пример"]
            outgoing = response["attachment"]["ref"]
            assert outgoing["bucket"] == destination
            assert outgoing["key"] != uploaded.key
            outgoing_store = await bus.js.object_store(destination)
            received = await outgoing_store.get(outgoing["key"])
            assert received.data == content

            send = AsyncMock(wraps=app.files.put)
            monkeypatch.setattr(app.files, "put", send)
            monkeypatch.setattr(app, "audit_release", AsyncMock(side_effect=RuntimeError))
            with pytest.raises(Internal):
                await allowed(INTERFACE, "notes.get", result, instance=instance)
            send.assert_not_awaited()
    finally:
        await nc.close()


async def test_outbox_retries_same_id_after_lost_ack_and_restart(
    demo_dsn: str, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    try:
        server = nats_server()
    except NoTestNats as exc:
        pytest.skip(str(exc))
    instance = "notebook"
    nc = await connect(server, name="demo-outbox-tests")
    try:
        bus = Bus(nc)
        await bus.reset()
        await prepare_events(nc)
        gate = Gate()
        await gate.serve(nc)
        caller = CanaryCall(
            nc, CALLER, gate.sign(gate.claims(bearer=CALLER, read=["family"], write=["family"]))
        )
        manifest = MODULE_DIR / "alterme-2.0.0.yaml"
        app = create_app("2.0.0", data_dir=tmp_path, dsn=demo_dsn, web_port=None)
        original_publish = app.publish
        attempted = []
        retry_started = asyncio.Event()

        async def lose_ack(event_type, body, *, spheres, event_id):
            attempted.append((event_type, event_id))
            if len(attempted) == 1:
                await original_publish(event_type, body, spheres=spheres, event_id=event_id)
                raise TimeoutError()
            retry_started.set()
            await asyncio.Event().wait()

        monkeypatch.setattr(app, "publish", lose_ack)
        async with run_module(app, instance=instance, manifest=manifest, server=server):
            created = await caller(
                INTERFACE,
                "notes.create",
                {"text": "Пример", "spheres": ["family"]},
                instance=instance,
            )
            await asyncio.wait_for(retry_started.wait(), timeout=6)
            await caller(
                INTERFACE, "notes.update", {**created, "text": "Правка"}, instance=instance
            )
            first = await read_event(bus.js, "demo.created.v1", instance)
            event_id = attempted[0][1]
            assert attempted == [("demo.created.v1", event_id)] * 2
            assert first.headers["ce-id"] == event_id
            assert first.headers["Nats-Msg-Id"] == event_id
            assert (await bus.js.stream_info("DEMO_UPDATED_V1")).state.messages == 0

        restarted = create_app("2.0.0", data_dir=tmp_path, dsn=demo_dsn, web_port=None)
        publish = AsyncMock(wraps=restarted.publish)
        monkeypatch.setattr(restarted, "publish", publish)
        async with run_module(restarted, instance=instance, manifest=manifest, server=server):
            updated = await read_event(bus.js, "demo.updated.v1", instance)
            assert envelope.decode_body(updated.data) == created
            assert [call.args[0] for call in publish.await_args_list] == [
                "demo.created.v1",
                "demo.updated.v1",
            ]
            assert publish.await_args_list[0].kwargs["event_id"] == event_id
            assert (await bus.js.stream_info("DEMO_CREATED_V1")).state.messages == 1
            assert (await bus.js.stream_info("DEMO_UPDATED_V1")).state.messages == 1
            notebook = Notebook(demo_dsn, tmp_path, has_tags=True)
            async with asyncio.timeout(5), await notebook.connect() as conn:
                assert await notebook.next_event(conn) is None
    finally:
        await nc.close()
