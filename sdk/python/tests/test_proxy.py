"""A page may be accessed only through a recent signed request for that page."""

import hmac

import pytest

from alterme.proxy import verify_form_request, verify_proxy_request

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


def test_form_matches_go_vector():
    token = "ab" * 32
    body = f"_csrf={token}&name=A%20B".encode()
    headers = signed() | {
        "X-Alterme-Sig": "db5ecff7db5c3669dfa4ef074c28985bf5b5e7a08b3b92c5ba135649d56dff43",
        "X-Alterme-CSRF": token,
        "X-Alterme-Spheres": "home,study",
        "X-Alterme-Form-Sig": "047f1e9b269b6a842102b65cd65acd2cbc2b7c96a34f5df60a732c69f887b8cf",
    }
    assert verify_form_request(KEY, "POST", "/sources", headers, body) == (token, ("home", "study"))
    changed = body.replace(b"%20", b"+")
    assert verify_form_request(KEY, "POST", "/sources", headers, changed) is None
    for name in headers:
        for bad in (
            headers | {name: "0" * 64},
            headers | {name.lower(): headers[name]},
            {k: v for k, v in headers.items() if k != name},
        ):
            assert verify_form_request(KEY, "POST", "/sources", bad, body) is None


def test_get_form_without_spheres():
    headers = signed()
    token = "ab" * 32
    msg = f"form-v1\n{headers['X-Alterme-Sig']}\n{token}\n\n".encode()
    headers.update(
        {
            "X-Alterme-CSRF": token,
            "X-Alterme-Spheres": "",
            "X-Alterme-Form-Sig": hmac.digest(KEY, msg, "sha256").hex(),
        }
    )
    assert verify_form_request(KEY, "GET", "/status", headers, b"") == (token, ())
