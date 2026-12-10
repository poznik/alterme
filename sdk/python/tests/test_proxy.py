"""A page may be accessed only through a recent signed request for that page."""

import hmac

import pytest

from alterme.proxy import verify_proxy_request

KEY = bytes(range(32))
NOW = 2_000_000_000


@pytest.fixture(autouse=True)
def fixed_time(monkeypatch):
    monkeypatch.setattr("alterme.proxy.time.time", lambda: NOW)


def signed(age=0, role="owner"):
    ts = str(NOW - age)
    msg = f"GET\n/status\nalice\n{role}\n{ts}".encode()
    return {
        "X-Alterme-Account": "alice",
        "X-Alterme-Role": role,
        "X-Alterme-Time": ts,
        "X-Alterme-Sig": hmac.digest(KEY, msg, "sha256").hex(),
    }


def test_signature_binds_target_and_owner():
    headers = signed()
    assert verify_proxy_request(KEY, "GET", "/status", headers)
    for age in (-60, 60):
        assert verify_proxy_request(KEY, "GET", "/status", signed(age=age))
    assert not verify_proxy_request(KEY, "GET", "/", headers)
    assert not verify_proxy_request(KEY, "POST", "/status", headers)
    assert not verify_proxy_request(KEY[::-1], "GET", "/status", headers)
    headers["X-Alterme-Account"] = "bob"
    assert not verify_proxy_request(KEY, "GET", "/status", headers)


@pytest.mark.parametrize(
    "headers",
    [
        {},
        signed(age=61),
        signed(age=-61),
        signed(role="member"),
        signed() | {"X-Alterme-Time": "9" * 5000},
        signed() | {"X-Alterme-Sig": "ошибка"},
        signed() | {"X-AlterMe-Account": "bob"},
    ],
)
def test_fail_closed(headers):
    assert not verify_proxy_request(KEY, "GET", "/status", headers)
