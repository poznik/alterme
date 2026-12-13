"""A real CalDAV server, JetStream, raw receipts and authorized reads."""
# ruff: noqa: RUF001 -- calendar data in tests is Russian.

import asyncio
import base64
import json
import os
from pathlib import Path

import aiohttp
import pytest
from alterme import Module
from alterme.testing import Bus, Gate, connect, nats_server, run_module
from app import create_app as create_raw
from store import Store

import sync_calendar
from collector import create_app

HERE = Path(__file__).resolve().parents[1]
MANIFEST = HERE / "alterme.yaml"
PATH = "/alice/work/"


def ics(uid, *lines):
    return (
        "\r\n".join(
            [
                "BEGIN:VCALENDAR",
                "VERSION:2.0",
                "PRODID:-//example//test//EN",
                "BEGIN:VEVENT",
                f"UID:{uid}",
                "DTSTAMP:20261201T080000Z",
                *lines,
                "END:VEVENT",
                "END:VCALENDAR",
                "",
            ]
        )
    ).encode()


RECURRING = (
    "\r\n".join(
        [
            "BEGIN:VCALENDAR",
            "VERSION:2.0",
            "PRODID:-//example//test//EN",
            "BEGIN:VEVENT",
            "UID:standup",
            "DTSTAMP:20261201T080000Z",
            "SUMMARY:Планёрка",
            "DTSTART;TZID=Europe/Berlin:20260302T100000",
            "DTEND;TZID=Europe/Berlin:20260302T101500",
            "RRULE:FREQ=WEEKLY;BYDAY=MO",
            "EXDATE;TZID=Europe/Berlin:20260330T100000",
            "END:VEVENT",
            "BEGIN:VEVENT",
            "UID:standup",
            "DTSTAMP:20261201T080000Z",
            "SUMMARY:Планёрка (перенос)",
            "RECURRENCE-ID;TZID=Europe/Berlin:20260406T100000",
            "DTSTART;TZID=Europe/Berlin:20260407T100000",
            "DTEND;TZID=Europe/Berlin:20260407T101500",
            "END:VEVENT",
            "END:VCALENDAR",
            "",
        ]
    )
).encode()


@pytest.fixture
async def dav():
    url = os.getenv("ALTERME_TEST_CALDAV_URL")
    if not url:
        if os.getenv("ALTERME_REQUIRE_NATS"):
            pytest.fail("start the CalDAV test server with tools/test-module.sh collector-caldav")
        pytest.skip("requires a disposable Radicale server")
    secret = base64.b64encode(f"alice:{os.environ['ALTERME_TEST_CALDAV_PASSWORD']}".encode())
    headers = {"Authorization": "Basic " + secret.decode()}
    async with aiohttp.ClientSession(url, headers=headers) as session:

        async def call(method, path, data=None, **headers):
            async with session.request(method, path, data=data, headers=headers) as reply:
                assert reply.status < 300, (method, path, reply.status)

        for _ in range(100):
            try:
                await call("MKCALENDAR", PATH)
                break
            except aiohttp.ClientConnectionError:
                await asyncio.sleep(0.1)
        yield url, call
        await call("DELETE", PATH)


@pytest.fixture
async def stand(dav, tmp_path, monkeypatch):
    url, call = dav
    started, finished = [], []
    real_poll = sync_calendar.Sync.poll

    async def counted(self, client):
        started.append(1)
        try:
            return await real_poll(self, client)
        finally:
            finished.append(1)

    monkeypatch.setattr(sync_calendar.Sync, "poll", counted)
    server = nats_server()
    nc = await connect(server, name="caldav-test")
    try:
        bus = Bus(nc)
        await bus.reset()
        await bus.dead_letters()
        await bus.inbox("raw")
        stream = await bus.events("raw.record.v1")
        await bus.consumer(stream, "raw", "raw.record.v1")
        for event in ("raw.stored.v1", "raw.relabeled.v1", "audit.release.v1"):
            await bus.events(event)
        gate = Gate(proof_seed=server.seed.read_bytes())
        await gate.serve(nc)
        store = Store(os.environ["ALTERME_RAW_TEST_DSN"], tmp_path / "raw")
        await store.migrate()
        reader = {
            "id": "reader",
            "data": {"access": "pass"},
            "uses": {"rpc": [{"interface": "raw.v1", "methods": ["records.since"]}]},
        }
        async with (
            run_module(
                create_raw(dsn=store.dsn, data_dir=store.data_dir, web_port=None),
                instance="raw",
                manifest=HERE.parent / "raw/alterme.yaml",
                server=server,
            ),
            run_module(Module(), instance="reader", manifest=reader, server=server) as caller,
            run_module(
                create_app(data_dir=tmp_path / "cal"),
                instance="calendar-a",
                manifest=MANIFEST,
                server=server,
                config={"url": url.rstrip("/") + "/alice/"},
                secrets={"login": "alice", "password": os.environ["ALTERME_TEST_CALDAV_PASSWORD"]},
                timezone="Europe/Berlin",
            ) as collector,
        ):

            async def poll(status="ok"):
                # Wait for a poll that started after this request.
                after = len(started) + 1
                reply = await nc.request("sys.calendar-a.config.changed", b"{}", timeout=5)
                assert json.loads(reply.data) == {"restart": False}
                async with asyncio.timeout(15):
                    while len(finished) < after:
                        await asyncio.sleep(0.05)
                assert (await collector.health())["status"] == status

            async def records():
                token = gate.issue(bearer="reader", read=["family"])
                out, cursor = [], "0"
                while True:
                    page = await caller.call(
                        "raw.v1",
                        "records.since",
                        {"cursor": cursor, "kinds": ["event"], "limit": 100},
                        pass_=token,
                    )
                    if not page["records"]:
                        return out
                    out += page["records"]
                    cursor = page["cursor"]

            async def allow():
                async with asyncio.timeout(15):
                    while True:
                        rows = [
                            s for s in await store.list_sources() if s["key"] == f"calendar:{PATH}"
                        ]
                        if rows:
                            break
                        await asyncio.sleep(0.1)
                await store.set_rule(rows[0]["id"], rows[0]["revision"], "read", "family")

            yield call, poll, records, allow
    finally:
        await nc.close()


