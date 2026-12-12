import json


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
