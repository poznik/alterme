"""Verify the wire format against the NKey implementation."""

import base64
import hashlib

import nkeys
import pytest

from alterme.proof import sign_request

SEED = nkeys.encode_seed(bytes(range(32)), nkeys.PREFIX_BYTE_USER)
SUBJECT = "rpc.demo.v1.notes.create.demo"
HEADERS = {
    "ce-id": "01JF3Z8K4M6Q2W9X7Y5T1R0V8N",
    "ce-source": "alterme://assistant",
    "ce-type": "demo.notes.create.v1",
    "ce-time": "2026-12-10T09:00:00Z",
    "ce-alterpass": "header.payload.signature",
}


@pytest.mark.parametrize("spheres", [None, "work,family"])
def test_signature_uses_exact_wire_fields(spheres):
    headers = HEADERS.copy()
    if spheres is not None:
        headers["ce-alterspheres"] = spheres
    body = '{"text": "пример"}'.encode()
    expected = (
        "alterme-rpc-v1\nrpc.demo.v1.notes.create.demo\n"
        "01JF3Z8K4M6Q2W9X7Y5T1R0V8N\nalterme://assistant\ndemo.notes.create.v1\n"
        f"2026-12-10T09:00:00Z\n{spheres or ''}\nheader.payload.signature\n"
        f"{hashlib.sha256(body).hexdigest()}"
    ).encode()
    reference = nkeys.from_seed(SEED).sign(expected)
    assert sign_request(SEED, SUBJECT, headers, body) == (
        base64.urlsafe_b64encode(reference).rstrip(b"=").decode()
    )


@pytest.mark.parametrize("field", [None, *HEADERS, "ce-alterspheres"])
@pytest.mark.parametrize("line_break", ["\r", "\n"])
def test_signature_rejects_line_breaks(field, line_break):
    subject = SUBJECT
    headers = HEADERS | {"ce-alterspheres": "family"}
    if field is None:
        subject += line_break
    else:
        headers[field] += line_break
    with pytest.raises(ValueError, match="line break"):
        sign_request(SEED, subject, headers, b"{}")
