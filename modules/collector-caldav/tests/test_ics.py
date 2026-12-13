"""Time zones, all-day events, recurrences and overrides of one resource."""

from zoneinfo import ZoneInfo

import pytest

import ics

ZONE = ZoneInfo("Europe/Berlin")
NEW_YORK = """BEGIN:VTIMEZONE
TZID:America/New_York
BEGIN:DAYLIGHT
TZOFFSETFROM:-0500
TZOFFSETTO:-0400
DTSTART:20070311T020000
RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=2SU
TZNAME:EDT
END:DAYLIGHT
BEGIN:STANDARD
TZOFFSETFROM:-0400
TZOFFSETTO:-0500
DTSTART:20071104T020000
RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=1SU
TZNAME:EST
END:STANDARD
END:VTIMEZONE"""


def calendar(*events, timezones=""):
    body = "\r\n".join(e.strip() for e in events)
    head = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example//test//EN\r\n"
    return (
        head + timezones.replace("\n", "\r\n") + "\r\n" + body + "\r\nEND:VCALENDAR\r\n"
    ).encode()


def event(uid, *lines):
    return "\r\n".join(
        ["BEGIN:VEVENT", f"UID:{uid}", "DTSTAMP:20261201T080000Z", *lines, "END:VEVENT"]
    )


def test_own_zone_and_the_day_of_the_clock_change():
    text = calendar(
        event(
            "berlin",
            "SUMMARY:Планёрка",
            "DTSTART;TZID=Europe/Berlin:20260329T100000",
            "DTEND;TZID=Europe/Berlin:20260329T103000",
        ),
        event(
            "ny",
            "SUMMARY:Звонок",
            "DTSTART;TZID=America/New_York:20261101T013000",
            "DURATION:PT1H",
        ),
        timezones=NEW_YORK,
    )
    [(_, _, at, berlin), (_, _, _, ny)] = ics.events(text, ZONE)
    assert at == "2026-12-01T08:00:00Z"
    assert (berlin["start"], berlin["end"], berlin["tz"]) == (
        "2026-03-29T10:00:00+02:00",
        "2026-03-29T10:30:00+02:00",
        "Europe/Berlin",
    )
    # The night before the change in New York: the first 01:30 is still daylight time.
    assert (ny["start"], ny["tz"]) == ("2026-11-01T01:30:00-04:00", "America/New_York")


def test_all_day_floating_and_utc():
    text = calendar(
        event("day", "SUMMARY:Отпуск", "DTSTART;VALUE=DATE:20261228", "DTEND;VALUE=DATE:20261231"),
        event("one", "SUMMARY:Выходной", "DTSTART;VALUE=DATE:20261225"),
        event("float", "SUMMARY:Встреча", "DTSTART:20261210T090000", "DTEND:20261210T100000"),
        event("utc", "SUMMARY:Релиз", "DTSTART:20261210T090000Z", "DTEND:20261210T100000Z"),
    )
    found = {uid: body for uid, _, _, body in ics.events(text, ZONE)}
    assert (found["day"]["start"], found["day"]["end"], found["day"]["all_day"]) == (
        "2026-12-28",
        "2026-12-31",
        True,
    )
    assert "tz" not in found["day"]
    assert found["one"]["end"] == "2026-12-26"
    assert (found["float"]["start"], found["float"]["tz"]) == (
        "2026-12-10T09:00:00+01:00",
        "Europe/Berlin",
    )
    assert (found["utc"]["start"], found["utc"]["tz"]) == ("2026-12-10T09:00:00+00:00", "UTC")


def test_recurrence_exceptions_and_an_override():
    text = calendar(
        event(
            "standup",
            "SUMMARY:Планёрка",
            "DTSTART;TZID=Europe/Berlin:20260302T100000",
            "DTEND;TZID=Europe/Berlin:20260302T101500",
            "RRULE:FREQ=WEEKLY;BYDAY=MO",
            "EXDATE;TZID=Europe/Berlin:20260330T100000",
            "ORGANIZER;CN=Боб:mailto:bob@example.com",
            "ATTENDEE;CN=Алиса;PARTSTAT=ACCEPTED:mailto:alice@example.com",
            "STATUS:CONFIRMED",
        ),
        event(
            "standup",
            "SUMMARY:Планёрка (перенос)",
            "RECURRENCE-ID;TZID=Europe/Berlin:20260406T100000",
            "DTSTART;TZID=Europe/Berlin:20260407T100000",
            "DTEND;TZID=Europe/Berlin:20260407T101500",
            "STATUS:CANCELLED",
        ),
    )
    (_, none, _, master), (_, override_id, _, override) = ics.events(text, ZONE)
    assert none is None
    assert master["recurrence"] == {
        "rrule": ["FREQ=WEEKLY;BYDAY=MO"],
        "exdate": ["2026-03-30T10:00:00+02:00"],
    }
    assert master["organizer"] == {"address": "mailto:bob@example.com", "name": "Боб"}
    assert master["attendees"][0]["status"] == "ACCEPTED"
    assert override_id == "2026-04-06T10:00:00+02:00" == override["recurrence_id"]
    assert override["status"] == "cancelled"


def test_version_follows_content():
    body = {"uid": "a", "title": "x"}
    assert ics.version("2026-01-01T00:00:00Z", body) == ics.version("2026-01-01T00:00:00Z", body)
    assert ics.version("2026-01-01T00:00:00Z", body) != ics.version("2026-01-02T00:00:00Z", body)


@pytest.mark.parametrize("text", [b"not a calendar", calendar(event("x", "SUMMARY:Нет начала"))])
def test_broken_resources_are_rejected(text):
    with pytest.raises((ValueError, KeyError)):
        ics.events(text, ZONE)
