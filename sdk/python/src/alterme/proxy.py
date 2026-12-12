"""Verify requests forwarded by the core's UI proxy (gate.SignProxyRequest)."""

import hmac
import re
import time
from collections.abc import Mapping


def verify_proxy_request(key: bytes, method: str, path: str, headers: Mapping[str, str]) -> bool:
    """Check the signed owner and path, without the query string or /ui/<instance>."""
    fields = _proxy_headers(headers)
    return fields is not None and _verify(key, method, path, fields)


def _proxy_headers(headers: Mapping[str, str]) -> dict[str, str] | None:
    fields: dict[str, str] = {}
    for name, value in headers.items():
        name = name.lower()
        if name.startswith("x-alterme-"):
            if name in fields:
                return None
            fields[name] = value
    return fields


def _verify(key: bytes, method: str, path: str, fields: Mapping[str, str]) -> bool:
    account = fields.get("x-alterme-account", "")
    role = fields.get("x-alterme-role", "")
    ts = fields.get("x-alterme-time", "")
    sig = fields.get("x-alterme-sig", "")
    if len(key) != 32 or not account or role != "owner" or not path.startswith("/"):
        return False
    if not (ts.isascii() and ts.isdecimal() and len(ts) <= 19 and sig.isascii()):
        return False
    if abs(time.time() - int(ts)) > 60:
        return False
    parts = (method, path, account, role, ts)
    if any("\n" in part or "\r" in part for part in parts):
        return False
    expected = hmac.digest(key, "\n".join(parts).encode(), "sha256").hex()
    return hmac.compare_digest(sig, expected)


def verify_form_request(
    key: bytes, method: str, path: str, headers: Mapping[str, str], body: bytes
) -> tuple[str, tuple[str, ...]] | None:
    """Verify both signatures before parsing the body. Preserve duplicate headers."""
    fields = _proxy_headers(headers)
    if fields is None or not _verify(key, method, path, fields):
        return None
    if not re.fullmatch(r"/(?:[A-Za-z0-9_-]+/)*[A-Za-z0-9_-]*", path):
        return None
    if method not in ("GET", "POST") or (method == "GET" and body) or len(body) > 65536:
        return None
    token = fields.get("x-alterme-csrf", "")
    spheres = fields.get("x-alterme-spheres")
    signature = fields.get("x-alterme-form-sig", "")
    if spheres is None or not re.fullmatch("[0-9a-f]{64}", token) or not signature.isascii():
        return None
    ids = tuple(spheres.split(",")) if spheres else ()
    if len(set(ids)) != len(ids) or any(
        len(s) > 24 or not re.fullmatch("[a-z0-9]+(?:-[a-z0-9]+)*", s) for s in ids
    ):
        return None
    prefix = f"form-v1\n{fields['x-alterme-sig']}\n{token}\n{spheres}\n"
    expected = hmac.digest(key, prefix.encode() + body, "sha256").hex()
    if not hmac.compare_digest(signature, expected):
        return None
    return token, ids
