"""Server-rendered source settings. The browser never receives a message or pass."""
# ruff: noqa: RUF001 -- Russian UI labels contain Cyrillic letters.

import hmac
from collections.abc import Callable
from html import escape
from pathlib import Path
from urllib.parse import parse_qsl

from aiohttp import web
from alterme import BadRequest, Conflict
from alterme.proxy import verify_form_request

from store import Store

STYLE = """
*{box-sizing:border-box}body{margin:0;background:#f5f6f4;color:#192929;
font:16px/1.5 system-ui,sans-serif}main{max-width:980px;margin:auto;padding:5vh 4vw}
h1{font-size:2rem;margin:0}h2{font-size:1.1rem;margin:0}p{margin:.4rem 0 1.4rem}
section,aside{background:white;border:1px solid #d6deda;border-radius:12px;
padding:1.1rem 1.3rem;margin:1rem 0;overflow-wrap:anywhere}
article{display:flex;align-items:center;justify-content:space-between;gap:1em;
padding:1em 0;flex-wrap:wrap}article+article{border-top:1px solid #d6deda}
article:last-child{padding-bottom:.25rem}.child{padding-left:1.5em}
small{display:block;color:#485d59;margin-top:.25em}form{display:flex;gap:.5em;flex-wrap:wrap}
select,button{font:inherit;padding:.45em .7em;border:1px solid #adc1bb;border-radius:7px;
background:white;color:inherit;max-width:100%}button{background:#145747;color:white;
border-color:#145747;cursor:pointer}button:hover{background:#093b2e}
aside{border-left:5px solid #145747}aside button{background:#92301b;border-color:#92301b}
a{color:#145747;padding:.5em}strong{font-weight:620}
"""


def hidden(row: dict, csrf: str) -> str:
    parent = row["parent_revision"]
    extra = f'<input type="hidden" name="parent_revision" value="{parent}">' if parent else ""
    return (
        f'<input type="hidden" name="_csrf" value="{escape(csrf)}">'
        f'<input type="hidden" name="id" value="{escape(row["id"])}">'
        f'<input type="hidden" name="revision" value="{row["revision"]}">{extra}'
    )


def source_form(row: dict, csrf: str, spheres: tuple[str, ...]) -> str:
    options = []
    if row["parent_id"]:
        options.append(("inherit", "Как у ящика"))
    options.extend((f"read:{sphere}", f"Читать · {sphere}") for sphere in spheres)
    options.append(("skip", "Не собирать"))
    choice = "inherit" if not row["explicit"] else row["mode"]
    if choice == "read":
        choice = f"read:{row['sphere']}"
    if not any(value == choice for value, _ in options):
        options.insert(0, ("", "Выберите правило"))
    choices = "".join(
        f'<option value="{escape(value)}"{" selected" if value == choice else ""}>'
        f"{escape(label)}</option>"
        for value, label in options
    )
    name = escape(row["title"] or row["key"])
    status = {"pending": "Ждёт решения", "skip": "Сбор остановлен", "read": "Читаем"}[row["mode"]]
    if row["sphere"]:
        status += " · " + escape(row["sphere"])
    if not row["explicit"] and row["parent_id"]:
        status += " · по правилу ящика"
    depth = "child" if row["parent_id"] else "root"
    return f"""<article class="{depth}"><div><strong>{name}</strong>
<small>{escape(row["key"])} · {status}</small></div>
<form method="post">{hidden(row, csrf)}
<select required name="rule" aria-label="Правило для {name}">{choices}</select>
<button>Применить</button></form></article>"""


