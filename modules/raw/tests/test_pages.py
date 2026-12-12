import hmac
import time
from urllib.parse import urlencode

from aiohttp.test_utils import TestClient, TestServer

from pages import make_web_app

KEY = bytes(range(32))
TOKEN = "a" * 64


def signed(body=b"", role="owner"):
    method = "POST" if body else "GET"
    stamp = str(int(time.time()))
    message = f"{method}\n/sources\nalice\n{role}\n{stamp}".encode()
    sig = hmac.digest(KEY, message, "sha256").hex()
    prefix = f"form-v1\n{sig}\n{TOKEN}\nfamily,work\n"
    return {
        "Content-Type": "application/x-www-form-urlencoded",
        "X-AlterMe-Account": "alice",
        "X-AlterMe-Role": role,
        "X-AlterMe-Time": stamp,
        "X-AlterMe-Sig": sig,
        "X-AlterMe-CSRF": TOKEN,
        "X-AlterMe-Spheres": "family,work",
        "X-AlterMe-Form-Sig": hmac.digest(KEY, prefix.encode() + body, "sha256").hex(),
    }


async def test_inheritance_confirmation_must_match_parent_rule(store, seed, tmp_path):
    await seed(sphere="family")
    parent, folder = await store.list_sources()
    await store.set_rule(parent["id"], parent["revision"], "skip", None, confirm_count=0)
    parent, folder = await store.list_sources()
    key = tmp_path / "proxy.key"
    key.write_bytes(KEY)
    app = make_web_app(store, key, lambda: None)
    async with TestClient(TestServer(app)) as client:
        fields = {
            "_csrf": TOKEN,
            "id": folder["id"],
            "revision": folder["revision"],
            "rule": "inherit",
            "confirm_count": 1,
        }
        fields["parent_revision"] = parent["revision"]
        await store.set_rule(parent["id"], parent["revision"], "read", "work")
        body = urlencode(fields).encode()
        response = await client.post("/sources", data=body, headers=signed(body))
        assert "изменился" in await response.text()
        assert (await store.list_sources())[1]["sphere"] == "family"


async def test_settings_are_signed_and_do_not_show_content(store, seed, tmp_path):
    key = tmp_path / "proxy.key"
    key.write_bytes(KEY)
    changes = []
    await seed(text="private test body", attachment=b"private example")
    await store.check_source(
        "mail", {"key": "inbox", "kind": "folder", "title": "<script>unsafe()</script>"}
    )
    _, row = await store.list_sources()
    app = make_web_app(store, key, lambda: changes.append(True))
    async with TestClient(TestServer(app)) as client:
        assert (await client.get("/sources")).status == 403
        assert (await client.get("/sources", headers=signed(role="member"))).status == 403
        assert (await client.get("/sources?q=x", headers=signed())).status == 403
        html = await (await client.get("/sources", headers=signed())).text()
        assert "&lt;script&gt;" in html and "<script>" not in html
        assert "private test body" not in html and "private example" not in html
        assert 'value="read:family" selected' in html
        fields = {"_csrf": TOKEN, "id": row["id"], "revision": row["revision"]}

        async def submit(rule, **kw):
            body = urlencode({**fields, "rule": rule, **kw}).encode()
            resp = await client.post("/sources", data=body, headers=signed(body))
            assert resp.status == 200
            return await resp.text()

        form = urlencode({**fields, "rule": "read:work"}).encode()
        bad = form.replace(b"work", b"family")
        assert (await client.post("/sources", data=bad, headers=signed(form))).status == 403
        assert "не сохранены" in await submit("read:unknown")
        assert "Подтвердить остановку" in await submit("skip")
        assert not changes
        assert "изменился" in await submit("skip", confirm_count=0)
        assert "Правило сохранено" in await submit("skip", confirm_count=1)
        assert "изменился" in await submit("read:work")
        assert len(changes) == 1
        assert (await store.list_sources())[1]["mode"] == "skip"
