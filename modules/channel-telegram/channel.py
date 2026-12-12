"""Receive text updates from one Telegram bot and reply in the verified conversation."""
# ruff: noqa: RUF001 -- Russian health messages use Cyrillic letters.

import asyncio
import hashlib
import re
import sqlite3
import time
from contextlib import closing, suppress
from pathlib import Path

import aiohttp
from alterme import Module, Request

POLL_SECONDS = 30
# Telegram keeps updates for up to 24 h and may restart numbering after a week.
CURSOR_TTL = 2 * 86400


class BotAPI:
    def __init__(self, client, token):
        self.client = client
        self.url = f"https://api.telegram.org/bot{token}/"

    async def __call__(self, method, **params):
        # The URL contains a secret. Never follow redirects or propagate client errors.
        try:
            async with self.client.post(
                self.url + method,
                json=params,
                allow_redirects=False,
                timeout=aiohttp.ClientTimeout(total=params.get("timeout", 0) + 10),
            ) as response:
                if response.status == 200:
                    data = await response.json()
                    if data["ok"] is True:
                        return data["result"]
        except (aiohttp.ClientError, OSError, KeyError, TypeError, ValueError):
            pass
        raise RuntimeError("Telegram API unavailable")


def _positive(value):
    return type(value) is int and value > 0


def _sender(message):
    chat = message["chat"]
    user = message.get("from", {})
    text = message.get("text")
    if (
        "sender_chat" in message
        or user.get("is_bot") is not False
        or not _positive(user.get("id"))
        or not isinstance(text, str)
        or not text.strip()
        or type(chat["id"]) is not int
    ):
        return None
    if chat["type"] == "private":
        if chat["id"] != user["id"]:
            return None
    elif chat["type"] not in ("group", "supergroup") or chat["id"] >= 0:
        return None

    address = str(chat["id"])
    if message.get("is_topic_message"):
        thread = message.get("message_thread_id")
        if not _positive(thread):
            return None
        address += f":{thread}"
    elif "message_thread_id" in message and chat.get("is_forum"):
        return None
    return address, str(user["id"])


def _members(place):
    owners = {}
    seen = set()
    for member in place["members"]:
        mid = member["id"]
        accounts = member["accounts"]
        if not mid or mid in seen or not isinstance(accounts, list) or not accounts:
            return {}
        seen.add(mid)
        for account in accounts:
            if not re.fullmatch("[1-9][0-9]*", account) or account in owners:
                return {}
            owners[account] = mid
    return owners


