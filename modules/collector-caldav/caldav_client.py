"""A small CalDAV client: calendar list, sync-collection (RFC 6578) and multiget."""

import base64
import ipaddress
import xml.etree.ElementTree as ET
from urllib.parse import unquote, urljoin, urlsplit

import aiohttp

DAV = "DAV:"
CAL = "urn:ietf:params:xml:ns:caldav"
NS = {"d": DAV, "c": CAL}
BATCH = 50
MAX_ICS = 4 << 20


class TokenInvalid(Exception):
    """The server forgot the sync token: list the calendar from the start."""


class ServerError(Exception):
    """An unexpected answer. Never carries the response text."""


def _loopback(host):
    if host == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def check_url(url):
    """HTTPS, or plain HTTP to this host only (test servers)."""
    parts = urlsplit(url)
    if parts.scheme == "https" and parts.hostname:
        return
    if parts.scheme == "http" and parts.hostname and _loopback(parts.hostname):
        return
    raise ValueError("CalDAV needs HTTPS")


def _xml(*parts):
    return ('<?xml version="1.0" encoding="utf-8"?>' + "".join(parts)).encode()


class Client:
    def __init__(self, url, login, password, *, timeout=60):
        check_url(url)
        self.url = url if url.endswith("/") else url + "/"
        self.origin = "{0.scheme}://{0.netloc}".format(urlsplit(self.url))
        self.session = aiohttp.ClientSession(
            headers={
                "Authorization": "Basic "
                + base64.b64encode(f"{login}:{password}".encode()).decode()
            },
            timeout=aiohttp.ClientTimeout(total=timeout),
        )

    async def close(self):
        await self.session.close()

    def _absolute(self, href):
        return urljoin(self.origin, href)

    async def _request(self, method, href, body, depth):
        headers = {"Content-Type": "application/xml; charset=utf-8", "Depth": depth}
        async with self.session.request(
            method, self._absolute(href), data=body, headers=headers, allow_redirects=False
        ) as response:
            data = await response.content.read(MAX_ICS * BATCH + 1)
            if len(data) > MAX_ICS * BATCH:
                raise ServerError("answer too large")
            return response.status, data

    @staticmethod
    def _parse(status, data):
        if status != 207:
            raise ServerError(f"status {status}")
        # WebDAV answers need no DTD. Without one there are no entities to expand.
        if b"<!DOCTYPE" in data or b"<!ENTITY" in data:
            raise ServerError("XML with a DTD")
        try:
            return ET.fromstring(data)  # noqa: S314
        except ET.ParseError as exc:
            raise ServerError("bad XML") from exc

    async def calendars(self):
        """[(href, title)] of event calendars under the configured home."""
        body = _xml(
            '<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop>',
            "<d:resourcetype/><d:displayname/><c:supported-calendar-component-set/>",
            "</d:prop></d:propfind>",
        )
        root = self._parse(*await self._request("PROPFIND", self.url, body, "1"))
        found = []
        for item in root.findall("d:response", NS):
            href = item.findtext("d:href", namespaces=NS)
            prop = _ok_prop(item)
            if not href or prop is None or prop.find("d:resourcetype/c:calendar", NS) is None:
                continue
            components = prop.find("c:supported-calendar-component-set", NS)
            if (
                components is not None
                and len(components)
                and not any(c.get("name") == "VEVENT" for c in components)
            ):
                continue
            path = urlsplit(self._absolute(href)).path
            title = prop.findtext("d:displayname", namespaces=NS) or unquote(path)
            found.append((path, title.strip() or unquote(path)))
        return sorted(found)

    async def changes(self, calendar, token):
        """(new token, {href: etag} changed, {href} removed) since ``token``."""
        changed, removed = {}, set()
        while True:
            body = _xml(
                '<d:sync-collection xmlns:d="DAV:">',
                f"<d:sync-token>{_escape(token)}</d:sync-token>" if token else "<d:sync-token/>",
                "<d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop>",
                "</d:sync-collection>",
            )
            status, data = await self._request("REPORT", calendar, body, "1")
            if status in (403, 409) and b"valid-sync-token" in data:
                raise TokenInvalid
            root = self._parse(status, data)
            truncated = False
            for item in root.findall("d:response", NS):
                href = item.findtext("d:href", namespaces=NS)
                if not href:
                    continue
                path = urlsplit(self._absolute(href)).path
                code = _status(item.findtext("d:status", namespaces=NS))
                if path.rstrip("/") == calendar.rstrip("/"):
                    truncated = truncated or code == 507
                    continue
                if code == 404:
                    removed.add(path)
                    changed.pop(path, None)
                    continue
                prop = _ok_prop(item)
                if prop is not None:
                    changed[path] = prop.findtext("d:getetag", namespaces=NS) or ""
                    removed.discard(path)
            token = root.findtext("d:sync-token", namespaces=NS) or token
            if not truncated:
                return token, changed, removed

    async def fetch(self, calendar, hrefs):
        """{href: calendar data} for existing resources, in batches."""
        out = {}
        hrefs = sorted(hrefs)
        for start in range(0, len(hrefs), BATCH):
            body = _xml(
                '<c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">',
                "<d:prop><d:getetag/><c:calendar-data/></d:prop>",
                *(f"<d:href>{_escape(h)}</d:href>" for h in hrefs[start : start + BATCH]),
                "</c:calendar-multiget>",
            )
            root = self._parse(*await self._request("REPORT", calendar, body, "1"))
            for item in root.findall("d:response", NS):
                href = item.findtext("d:href", namespaces=NS)
                prop = _ok_prop(item)
                if not href or prop is None:
                    continue
                data = prop.findtext("c:calendar-data", namespaces=NS)
                if data and len(data) <= MAX_ICS:
                    out[urlsplit(self._absolute(href)).path] = data
        return out


def _ok_prop(item):
    for propstat in item.findall("d:propstat", NS):
        if _status(propstat.findtext("d:status", namespaces=NS)) == 200:
            return propstat.find("d:prop", NS)
    return None


def _status(line):
    try:
        return int((line or "").split()[1])
    except (IndexError, ValueError):
        return 0


def _escape(text):
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