async def test_calendar_changes_reach_raw_once(stand, monkeypatch):
    call, poll, records, allow = stand
    put = {"Content-Type": "text/calendar; charset=utf-8"}
    await call(
        "PUT",
        PATH + "a.ics",
        ics(
            "a",
            "SUMMARY:Встреча с Бобом",
            "DTSTART;TZID=Europe/Berlin:20261215T150000",
            "DTEND;TZID=Europe/Berlin:20261215T160000",
        ),
        **put,
    )
    await call("PUT", PATH + "standup.ics", RECURRING, **put)
    await call(
        "PUT",
        PATH + "ny.ics",
        ics(
            "ny",
            "SUMMARY:Звонок",
            "DTSTART;TZID=America/New_York:20261101T013000",
            "DURATION:PT1H",
        ),
        **put,
    )
    await call(
        "PUT",
        PATH + "dst.ics",
        ics(
            "dst",
            "SUMMARY:Утро перевода часов",
            "DTSTART;TZID=Europe/Berlin:20260329T030000",
            "DTEND;TZID=Europe/Berlin:20260329T040000",
        ),
        **put,
    )

    # Until the owner picks a sphere nothing is read from the calendar.
    await poll()
    assert await records() == []
    await allow()
    await poll()
    found = {r["body"]["uid"] + r["body"].get("recurrence_id", ""): r for r in await records()}
    assert set(found) == {"a", "standup", "standup2026-04-06T10:00:00+02:00", "ny", "dst"}
    assert found["ny"]["body"]["start"] == "2026-11-01T01:30:00-04:00"
    assert found["dst"]["body"]["start"] == "2026-03-29T03:00:00+02:00"
    assert found["standup"]["body"]["recurrence"]["rrule"] == ["FREQ=WEEKLY;BYDAY=MO"]
    first = found["a"]

    # Rename and move one event, delete another. The answer of one receipt is lost.
    await call(
        "PUT",
        PATH + "a.ics",
        ics(
            "a",
            "SUMMARY:Встреча с Бобом и Алисой",
            "DTSTAMP:20261202T080000Z",
            "DTSTART;TZID=Europe/Berlin:20261216T110000",
            "DTEND;TZID=Europe/Berlin:20261216T120000",
        ).replace(b"DTSTAMP:20261201T080000Z\r\n", b""),
        **put,
    )
    await call("DELETE", PATH + "ny.ics")
    real = sync_calendar.get_receipt
    lost = []

    async def flaky(app, event):
        if not lost:
            lost.append(event)
            raise TimeoutError
        return await real(app, event)

    monkeypatch.setattr(sync_calendar, "get_receipt", flaky)
    await poll("degraded")
    await poll()
    assert lost

    versions = {}
    for row in await records():
        versions.setdefault(row["id"], []).append(row)
    moved = versions[first["id"]]
    assert [r["version"] for r in moved] == [1, 2]
    assert moved[1]["body"]["title"] == "Встреча с Бобом и Алисой"
    assert moved[1]["body"]["start"] == "2026-12-16T11:00:00+01:00"
    deleted = next(rows for rows in versions.values() if rows[0]["body"].get("uid") == "ny")
    assert [r.get("deleted", False) for r in deleted] == [False, True]
    assert sum(len(rows) for rows in versions.values()) == 7

    # Nothing changed on the server: a poll adds nothing to raw.
    await poll()
    assert len(await records()) == 7
