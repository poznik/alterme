"""Validate both sides of complete before using any caller or connector data."""

import re
from pathlib import Path

import yaml
from alterme import BadRequest, Denied, ulid
from alterme.envelope import SPHERE_RE
from alterme.instance import manifest_path
from jsonschema import Draft202012Validator

_manifest = Path(__file__).with_name("alterme.yaml")
if not _manifest.is_file():
    _manifest = manifest_path()
_CONFIG = Draft202012Validator(yaml.safe_load(_manifest.read_text(encoding="utf-8"))["config"])
_TOOL_NAME = re.compile(r"[A-Za-z][A-Za-z0-9._-]{0,127}")


def policy(config):
    if not _CONFIG.is_valid(config):
        raise ValueError("invalid routing policy")
    providers = {item["instance"]: item for item in config.get("providers", [])}
    routes = {route["op"]: route for route in config.get("routes", [])}
    if len(providers) != len(config.get("providers", [])) or len(routes) != len(
        config.get("routes", [])
    ):
        raise ValueError("ambiguous routing policy")
    for route in routes.values():
        for target in route["chain"]:
            if target["provider"] not in providers:
                raise ValueError("unknown provider")
    # Python's regex '$' can match before a final newline.
    if any("\n" in value for value in _identifiers(providers, routes)):
        raise ValueError("invalid identifier")
    return providers, routes


def _identifiers(providers, routes):
    yield from providers
    yield from routes
    for provider in providers.values():
        yield from provider["spheres"]
    for route in routes.values():
        for target in route["chain"]:
            yield target["model"]


def _require(condition):
    if not condition:
        raise BadRequest()


def _object(value, required, optional=()):
    _require(isinstance(value, dict) and required <= value.keys() <= required.union(optional))


def _name(name):
    _require(isinstance(name, str) and _TOOL_NAME.fullmatch(name))


def _calls(calls, names=None):
    _require(isinstance(calls, list))
    ids = set()
    for call in calls:
        _object(call, {"id", "name", "arguments"})
        _require(isinstance(call["id"], str) and call["id"] and call["id"] not in ids)
        _name(call["name"])
        _require(names is None or call["name"] in names)
        _require(isinstance(call["arguments"], dict))
        ids.add(call["id"])
    return ids


def _messages(history, spheres):
    _require(isinstance(history, list) and history)
    messages = []
    pending = set()
    for message in history:
        _require(isinstance(message, dict) and isinstance(message.get("content"), str))
        role = message.get("role")
        if role == "tool":
            _object(message, {"role", "content", "spheres", "tool_call_id"})
            call_id = message["tool_call_id"]
            _require(isinstance(call_id, str) and call_id in pending)
            pending.remove(call_id)
            labels = message["spheres"]
            _require(isinstance(labels, list) and labels)
            _require(all(isinstance(s, str) and SPHERE_RE.fullmatch(s) for s in labels))
            spheres.update(labels)
            message = {key: value for key, value in message.items() if key != "spheres"}
        else:
            _require(not pending)
            if role == "assistant":
                _object(message, {"role", "content"}, {"tool_calls"})
                pending = _calls(message.get("tool_calls", []))
            else:
                _require(role in ("system", "user"))
                _object(message, {"role", "content"})
        messages.append(message)
    _require(not pending)
    return messages


def request(body, labels):
    _object(body, {"op", "messages"}, {"tools", "continue"})
    _require(isinstance(body["op"], str))
    if not labels:
        raise Denied("missing spheres")
    spheres = set(labels)
    messages = _messages(body["messages"], spheres)
    tools = body.get("tools", [])
    _require(isinstance(tools, list))
    names = set()
    for tool in tools:
        _object(tool, {"name", "description", "schema"})
        _name(tool["name"])
        _require(tool["name"] not in names)
        names.add(tool["name"])
        _require(isinstance(tool["description"], str) and isinstance(tool["schema"], dict))
    if "continue" in body:
        previous = body["continue"]
        _object(previous, {"provider", "conversation"})
        _require(isinstance(previous["provider"], str))
        token = previous["conversation"]
        _require(isinstance(token, str) and ulid.PATTERN.fullmatch(token))
    return messages, tools, spheres


def job(body, labels):
    """A background job: the whole history at once, no tools and no continuation."""
    _object(body, {"op", "messages"}, {"key"})
    _require(isinstance(body["op"], str))
    key = body.get("key")
    _require(key is None or (isinstance(key, str) and 0 < len(key) <= 128 and "\n" not in key))
    if not labels:
        raise Denied("missing spheres")
    spheres = set(labels)
    messages = _messages(body["messages"], spheres)
    _require(all(m["role"] in ("system", "user", "assistant") for m in messages))
    _require(not any(m.get("tool_calls") for m in messages))
    return messages, spheres


def result(body):
    _object(body, {"op", "job"})
    _require(isinstance(body["op"], str))
    _require(isinstance(body["job"], str) and ulid.PATTERN.fullmatch(body["job"]))


def response(result, tools):
    _object(result, {"content", "tool_calls", "usage"})
    _require(isinstance(result["content"], str))
    _calls(result["tool_calls"], {tool["name"] for tool in tools})
    usage = result["usage"]
    _object(usage, {"input", "output"})
    _require(all(type(value) is int and value >= 0 for value in usage.values()))