class Channel:
    def __init__(self, app, api, data_dir):
        self.app = app
        self.api = api
        self.path = data_dir / "updates.sqlite"
        self.bot_id = None

    def _checkpoint(self, offset=None):
        # Bind the volume to the bot, independent of token rotation. Store no messages.
        identity = hashlib.sha256(str(self.bot_id).encode()).hexdigest()
        now = int(time.time())
        with closing(sqlite3.connect(self.path)) as db, db:
            db.execute(
                "CREATE TABLE IF NOT EXISTS cursor (bot TEXT, offset INTEGER, saved INTEGER)"
            )
            db.execute("BEGIN IMMEDIATE")
            row = db.execute("SELECT bot, offset, saved FROM cursor").fetchone()
            if row is None and offset is None:
                db.execute("INSERT INTO cursor VALUES (?, 0, ?)", (identity, now))
                return 0
            if row is None or row[0] != identity:
                raise ValueError("bot changed")
            current = row[1] if now - row[2] < CURSOR_TTL else 0
            if offset is None:
                return current
            if offset <= current:
                raise ValueError("stale update")
            db.execute("UPDATE cursor SET offset = ?, saved = ?", (offset, now))

    async def poll_once(self):
        if self.bot_id is None:
            bot = await self.api("getMe")
            if bot["is_bot"] is not True or not _positive(bot["id"]):
                raise ValueError("invalid bot")
            self.bot_id = bot["id"]
        offset = self._checkpoint()
        updates = await self.api(
            "getUpdates",
            offset=offset,
            limit=1,
            timeout=POLL_SECONDS,
            allowed_updates=["message"],
        )
        if not updates:
            return
        update = updates[0]
        uid = update["update_id"]
        if type(uid) is not int or uid < offset:
            return
        # Commit before dispatch. A crash or uncertain send must never replay a reply.
        self._checkpoint(uid + 1)
        if "message" in update:
            await self._handle(update["message"])

    async def _group_matches(self, chat, owners):
        cid = chat["id"]
        info = await self.api("getChat", chat_id=cid)
        if (
            info["id"] != cid
            or info["type"] != chat["type"]
            or info.get("username")
            or info.get("active_usernames")
            or info.get("linked_chat_id")
            or str(self.bot_id) in owners
        ):
            return False
        for uid in (self.bot_id, *map(int, owners)):
            member = await self.api("getChatMember", chat_id=cid, user_id=uid)
            user = member["user"]
            bot = uid == self.bot_id
            if (
                not _positive(user["id"])
                or user["id"] != uid
                or user["is_bot"] is not bot
                or member["status"] not in ("creator", "administrator", "member")
                or (bot and member["status"] != "administrator")
            ):
                return False
        count = await self.api("getChatMemberCount", chat_id=cid)
        return type(count) is int and count == len(owners) + 1

    async def _resolve(self, chat, address, account):
        matches = [
            p
            for p in await self.app.places()
            if p["channel"] == self.app.instance.name and p["address"] == address
        ]
        if len(matches) != 1:
            return None
        place = matches[0]
        owners = _members(place)
        if not place["id"] or not place.get("assistant") or account not in owners:
            return None
        if chat["type"] == "private":
            if len(place["members"]) != 1:
                return None
        elif not await self._group_matches(chat, owners):
            return None
        return place, owners[account]

    async def _handle(self, message):
        sender = _sender(message)
        if not sender:
            return
        address, account = sender
        chat = message["chat"]
        binding = await self._resolve(chat, address, account)
        if not binding:
            return
        place, member = binding
        reply = await self.app.call(
            "assistant.v1",
            "message",
            dict(
                place=place["id"],
                member=member,
                account=account,
                address=address,
                text=message["text"],
            ),
            instance=place["assistant"],
            timeout=300,
        )
        text, spheres = reply.get("text"), reply.get("spheres")
        if (
            not isinstance(text, str)
            or not text.strip()
            or not isinstance(spheres, list)
            or not spheres
            or not all(isinstance(s, str) and s for s in spheres)
            or not isinstance(place["read"], list)
            or not set(spheres).issubset(place["read"])
            or await self._resolve(chat, address, account) != binding
        ):
            return
        params = {
            "chat_id": chat["id"],
            "text": text if len(text) <= 4096 else text[:4095] + "…",
            "link_preview_options": {"is_disabled": True},
        }
        if message.get("is_topic_message"):
            params["message_thread_id"] = message["message_thread_id"]
        await self.api("sendMessage", **params)


def create_app(*, data_dir: Path = Path("/data")) -> Module:
    app = Module()
    worker = None
    health = ("degraded", "Ожидается подключение к Telegram")

    async def run(token):
        nonlocal health
        async with aiohttp.ClientSession(cookie_jar=aiohttp.DummyCookieJar()) as client:
            channel = Channel(app, BotAPI(client, token), data_dir)
            while True:
                try:
                    await channel.poll_once()
                    health = ("ok", "")
                except Exception:
                    health = ("degraded", "Не удалось получить или обработать сообщение Telegram")
                    await asyncio.sleep(5)

    @app.on_start
    async def start():
        nonlocal worker, health
        try:
            token = app.instance.secret("bot_token")
            if not re.fullmatch(r"[0-9]+:[A-Za-z0-9_-]+", token):
                raise ValueError
        except (OSError, ValueError):
            health = ("failing", "Задайте токен бота Telegram")
            return
        worker = asyncio.create_task(run(token))

    @app.check("telegram")
    async def check():
        return health

    @app.rpc("channel.v1", "capabilities")
    async def capabilities(req: Request):
        return {"text": True, "topics": True, "markup": False, "max_length": 4096}

    @app.on_stop
    async def stop():
        if worker is not None:
            worker.cancel()
            with suppress(asyncio.CancelledError):
                await worker

    return app


if __name__ == "__main__":
    create_app().run()
