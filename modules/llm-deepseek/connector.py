"""Stateless DeepSeek Chat Completions adapter."""

import json
import re

import aiohttp
from alterme import BadRequest, Module, Request, Unavailable

INTERFACE = "llm-provider.v1"
URL = "https://api.deepseek.com/chat/completions"
HTTP_ERRORS = {401: "auth", 403: "auth", 402: "quota", 429: "rate", 408: "timeout", 504: "timeout"}


def _require(condition):
    if not condition:
        raise ValueError


def _string(value):
    _require(isinstance(value, str) and value)
    return value


def _payload(body):
    _require(body.keys() == {"model", "messages", "tools", "max_tokens", "timeout_ms"})
    _require(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._:-]{0,127}", body["model"]))
    _require(type(body["max_tokens"]) is int and 1 <= body["max_tokens"] <= 8192)
    _require(type(body["timeout_ms"]) is int and 1 <= body["timeout_ms"] <= 120000)
    _require(isinstance(body["tools"], list))
    _require(isinstance(body["messages"], list) and body["messages"])

    # Prefix each function with its ordinal to disambiguate raw.find and raw_find
    # even when truncating to the provider's 128-character limit.
    aliases = {}

    def alias(name):
        if name not in aliases:
            stem = re.sub("[^A-Za-z0-9_-]", "_", _string(name))
            aliases[name] = f"t{len(aliases)}_{stem}"[:128]
        return aliases[name]

    tools = []
    for tool in body["tools"]:
        _require(isinstance(tool["description"], str) and isinstance(tool["schema"], dict))
        function = {
            "name": alias(tool["name"]),
            "description": tool["description"],
            "parameters": tool["schema"],
        }
        tools.append({"type": "function", "function": function})
    _require(len(aliases) == len(tools))
    # Only current tools can be called, even if the history contains others.
    names = {wire: name for name, wire in aliases.items()}

    messages = []
    for item in body["messages"]:
        role = item["role"]
        _require(role in ("system", "user", "assistant", "tool"))
        _require(isinstance(item["content"], str))
        message = {"role": role, "content": item["content"]}
        if role == "tool":
            message["tool_call_id"] = _string(item["tool_call_id"])
        if role == "assistant" and item.get("tool_calls"):
            calls = []
            for call in item["tool_calls"]:
                _require(isinstance(call["arguments"], dict))
                function = {
                    "name": alias(call["name"]),
                    "arguments": json.dumps(call["arguments"], allow_nan=False),
                }
                calls.append({"id": _string(call["id"]), "type": "function", "function": function})
            message["tool_calls"] = calls
        messages.append(message)

    payload = {
        "model": body["model"],
        "messages": messages,
        "max_tokens": body["max_tokens"],
        # Thinking with tools requires replaying private reasoning across turns.
        "thinking": {"type": "disabled"},
        "stream": False,
    }
    if tools:
        payload["tools"] = tools
    return payload, names


def _usage(data):
    if not isinstance(data, dict) or not isinstance(data.get("usage"), dict):
        return None
    usage = {
        "input": data["usage"].get("prompt_tokens"),
        "output": data["usage"].get("completion_tokens"),
    }
    return usage if all(type(n) is int and n >= 0 for n in usage.values()) else None


def _answer(data, names, usage):
    choice = data["choices"][0]
    message = choice["message"]
    _require(message["role"] == "assistant")
    tool_calls = message.get("tool_calls", [])
    _require(isinstance(tool_calls, list))
    _require(choice["finish_reason"] == ("tool_calls" if tool_calls else "stop"))
    content = message["content"]
    if content is None and tool_calls:
        content = ""
    _require(isinstance(content, str))
    calls = []
    for call in tool_calls:
        _require(call["type"] == "function")
        function = call["function"]
        arguments = json.loads(function["arguments"])
        _require(isinstance(arguments, dict))
        calls.append(
            {
                "id": _string(call["id"]),
                "name": names[function["name"]],
                "arguments": arguments,
            }
        )
    _require(usage is not None)
    result = {"content": content, "tool_calls": calls, "usage": usage}
    # Reject non-finite numbers and lone surrogates before SDK serialization.
    json.dumps(result, allow_nan=False, ensure_ascii=False).encode()
    return result


async def complete(body, key):
    if not key:
        raise Unavailable(code="auth")
    try:
        payload, names = _payload(body)
    except (AttributeError, KeyError, TypeError, ValueError, RecursionError):
        raise BadRequest("Некорректный запрос к модели") from None

    # Never propagate provider bodies, HTTP headers or exceptions to the bus.
    usage = None
    try:
        timeout = aiohttp.ClientTimeout(total=body["timeout_ms"] / 1000, ceil_threshold=121)
        async with (
            aiohttp.ClientSession(timeout=timeout, cookie_jar=aiohttp.DummyCookieJar()) as client,
            client.post(
                URL,
                headers={"Authorization": f"Bearer {key}"},
                json=payload,
                allow_redirects=False,
            ) as response,
        ):
            if response.status != 200:
                reason = HTTP_ERRORS.get(response.status, "provider_error")
            else:
                data = await response.json()
                usage = _usage(data)
                return _answer(data, names, usage)
    except TimeoutError:
        reason = "timeout"
    except (aiohttp.ContentTypeError, KeyError, TypeError, ValueError, IndexError, RecursionError):
        reason = "bad_output"
    except (aiohttp.ClientError, OSError):
        reason = "provider_error"
    # A truncated completion can still be billed. Forward only validated counters.
    raise Unavailable(code=reason, details={"usage": usage} if usage else None)


def create_app():
    app = Module()

    def key():
        try:
            value = app.instance.secret("api_key")
        except (OSError, UnicodeError):
            return None
        return value if re.fullmatch(r"[!-~]+", value) else None

    @app.rpc(INTERFACE, "complete")
    async def request(req: Request):
        return await complete(req.body, key())

    @app.rpc(INTERFACE, "status")
    async def status(req: Request):
        return {"status": "ok" if key() else "auth"}

    @app.rpc(INTERFACE, "capabilities")
    async def capabilities(req: Request):
        return {
            "kind": "llm",
            "models": ["deepseek-flash", "deepseek-v4-pro"],
            "tools": True,
            "stream": False,
            "context": 1048576,
        }

    return app


if __name__ == "__main__":
    create_app().run()
