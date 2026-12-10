"""The envelope code agrees with envelope.schema.json, and builds what the schema accepts."""

import json
from pathlib import Path

import pytest
from jsonschema import Draft202012Validator

from alterme import envelope, trace, ulid
from alterme.errors import EnvelopeError

CONTRACTS = Path(__file__).resolve().parents[3] / "contracts"
SCHEMA = json.loads((CONTRACTS / "bus/v1/envelope.schema.json").read_text(encoding="utf-8"))
VALIDATOR = Draft202012Validator(SCHEMA)
EXAMPLES = sorted((CONTRACTS / "bus/v1/examples/envelope").glob("*/*.json"))


@pytest.mark.parametrize("example", EXAMPLES, ids=lambda p: f"{p.parent.name}/{p.name}")
def test_code_agrees_with_schema(example: Path):
    headers = json.loads(example.read_text(encoding="utf-8"))
    assert VALIDATOR.is_valid(headers) == (not envelope.problems(headers))


def test_built_headers_pass_schema():
    with trace.use(trace.new_root()):
        headers = envelope.build(
            instance="telegram-home",
            type="raw.record.v1",
            spheres=["personal", "family", "family"],
            subject="01JF3Z8K4M6Q2W9X7Y5T1R0V8N",
            pass_token="header.payload.signature",
            msg_id=True,
        )
    headers[envelope.SIGNATURE] = "A" * 86
    assert not list(VALIDATOR.iter_errors(headers))
    assert headers["ce-alterspheres"] == "family,personal"
    assert headers["Nats-Msg-Id"] == headers["ce-id"]
    env = envelope.parse(headers)
    assert env.instance == "telegram-home"
    assert env.spheres == ("family", "personal")


def test_outgoing_trace_continues_the_current_one():
    parent = trace.new_root()
    with trace.use(parent):
        headers = envelope.build(instance="demo", type="demo.ping.v1")
    child = trace.parse(headers["traceparent"])
    assert child is not None
    assert child.trace_id == parent.trace_id
    assert child.span_id != parent.span_id


@pytest.mark.parametrize(
    ("change", "problem"),
    [
        ({"ce-source": "telegram-home"}, "bad ce-source"),
        ({"ce-time": "2026-12-10T09:00:00+03:00"}, "bad ce-time"),
        ({"x-chat-id": "1001"}, "unknown header x-chat-id"),
        ({"ce-alterspheres": "Work"}, "bad ce-alterspheres"),
    ],
)
def test_parse_rejects(change, problem):
    headers = envelope.build(instance="demo", type="demo.ping.v1") | change
    with pytest.raises(EnvelopeError, match=problem):
        envelope.parse(headers)


def test_server_headers_are_skipped():
    headers = envelope.build(instance="demo", type="demo.ping.v1") | {"Nats-Expected-Stream": "X"}
    envelope.parse(headers)


def test_bad_values_refused_before_sending():
    with pytest.raises(ValueError, match="instance"):
        envelope.build(instance="Demo", type="demo.ping.v1")
    with pytest.raises(ValueError, match="type"):
        envelope.build(instance="demo", type="demo.ping")
    with pytest.raises(ValueError, match="sphere"):
        envelope.build(instance="demo", type="demo.ping.v1", spheres=["Work"])


def test_body_limit():
    envelope.encode_body({"text": "x" * 1000})
    with pytest.raises(ValueError, match="256 KiB"):
        envelope.encode_body({"text": "x" * (256 * 1024)})
    with pytest.raises(EnvelopeError):
        envelope.decode_body(b"\xff")


def test_ulid():
    first = ulid.new(1_765_346_400_000)
    assert ulid.is_valid(first)
    assert ulid.timestamp_ms(first) == 1_765_346_400_000
    assert ulid.new(1_765_346_400_001) > first
    assert len({ulid.new() for _ in range(1000)}) == 1000
