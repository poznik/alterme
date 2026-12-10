"""Verify requests forwarded by the core's UI proxy (gate.SignProxyRequest)."""

import hmac
import time
from collections.abc import Mapping


def verify_proxy_request(key: bytes, method: str, path: str, headers: Mapping[str, str]) -> bool:
    """Check the signed owner and path, without the query string or /ui/<instance>."""
    fields: dict[str, str] = {}
    for name, value in headers.items():
        name = name.lower()
        if name.startswith("x-alterme-"):
            if name in fields:
                return False
            fields[name] = value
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