def render(rows: list[dict], csrf: str, spheres: tuple[str, ...], notice: str = "") -> web.Response:
    groups: dict[str, list[dict]] = {}
    for row in rows:
        groups.setdefault(row["collector"], []).append(row)
    sections = []
    for collector, items in sorted(groups.items()):
        items.sort(key=lambda r: (r["parent_id"] is not None, r["key"]))
        forms = "".join(source_form(row, csrf, spheres) for row in items)
        sections.append(f"<section><h2>{escape(collector)}</h2>{forms}</section>")
    if not sections:
        sections.append(
            "<section>Пока нет источников. Они появятся при подключении сборщика.</section>"
        )
    return web.Response(
        text=f"""<!doctype html>
<html lang="ru"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Источники · Сырьё</title><style>{STYLE}</style></head>
<body><main><h1>Источники</h1>
<p>Выберите сферу для всего ящика или задайте отдельное правило для папки.
До вашего решения сборщик не загружает письма.</p>
{notice}{"".join(sections)}</main></body></html>""",
        content_type="text/html",
    )


def make_web_app(store: Store, key_path: Path, changed: Callable[[], None]) -> web.Application:
    async def sources(request: web.Request) -> web.Response:
        try:
            key = key_path.read_bytes()
        except OSError as exc:
            raise web.HTTPServiceUnavailable() from exc
        body = await request.read()
        verified = verify_form_request(key, request.method, request.path, request.headers, body)
        if not verified or request.raw_path != "/sources":
            raise web.HTTPForbidden()
        csrf, spheres = verified
        rows = await store.list_sources()
        if request.method == "GET":
            return render(rows, csrf, spheres)
        if request.content_type != "application/x-www-form-urlencoded":
            raise web.HTTPUnsupportedMediaType()
        try:
            pairs = parse_qsl(
                body.decode(),
                strict_parsing=True,
                errors="strict",
                max_num_fields=6,
                keep_blank_values=True,
            )
            fields = dict(pairs)
            if len(fields) != len(pairs) or fields.keys() - {
                "_csrf",
                "rule",
                "id",
                "revision",
                "parent_revision",
                "confirm_count",
            }:
                raise ValueError
            if not hmac.compare_digest(fields["_csrf"].encode(), csrf.encode()):
                raise web.HTTPForbidden()
            rule = fields["rule"]
            mode, sep, sphere = rule.partition(":")
            if (mode != "read" or sphere not in spheres) and rule not in {"skip", "inherit"}:
                raise ValueError
            revision = int(fields["revision"])
            count = int(fields["confirm_count"]) if "confirm_count" in fields else None
            row = next((r for r in rows if r["id"] == fields["id"]), None)
            if row is None or row["revision"] != revision:
                raise Conflict()
            if mode == "inherit" and not row["parent_id"]:
                raise ValueError
            parent_revision = int(fields["parent_revision"]) if mode == "inherit" else None
            if mode == "inherit" and row["parent_revision"] != parent_revision:
                raise Conflict()
            stopping = mode == "skip" or (mode == "inherit" and row["parent_mode"] == "skip")
            if stopping and count is None:
                notice = f"""<aside><strong>Остановить сбор?</strong>
<p>Источник «{escape(row["title"] or row["key"])}».
Записей, которые станут недоступны, — {row["affected"]}.
История сохранится до отдельного решения об удалении.</p>
<form method="post">{hidden(row, csrf)}
<input type="hidden" name="rule" value="{escape(rule)}">
<input type="hidden" name="confirm_count" value="{row["affected"]}">
<button>Подтвердить остановку</button><a href="">Отмена</a></form></aside>"""
                return render(rows, csrf, spheres, notice)
            await store.set_rule(
                row["id"],
                revision,
                mode,
                sphere if sep else None,
                confirm_count=count,
                parent_revision=parent_revision,
            )
            changed()
            message = "Правило сохранено."
        except Conflict:
            message = "Источник изменился. Проверьте актуальные данные и повторите выбор."
        except (ValueError, KeyError, BadRequest):
            message = "Проверьте выбранное правило и сферу. Изменения не сохранены."
        return render(
            await store.list_sources(), csrf, spheres, f'<aside role="status">{message}</aside>'
        )

    site = web.Application(client_max_size=65537)
    site.router.add_get("/sources", sources, allow_head=False)
    site.router.add_post("/sources", sources)
    return site
