"""Turn the VEVENTs of one calendar resource into raw event bodies.

A timed event keeps its own time zone: start and end carry the offset of that
moment and ``tz`` names the zone. A floating time is read in the installation
time zone (decision 119). An all-day event keeps bare dates, end exclusive.
"""

import hashlib
import json
from datetime import UTC, date, datetime, timedelta

from icalendar import Calendar

STATUSES = {"CONFIRMED": "confirmed", "TENTATIVE": "tentative", "CANCELLED": "cancelled"}


def _zone_name(value, param):
    if param:
        return str(param)
    tz = value.tzinfo
    key = getattr(tz, "key", None) or getattr(tz, "zone", None)
    if key:
        return key
    return "UTC" if value.utcoffset() == timedelta(0) else None


def _moment(prop, zone):
    """(ISO string, zone name or None, all_day) of a DATE or DATE-TIME property."""
    value = prop.dt
    if isinstance(value, datetime):
        name = _zone_name(value, prop.params.get("TZID")) if value.tzinfo else None
        if value.tzinfo is None:
            value = value.replace(tzinfo=zone)
            name = zone.key
        return value.replace(microsecond=0).isoformat(), name, False
    if isinstance(value, date):
        return value.isoformat(), None, True
    raise ValueError("unsupported date")


def _utc(value):
    if isinstance(value, datetime):
        if value.tzinfo is None:
            value = value.replace(tzinfo=UTC)
        return value.astimezone(UTC).replace(microsecond=0).isoformat().replace("+00:00", "Z")
    return None


def _person(prop):
    out = {"address": str(prop)}
    name = prop.params.get("CN")
    if name:
        out["name"] = str(name)
    return out


def _list(component, name):
    value = component.get(name)
    if value is None:
        return []
    return value if isinstance(value, list) else [value]


def _dates(component, name, zone):
    out = []
    for prop in _list(component, name):
        for item in prop.dts:
            out.append(_moment(item, zone)[0])
    return sorted(set(out))


def events(text, zone):
    """[(uid, recurrence id or None, at, body)] for each VEVENT of the resource."""
    calendar = Calendar.from_ical(text)
    found = []
    for component in calendar.walk("VEVENT"):
        uid = str(component.get("UID") or "").strip()
        if not uid or "DTSTART" not in component:
            raise ValueError("an event needs UID and DTSTART")
        start, tz, all_day = _moment(component["DTSTART"], zone)
        if "DTEND" in component:
            end = _moment(component["DTEND"], zone)[0]
        else:
            duration = component.get("DURATION")
            delta = duration.dt if duration else timedelta(days=1 if all_day else 0)
            end_value = component["DTSTART"].dt + delta
            if isinstance(end_value, datetime) and end_value.tzinfo is None:
                end_value = end_value.replace(tzinfo=zone)
            end = end_value.isoformat() if all_day else end_value.replace(microsecond=0).isoformat()
        body = {
            "uid": uid,
            "title": str(component.get("SUMMARY") or ""),
            "text": str(component.get("DESCRIPTION") or ""),
            "start": start,
            "end": end,
            "all_day": all_day,
            "status": STATUSES.get(str(component.get("STATUS") or "").upper(), "confirmed"),
        }
        if tz and not all_day:
            body["tz"] = tz
        recurrence_id = None
        if "RECURRENCE-ID" in component:
            recurrence_id = _moment(component["RECURRENCE-ID"], zone)[0]
            body["recurrence_id"] = recurrence_id
        if component.get("LOCATION"):
            body["location"] = str(component["LOCATION"])
        if component.get("URL"):
            body["url"] = str(component["URL"])
        if component.get("ORGANIZER"):
            body["organizer"] = _person(component["ORGANIZER"])
        attendees = []
        for prop in _list(component, "ATTENDEE"):
            person = _person(prop)
            if prop.params.get("PARTSTAT"):
                person["status"] = str(prop.params["PARTSTAT"])
            attendees.append(person)
        if attendees:
            body["attendees"] = attendees
        recurrence = {}
        rrules = [r.to_ical().decode() for r in _list(component, "RRULE")]
        if rrules:
            recurrence["rrule"] = rrules
        for key, name in (("rdate", "RDATE"), ("exdate", "EXDATE")):
            values = _dates(component, name, zone)
            if values:
                recurrence[key] = values
        if recurrence:
            body["recurrence"] = recurrence
        modified = component.get("LAST-MODIFIED") or component.get("DTSTAMP")
        at = (modified and _utc(modified.dt)) or _utc(datetime(2000, 1, 1, tzinfo=UTC))
        found.append((uid, recurrence_id, at, body))
    return found


def version(at, body):
    """The same content gives the same version, so a resend adds nothing to raw."""
    data = json.dumps([at, body], sort_keys=True, ensure_ascii=False, separators=(",", ":"))
    return hashlib.sha256(data.encode()).hexdigest()[:16]
