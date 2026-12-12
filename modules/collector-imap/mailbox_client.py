"""Blocking, read-only IMAP adapter. Call from a worker thread."""

import base64
import imaplib
import re
import ssl
from collections.abc import Callable
from contextlib import suppress
from dataclasses import dataclass
from datetime import UTC
from email import policy
from email.message import EmailMessage
from email.parser import BytesParser
from email.utils import parseaddr, parsedate_to_datetime
from html.parser import HTMLParser

# Even ten-digit UIDs fit comfortably under imaplib's line limit.
_PAGE = 4096


class TooLarge(ValueError):
    """Message exceeds the configured byte limit."""


@dataclass(frozen=True)
class Mail:
    at: str
    body: dict
    attachments: tuple[tuple[str, bytes], ...]


def _quoted(value: str) -> str:
    return '"' + value.replace("\\", "\\\\").replace('"', '\\"') + '"'


def _encode(folder: str) -> str:
    # IMAP modified UTF-7 uses UTF-16BE, comma instead of slash and no padding.
    def shift(match: re.Match) -> str:
        raw = match[0].encode("utf-16-be")
        return "&" + base64.b64encode(raw, b"+,").decode().rstrip("=") + "-"

    return re.sub(r"[^ -~]+", shift, folder.replace("&", "&-"))


def _decode(raw: bytes) -> str:
    def unshift(match: re.Match) -> str:
        data = match[1]
        if not data:
            return "&"
        return base64.b64decode(data + "=" * (-len(data) % 4), b"+,", validate=True).decode(
            "utf-16-be"
        )

    name = re.sub(r"&([^-]*)-", unshift, raw.decode("ascii"))
    if _encode(name) != raw.decode("ascii"):
        raise imaplib.IMAP4.error("Invalid mailbox name")
    return "INBOX" if name.isascii() and name.upper() == "INBOX" else name


def _ok(reply: tuple) -> list:
    status, data = reply
    if status != "OK" or not data:
        raise imaplib.IMAP4.error("IMAP command failed")
    return data


def _number(raw: bytes) -> int:
    if not raw or not re.fullmatch(rb"[1-9]\d{0,9}", raw) or int(raw) > 0xFFFFFFFF:
        raise imaplib.IMAP4.error("Invalid UID or UIDVALIDITY")
    return int(raw)


class Mailbox:
    def __init__(self, client: imaplib.IMAP4, *, max_bytes: int):
        self.client = client
        self.max_bytes = max_bytes

    @classmethod
    def connect(
        cls, host: str, port: int, login: str, password: str, *, max_bytes: int
    ) -> "Mailbox":
        if any(c in login or c in password for c in "\r\n\x00"):
            raise ValueError("Invalid credentials")
        client = imaplib.IMAP4_SSL(host, port, ssl_context=ssl.create_default_context(), timeout=30)
        try:
            client.login(_quoted(login), password)
        except Exception:
            client.shutdown()
            raise
        return cls(client, max_bytes=max_bytes)

    def close(self) -> None:
        try:
            self.client.logout()
        except (OSError, imaplib.IMAP4.error):
            with suppress(OSError):
                self.client.shutdown()

    def folders(self) -> list[str]:
        names = []
        for item in _ok(self.client.list()):
            if item is None or item == b"":
                continue
            line = item[0] if isinstance(item, tuple) else item
            match = re.fullmatch(rb'\(([^)]*)\) (?:NIL|"(?:\\.|[^"])*") (.+)', line, re.I)
            if not match:
                raise imaplib.IMAP4.error("Invalid LIST response")
            if b"\\noselect" in match[1].lower().split():
                continue
            raw = match[2]
            if isinstance(item, tuple):
                raw = item[1]
            elif raw.startswith(b'"') and raw.endswith(b'"'):
                raw = re.sub(rb'\\(["\\])', rb"\1", raw[1:-1])
            names.append(_decode(raw))
        return list(dict.fromkeys(names))

    def status(self, folder: str) -> tuple[int, int, int] | None:
        name = _encode(folder)
        try:
            rows = _ok(self.client.status(_quoted(name), "(UIDVALIDITY UIDNEXT MESSAGES)"))
            if len(rows) != 1 or not isinstance(rows[0], bytes):
                return None
            prefix, _, attrs = rows[0].rpartition(b" (")
            if prefix not in (name.encode(), _quoted(name).encode()) or not attrs.endswith(b")"):
                return None
            parts = attrs[:-1].upper().split()
            fields = dict(zip(parts[::2], parts[1::2], strict=False))
            if len(parts) != 6 or fields.keys() != {b"UIDVALIDITY", b"UIDNEXT", b"MESSAGES"}:
                return None
            count = fields[b"MESSAGES"]
            return (
                _number(fields[b"UIDVALIDITY"]),
                _number(fields[b"UIDNEXT"]),
                0 if count == b"0" else _number(count),
            )
        except imaplib.IMAP4.abort:
            raise
        except imaplib.IMAP4.error:
            # STATUS is optional for synchronization. Fall back to EXAMINE.
            return None

    def select(self, folder: str) -> tuple[int, list[int]]:
        count = _ok(self.client.select(_quoted(_encode(folder)), readonly=True))[-1]
        key, epochs = self.client.response("UIDVALIDITY")
        if key != "UIDVALIDITY" or not epochs or len(epochs) != 1:
            raise imaplib.IMAP4.error("Missing UIDVALIDITY")
        epoch = _number(epochs[0])
        total = 0 if count == b"0" else _number(count)
        uids = []
        for start in range(0, max(1, total), _PAGE):
            end = min(start + _PAGE, total)
            criterion = "ALL" if total <= _PAGE else f"{start + 1}:{end}"
            rows = _ok(self.client.uid("SEARCH", None, criterion))
            if len(rows) != 1 or not isinstance(rows[0], bytes):
                raise imaplib.IMAP4.error("Missing SEARCH response")
            page = sorted(_number(value) for value in rows[0].split())
            if len(page) != end - start or (uids and page[0] <= uids[-1]):
                raise imaplib.IMAP4.error("Incomplete or changing mailbox")
            uids.extend(page)
        # EXPUNGE shifts sequence numbers even if a simultaneous arrival
        # leaves all page lengths unchanged. EXAMINE clears previous responses.
        if len(set(uids)) != total or self.client.response("EXPUNGE")[1] != [None]:
            raise imaplib.IMAP4.error("Incomplete or changing mailbox")
        return epoch, uids

    def _fetch(self, uid: int, fields: str) -> tuple[bytes, bytes | None]:
        rows = _ok(self.client.uid("FETCH", str(uid), fields))
        if rows == [None]:
            raise FileNotFoundError("Message vanished")
        # UID may appear after the literal. Ignore unrelated flag updates.
        for index, row in enumerate(rows):
            payload = None
            if isinstance(row, tuple):
                row, payload = row
                if index + 1 < len(rows) and isinstance(rows[index + 1], bytes):
                    row += rows[index + 1]
            match = re.search(rb"\bUID (\d+)\b", row, re.I)
            if (
                match
                and _number(match[1]) == uid
                and (payload is not None or b"RFC822.SIZE " in row.upper())
            ):
                return row, payload
        raise imaplib.IMAP4.error("Missing or mismatched FETCH response")

    def fetch(self, uid: int, *, before_body: Callable[[], object] | None = None) -> Mail:
        info, _ = self._fetch(uid, "(UID RFC822.SIZE INTERNALDATE)")
        size = re.search(rb"\bRFC822\.SIZE (\d+)\b", info, re.I)
        if not size:
            raise imaplib.IMAP4.error("Missing message size")
        if int(size[1]) > self.max_bytes:
            raise TooLarge
        if before_body is not None:
            before_body()
        # Request one extra byte to detect truncation if RFC822.SIZE was understated.
        header, payload = self._fetch(uid, f"(UID BODY.PEEK[]<0.{self.max_bytes + 1}>)")
        if payload is None or not re.search(rb"BODY\[\](?:<0>)? ", header, re.I):
            raise imaplib.IMAP4.error("Missing message body")
        if len(payload) > self.max_bytes:
            raise TooLarge
        if len(payload) != int(size[1]):
            raise imaplib.IMAP4.error("Message size changed during fetch")
        internal = re.search(rb'INTERNALDATE "([^"]+)"', info, re.I)
        return _parse(payload, internal[1].decode("ascii") if internal else "")


