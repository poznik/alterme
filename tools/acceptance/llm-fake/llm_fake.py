"""An offline provider for the installation tests and the router's bus suite."""

import asyncio
import json
from pathlib import Path

from alterme import Module, Unavailable

MANIFEST = Path(__file__).with_name("alterme.yaml")


def mail_reply(body):
    """Choose one read tool, then quote a fragment of the actual result."""
    messages = body["messages"]
    last = messages[-1]
    answer, calls = {"quotes": []}, []
    if last["role"] == "user":
        question = last["content"].lower()
        name = "records.search"
        args = {"text": "поездка" if "поезд" in question else "отчёт"}
        if "ветк" in question and messages[-2]["role"] == "assistant":
            links = json.loads(messages[-2]["content"])["links"]
            name, args = "records.thread", {"id": links[0].split("/")[-2]}
        if name in {tool["name"] for tool in body["tools"]}:
            calls.append({"name": name, "id": "call_1", "arguments": args})
    elif last["role"] == "tool":
        records = json.loads(last["content"])["records"]
        if records:
            record = records[0]
            quote = record["text"].splitlines()[0]
            answer["quotes"].append({"link": record["link"], "quote": quote})
    return {
        "content": "" if calls else json.dumps(answer, ensure_ascii=False),
        "tool_calls": calls,
        "usage": {"input": 10, "output": 2},
    }


def create_app(seen=None):
    app = Module()

    @app.rpc("llm-provider.v1", "complete")
    async def complete(req):
        if seen is not None:
            seen.append(req.body)
        model = req.body["model"]
        if model == "mail-test":
            return mail_reply(req.body)
        if model == "offline":
            raise Unavailable(code="provider_error")
        if model == "slow":
            await asyncio.sleep(2)
        calls = []
        if req.body["tools"] and req.body["messages"][-1]["role"] == "user":
            name = req.body["tools"][0]["name"]
            calls.append({"name": name, "id": "call_1", "arguments": {}})
        return {
            "content": "" if calls else "Example",
            "tool_calls": calls,
            "usage": {"input": 10, "output": 2},
        }

    return app


if __name__ == "__main__":
    create_app().run()
