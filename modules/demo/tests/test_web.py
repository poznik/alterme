import hmac
import time
from pathlib import Path

from aiohttp.test_utils import TestClient, TestServer
from alterme import Module
from alterme.instance import Instance

from app import make_web_app


async def test_only_signed_owner_gets_current_title(tmp_path: Path) -> None:
    module = Module()
    module._instance = Instance("notebook", "nats://example.com:4222", 1, tmp_path)
    key = bytes(32)
    (tmp_path / "proxy.key").write_bytes(key)
    module.config = {"title": "Первый заголовок"}
    async with TestClient(TestServer(make_web_app(module, "1.1.0"))) as client:
        denial = await client.get("/")
        assert denial.status == 403

        unix_time = str(int(time.time()))
        signed = {"X-AlterMe-Account": "example", "X-AlterMe-Time": unix_time}
        for role, status in (("viewer", 403), ("owner", 200)):
            signed["X-AlterMe-Role"] = role
            message = f"GET\n/\nexample\n{role}\n{unix_time}".encode()
            signed["X-AlterMe-Sig"] = hmac.digest(key, message, "sha256").hex()
            response = await client.get("/", headers=signed)
            assert response.status == status
        page = await response.text()
        assert "Версия 1.1.0" in page
        assert "Первый заголовок" in page

        module.config = {"title": "Второй <заголовок>"}
        response = await client.get("/", headers=signed)
        assert "Второй &lt;заголовок&gt;" in await response.text()