class _Text(HTMLParser):
    def __init__(self):
        super().__init__()
        self.hidden = 0
        self.parts = []

    def handle_starttag(self, tag, attrs):
        if tag in {"head", "style", "script", "template"}:
            self.hidden += 1
        elif tag in {"p", "br", "div", "li", "tr"}:
            self.parts.append("\n")

    def handle_endtag(self, tag):
        if tag in {"head", "style", "script", "template"} and self.hidden:
            self.hidden -= 1

    def handle_data(self, data):
        if not self.hidden:
            self.parts.append(data)


def _timestamp(message: EmailMessage, internal: str) -> str:
    for raw in (str(message.get("Date", "")), internal.replace("-", " ", 2)):
        with suppress(ValueError, TypeError, OverflowError, IndexError):
            value = parsedate_to_datetime(raw)
            if value.tzinfo is None:
                value = value.replace(tzinfo=UTC)
            return value.astimezone(UTC).isoformat().replace("+00:00", "Z")
    raise ValueError("Missing valid message date")


def _attachments(item: EmailMessage, body_part: EmailMessage | None):
    if item is body_part:
        return
    kind = item.get_content_type()
    if kind == "message/rfc822" and item.is_multipart():
        for nested in item.iter_parts():
            yield kind, nested.as_bytes(policy=policy.SMTP)
    elif item.is_multipart():
        for child in item.iter_parts():
            if (
                kind == "multipart/alternative"
                and child.get_content_type() in ("text/plain", "text/html")
                and not child.is_attachment()
                and not child.get_filename()
                and body_part in item.get_payload()
            ):
                continue
            yield from _attachments(child, body_part)
    else:
        if not re.fullmatch(r"[a-z]+/[a-z0-9.+-]+", kind):
            kind = "application/octet-stream"
        yield kind, item.get_payload(decode=True)


def _parse(payload: bytes, internal: str) -> Mail:
    message = BytesParser(policy=policy.default).parsebytes(payload)
    body = {"text": ""}
    if part := message.get_body(preferencelist=("plain", "html")):
        try:
            text = part.get_content()
        except LookupError:
            text = part.get_payload(decode=True).decode(errors="replace")
        if part.get_content_type() == "text/html":
            parser = _Text()
            parser.feed(text)
            parser.close()
            text = "".join(parser.parts).strip()
        body["text"] = text
    if subject := message.get("Subject"):
        body["subject"] = str(subject)
    name, address = parseaddr(str(message.get("From", "")))
    if address:
        body["author"] = {"name": name, "address": address, "ref": "mailto:" + address}
    refs = re.findall(r"<[^<>\s]+>", str(message.get("References", "")))
    parent = re.findall(r"<[^<>\s]+>", str(message.get("In-Reply-To", "")))
    if parent or refs:
        body["reply_to"] = (parent or refs)[-1]
    if thread := refs or parent or re.findall(r"<[^<>\s]+>", str(message.get("Message-ID", ""))):
        body["thread"] = thread[0]
    return Mail(_timestamp(message, internal), body, tuple(_attachments(message, part)))
