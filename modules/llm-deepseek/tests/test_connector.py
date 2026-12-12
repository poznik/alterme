import json
import re
from pathlib import Path
from unittest.mock import AsyncMock, MagicMock

import aiohttp
import pytest
from alterme import BadRequest, Module, Unavailable
from alterme.testing import NoTestNats, nats_server, require_nats, run_module

from connector import INTERFACE, complete, create_app

KEY = "test-key"


@pytest.fixture
def body():
    return {
        "model": "deepseek-flash",
        "messages": [{"role": "user", "content": "private text"}],
        "tools": [],
        "timeout_ms": 1500,
        "max_tokens": 64,
    }


@pytest.fixture
def post(monkeypatch):
    reply = {"role": "assistant", "content": "ok", "reasoning_content": "private reasoning"}
    response = MagicMock(status=200)
    response.json = AsyncMock(
        return_value={
            "choices": [{"message": reply, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
        }
    )
    mock = MagicMock()
    mock.return_value.__aenter__.return_value = response
    monkeypatch.setattr(aiohttp.ClientSession, "post", mock)
    return mock, response


async def test_tools_round_trip(body, post):
    http, response = post
    body["tools"] = [
        {"name": name, "description": "Поиск", "schema": {"type": "object"}}
        for name in ("raw.find", "raw_find")
    ]
    choice = response.json.return_value["choices"][0]

    async def reply():
        tools = http.call_args.kwargs["json"]["tools"]
        names = [tool["function"]["name"] for tool in tools]
        assert names[0] != names[1]
        assert all(re.fullmatch(r"[a-zA-Z0-9_-]{1,128}", name) for name in names)
        assert tools[0]["function"]["parameters"] == {"type": "object"}
        choice["finish_reason"] = "tool_calls"
        choice["message"].update(
            content=None,
            tool_calls=[
                {
                    "id": "c1",
                    "type": "function",
                    "function": {"name": names[0], "arguments": '{"q":"Алиса"}'},
                }
            ],
        )
        return response.json.return_value

    response.json.side_effect = reply
    answer = await complete(body, KEY)
    assert answer == {
        "content": "",
        "tool_calls": [{"id": "c1", "name": "raw.find", "arguments": {"q": "Алиса"}}],
        "usage": {"input": 5, "output": 3},
    }
    http.assert_called_once()
    assert http.call_args.args == ("https://api.deepseek.com/chat/completions",)
    kwargs = http.call_args.kwargs
    assert kwargs["allow_redirects"] is False
    assert kwargs["headers"] == {"Authorization": f"Bearer {KEY}"}
    payload = kwargs["json"]
    assert payload["thinking"] == {"type": "disabled"}
    assert payload["max_tokens"] == 64
    assert payload["stream"] is False
    assert payload["model"] == body["model"]

    body["messages"].extend(
        [
            {"role": "assistant", "content": "", "tool_calls": answer["tool_calls"]},
            {"role": "tool", "content": "result", "tool_call_id": "c1", "spheres": ["private"]},
        ]
    )
    response.json.side_effect = None
    choice.update(finish_reason="stop", message={"role": "assistant", "content": "done"})
    assert await complete(body, KEY) == {
        "content": "done",
        "tool_calls": [],
        "usage": {"input": 5, "output": 3},
    }
    messages = http.call_args.kwargs["json"]["messages"]
    call = messages[1]["tool_calls"][0]
    assert call["id"] == "c1"
    assert call["function"]["name"] == payload["tools"][0]["function"]["name"]
    assert json.loads(call["function"]["arguments"]) == {"q": "Алиса"}
    assert messages[-1] == {"role": "tool", "content": "result", "tool_call_id": "c1"}


@pytest.mark.parametrize(
    ("status", "code"),
    [
        (307, "provider_error"),
        (401, "auth"),
        (402, "quota"),
        (429, "rate"),
        (500, "provider_error"),
    ],
)
async def test_http_failure(body, post, status, code):
    http, response = post
    response.status = status
    with pytest.raises(Unavailable) as error:
        await complete(body, KEY)
    assert error.value.code == code
    response.json.assert_not_called()
    http.assert_called_once()


@pytest.mark.parametrize(
    ("failure", "code"),
    [
        (TimeoutError, "timeout"),
        (aiohttp.ClientError, "provider_error"),
        (ValueError, "bad_output"),
    ],
)
async def test_redact_failure(body, post, caplog, failure, code):
    http, response = post
    response.json.side_effect = failure(f"{KEY} private text")
    with pytest.raises(Unavailable) as error:
        await complete(body, KEY)
    assert error.value.body() == {"code": code, "message": "unavailable"}
    assert error.value.__context__ is None
    assert KEY not in caplog.text and "private text" not in caplog.text
    http.assert_called_once()


@pytest.mark.parametrize("field", ["tokens", "content", "truncated", "unknown_tool"])
async def test_bad_output(body, post, field):
    _, response = post
    data = response.json.return_value
    data["usage"]["other"] = "private-text"
    choice = data["choices"][0]
    if field == "tokens":
        data["usage"]["prompt_tokens"] = True
    elif field == "content":
        choice["message"]["content"] = None
    elif field == "truncated":
        choice["finish_reason"] = "length"
    else:
        choice["finish_reason"] = "tool_calls"
        choice["message"]["tool_calls"] = [
            {
                "type": "function",
                "id": "c2",
                "function": {"name": "unknown", "arguments": "{}"},
            }
        ]
    with pytest.raises(Unavailable) as error:
        await complete(body, KEY)
    assert error.value.code == "bad_output"
    if field == "tokens":
        assert error.value.details is None
    else:
        assert error.value.details == {"usage": {"input": 5, "output": 3}}


async def test_missing_key_and_invalid_input(body, post):
    http, _ = post
    with pytest.raises(Unavailable) as error:
        await complete(body, None)
    assert error.value.code == "auth"
    with pytest.raises(BadRequest):
        await complete({**body, "url": "https://example.com"}, KEY)
    with pytest.raises(BadRequest):
        await complete({**body, "timeout_ms": 0}, KEY)
    http.assert_not_called()


async def test_addressed_rpc(body, post):
    try:
        server = nats_server()
    except NoTestNats as exc:
        if require_nats():
            raise
        pytest.skip(str(exc))
    http, _ = post
    methods = ["complete", "status", "capabilities"]
    router = {"id": "ai-router", "uses": {"rpc": [{"interface": INTERFACE, "methods": methods}]}}
    async with (
        run_module(
            create_app(),
            instance="model-a",
            manifest=Path(__file__).parents[1] / "alterme.yaml",
            server=server,
            secrets={"api_key": KEY},
        ),
        run_module(Module(), instance="router", manifest=router, server=server) as caller,
    ):
        assert await caller.call(INTERFACE, "status", {}, instance="model-a") == {"status": "ok"}
        caps = await caller.call(INTERFACE, "capabilities", {}, instance="model-a")
        assert caps["tools"] and body["model"] in caps["models"]
        http.assert_not_called()
        answer = await caller.call(INTERFACE, "complete", body, instance="model-a")
        assert answer == {"content": "ok", "tool_calls": [], "usage": {"input": 5, "output": 3}}
        http.assert_called_once()
        assert http.call_args.kwargs["headers"] == {"Authorization": f"Bearer {KEY}"}
