"""Offline HTTPS endpoints for the two real HTTP clients in the test catalog."""

import json
import ssl
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from mail_reply import mail_reply


def complete(payload):
    tools = {}
    for entry in payload.get("tools", []):
        name = entry["function"]["name"]
        tools[name.split("_", 1)[1].replace("_", ".")] = name
    result = mail_reply({"tools": [{"name": t} for t in tools], "messages": payload["messages"]})
    calls = [
        {
            "id": call["id"],
            "type": "function",
            "function": {"name": tools[call["name"]], "arguments": json.dumps(call["arguments"])},
        }
        for call in result["tool_calls"]
    ]
    message = {"role": "assistant", "tool_calls": calls, "content": result["content"]}
    return {
        "choices": [{"message": message, "finish_reason": "tool_calls" if calls else "stop"}],
        "usage": {"prompt_tokens": 10, "completion_tokens": 2},
    }


def telegram(method, body):
    if method == "getMe":
        return {"id": 900, "is_bot": True}
    if method == "getUpdates":
        for _ in range(50):
            if (root / "update").exists():
                update = json.loads((root / "update").read_text())
                if update["update_id"] >= body["offset"]:
                    return [update]
            time.sleep(0.1)
        return []
    if method == "getChat":
        return {"id": -201, "type": "group"}
    if method == "getChatMemberCount":
        return 3
    if method == "getChatMember":
        uid = body["user_id"]
        return {
            "user": {"id": uid, "is_bot": uid == 900},
            "status": "administrator" if uid == 900 else "member",
        }
    if method == "sendMessage":
        (root / "reply.tmp").write_text(json.dumps(body))
        (root / "reply.tmp").replace(root / "reply")
        return {"message_id": 1}
    raise ValueError("unexpected method")


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/chat/completions":
            with (root / "requests").open("a") as out:
                print(json.dumps(body), file=out)
            if (root / "unavailable").exists():
                self.send_error(503)
                return
            result = complete(body)
        elif self.path.startswith("/bot900:example/"):
            result = {"ok": True, "result": telegram(self.path.split("/")[-1], body)}
        else:
            self.send_error(404)
            return
        try:
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps(result).encode())
        except (BrokenPipeError, ConnectionResetError, ssl.SSLEOFError):
            # Suspending the channel for a snapshot cancels its pending long poll.
            if not self.path.endswith("/getUpdates"):
                raise


if __name__ == "__main__":
    root = Path(sys.argv[1])
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(root / "ca.pem", root / "key.pem")
    with ThreadingHTTPServer((sys.argv[2], 0), Handler) as server:
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        (root / "http").write_text(str(server.server_port))
        server.serve_forever()
