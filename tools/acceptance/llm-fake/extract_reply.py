import json
import re

TASK = re.compile(r"^Задача: (.+?) до (\d{4}-\d{2}-\d{2})$")
MOVE = re.compile(r"^Перенос: (\d{4}-\d{2}-\d{2})$")


def extract_reply(body):
    """Read the builder's JSON prompt and answer like a careful model would."""
    payload = json.loads(body["messages"][-1]["content"])
    opens = payload["open"]
    items = []
    for letter in payload["new"]:
        for line in letter["text"].splitlines():
            line = line.strip()
            if task := TASK.match(line):
                items.append(
                    {"ref": None, "kind": "task", "text": task[1], "due": task[2], "status": "open"}
                )
            elif (move := MOVE.match(line)) and opens:
                first = opens[0]
                items.append(
                    {
                        "ref": first["ref"],
                        "kind": first["kind"],
                        "text": first["text"],
                        "due": move[1],
                        "status": "open",
                    }
                )
    return {
        "content": json.dumps({"items": items}, ensure_ascii=False),
        "tool_calls": [],
        "usage": {"input": 10, "output": 2},
    }
