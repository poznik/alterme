"""An offline provider for the installation tests and the router's bus suite."""

import asyncio
from pathlib import Path

from alterme import Module, Unavailable
from extract_reply import extract_reply
from mail_reply import mail_reply

MANIFEST = Path(__file__).with_name("alterme.yaml")


def create_app(seen=None):
    app = Module()

    @app.rpc("llm-provider.v1", "complete")
    async def complete(req):
        if seen is not None:
            seen.append(req.body)
        model = req.body["model"]
        if model == "mail-test":
            return mail_reply(req.body)
        if model == "extract-test":
            return extract_reply(req.body)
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
