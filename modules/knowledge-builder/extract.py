"""The model prompt and a strict reading of its answer."""
# ruff: noqa: RUF001 -- the prompt is Russian and uses Cyrillic letters.

import json
import re
from datetime import datetime, time, timedelta

KINDS = ("task", "commitment", "event", "decision", "question", "news", "note")
PREVIOUS = 3
PREVIOUS_CHARS = 1500

SYSTEM = """Ты извлекаешь из писем дела для личного помощника.
На входе JSON: open — уже известные открытые записи ветки, previous — до трёх
предыдущих писем ветки в сокращении, new — новые письма. Извлекай только то, что
следует из новых писем: задачи, обязательства, встречи, решения, вопросы.
Ответь одним объектом JSON без пояснений:
{"items": [{"ref": "i1" или null, "kind": "task", "text": "суть в одну строку",
"details": "", "due": "2026-12-20" или "2026-12-20T15:00:00+01:00" или null,
"status": "open" или "done"}]}
ref указывай, когда письмо уточняет, переносит или закрывает запись из open:
тогда передай её новые поля целиком. kind — одно из: task, commitment, event,
decision, question, news, note. Нечего извлечь — {"items": []}."""


def _clip(text, limit):
    text = text.strip()
    return text if len(text) <= limit else text[: max(0, limit - 1)] + "…"


def _letter(row, limit):
    body = row.get("body") or {}
    author = body.get("author") or {}
    return {
        "at": row["at"],
        "from": author.get("name") or author.get("address") or "",
        "subject": body.get("subject") or "",
        "text": _clip(body.get("text") or "", limit),
    }


def prompt(new, previous, opens, limit):
    """Messages within ``limit`` characters: new letters first, then open items, then context."""
    budget = max(1000, limit - len(SYSTEM))
    # New letters take at most three fifths, so open items and context still fit.
    share = max(200, budget * 3 // 5 // max(1, len(new)) - 200)
    payload = {"open": [], "previous": [], "new": [_letter(row, share) for row in new]}
    used = len(json.dumps(payload, ensure_ascii=False))
    for ref, item in opens.items():
        entry = {"ref": ref, "kind": item["kind"], "text": item["text"], "due": item["due"]}
        size = len(json.dumps(entry, ensure_ascii=False)) + 2
        if used + size > budget:
            break
        payload["open"].append(entry)
        used += size
    for row in reversed(previous[-PREVIOUS:]):
        entry = _letter(row, PREVIOUS_CHARS)
        size = len(json.dumps(entry, ensure_ascii=False)) + 2
        if used + size > budget:
            break
        payload["previous"].insert(0, entry)
        used += size
    return [
        {"role": "system", "content": SYSTEM},
        {"role": "user", "content": json.dumps(payload, ensure_ascii=False)},
    ]


def _due(value, zone):
    if value is None:
        return None
    if not isinstance(value, str):
        raise ValueError("due")
    if re.fullmatch(r"\d{4}-\d{2}-\d{2}", value):
        # A bare date is due by the end of that day in the installation time zone.
        day = datetime.fromisoformat(value).date()
        moment = datetime.combine(day, time(23, 59), tzinfo=zone)
    else:
        moment = datetime.fromisoformat(value.replace("Z", "+00:00"))
        if moment.tzinfo is None:
            moment = moment.replace(tzinfo=zone)
    if moment.year < 2000 or moment > datetime.now(zone) + timedelta(days=3660):
        raise ValueError("due")
    return moment.isoformat(timespec="seconds")


def parse(content, refs, zone):
    """Items the model extracted. Raises ValueError on anything off the format."""
    text = content.strip()
    fenced = re.fullmatch(r"```(?:json)?\s*(.*?)\s*```", text, re.S)
    if fenced:
        text = fenced[1]
    data = json.loads(text)
    if not isinstance(data, dict) or not isinstance(data.get("items"), list):
        raise ValueError("items")
    out = []
    for item in data["items"][:20]:
        if not isinstance(item, dict):
            raise ValueError("item")
        ref = item.get("ref")
        if ref is not None and ref not in refs:
            raise ValueError("ref")
        kind = item.get("kind")
        if kind not in KINDS:
            raise ValueError("kind")
        text = item.get("text")
        if not isinstance(text, str) or not text.strip():
            raise ValueError("text")
        details = item.get("details") or ""
        if not isinstance(details, str):
            raise ValueError("details")
        status = item.get("status", "open")
        if status not in ("open", "done"):
            raise ValueError("status")
        out.append(
            {
                "ref": ref,
                "kind": kind,
                "text": _clip(text, 2000),
                "details": _clip(details, 20000),
                "due": _due(item.get("due"), zone),
                "status": status,
            }
        )
    return out
