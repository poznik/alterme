import io
import json
import logging

from alterme import log, trace


def test_json_lines_with_trace_and_extras():
    stream = io.StringIO()
    log.setup("demo", "debug", stream)
    tp = trace.new_root()
    with trace.use(tp):
        logging.getLogger("alterme.test").info("handled", extra={"type": "demo.ping.v1"})
    try:
        raise RuntimeError("boom")
    except RuntimeError:
        logging.getLogger("alterme.test").exception("failed")
    first, second = (json.loads(line) for line in stream.getvalue().splitlines())
    assert first["level"] == "info"
    assert first["msg"] == "handled"
    assert first["trace"] == tp.trace_id
    assert first["instance"] == "demo"
    assert first["type"] == "demo.ping.v1"
    assert first["time"].endswith("Z")
    assert "trace" not in second
    assert "RuntimeError" in second["exc"]
    logging.getLogger().handlers.clear()
