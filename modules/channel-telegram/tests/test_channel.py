import asyncio
from copy import deepcopy
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import pytest

import channel
from channel import BotAPI, Channel, create_app


class Telegram:
    def __init__(self):
        self.bot = 900
        self.message = {
            "chat": {"id": 101, "type": "private"},
            "from": {"id": 101, "is_bot": False},
            "text": "Question",
        }
        self.update_id = 70
        self.polls = []
        self.sends = []
        self.counts = [3, 3]
        self.members = []
        self.fail_send = False
        self.status = {900: "administrator", 101: "creator", 102: "member"}

    async def __call__(self, method, **params):
        if method == "getMe":
            return {"id": self.bot, "is_bot": True}
        if method == "getUpdates":
            self.polls.append(params)
            return [{"update_id": self.update_id, "message": self.message}]
        if method == "getChat":
            return self.message["chat"]
        if method == "getChatMember":
            uid = params["user_id"]
            self.members.append(uid)
            return {"user": {"id": uid, "is_bot": uid == self.bot}, "status": self.status[uid]}
        if method == "getChatMemberCount":
            return self.counts.pop(0)
        if method == "sendMessage":
            self.sends.append(params)
            if self.fail_send:
                raise TimeoutError
            return {"message_id": 1}
        raise AssertionError(method)


@pytest.fixture
def api():
    return Telegram()


@pytest.fixture
def place():
    return {
        "channel": "telegram",
        "assistant": "helper",
        "address": "101",
        "id": "home",
        "members": [{"id": "alice", "accounts": ["101"]}],
        "read": ["family"],
        "write": [],
    }


@pytest.fixture
def app(place):
    return SimpleNamespace(
        instance=SimpleNamespace(name="telegram"),
        places=AsyncMock(side_effect=lambda: [deepcopy(place)]),
        call=AsyncMock(return_value={"text": "<plain>", "spheres": ["family"]}),
    )


@pytest.fixture
def group(api, place):
    api.message.update(
        chat={"id": -200, "type": "supergroup", "is_forum": True},
        message_thread_id=7,
        is_topic_message=True,
    )
    place["address"] = "-200:7"
    place["members"].append({"id": "bob", "accounts": ["102"]})


async def test_private_message(app, api, tmp_path):
    await Channel(app, api, tmp_path).poll_once()
    assert app.places.await_count == 2
    app.call.assert_awaited_once_with(
        "assistant.v1",
        "message",
        {
            "place": "home",
            "member": "alice",
            "account": "101",
            "address": "101",
            "text": "Question",
        },
        instance="helper",
        timeout=300,
    )
    assert api.sends == [
        {"text": "<plain>", "chat_id": 101, "link_preview_options": {"is_disabled": True}}
    ]
    assert api.polls == [{"offset": 0, "limit": 1, "timeout": 30, "allowed_updates": ["message"]}]


async def test_topic_and_long_reply(group, app, api, tmp_path):
    app.call.return_value["text"] = "a" * 4100
    await Channel(app, api, tmp_path).poll_once()
    assert api.members == [900, 101, 102] * 2
    assert api.counts == []
    assert app.call.await_args.args[2]["address"] == "-200:7"
    assert api.sends == [
        {
            "chat_id": -200,
            "message_thread_id": 7,
            "text": "a" * 4095 + "…",
            "link_preview_options": {"is_disabled": True},
        }
    ]


async def test_reply_outside_forum(group, app, api, place, tmp_path):
    del api.message["chat"]["is_forum"]
    del api.message["is_topic_message"]
    place["address"] = "-200"
    await Channel(app, api, tmp_path).poll_once()
    assert "message_thread_id" not in api.sends[0]


@pytest.mark.parametrize(
    "change",
    [
        {"from": {"id": 101, "is_bot": True}},
        {"from": {"id": 102, "is_bot": False}},
        {"sender_chat": {}},
        {"chat": {"id": 101, "type": "channel"}},
        {"text": "  "},
        {"is_topic_message": True},
        {"is_topic_message": True, "message_thread_id": 1},
    ],
)
async def test_untrusted_sender_or_address(app, api, tmp_path, change):
    api.message.update(change)
    await Channel(app, api, tmp_path).poll_once()
    app.call.assert_not_called()
    assert not api.sends


@pytest.mark.parametrize(
    "case", ["duplicate", "accounts", "bot", "public", "count", "left", "topic"]
)
async def test_invalid_group(group, app, api, place, tmp_path, case):
    if case == "duplicate":
        app.places.side_effect = [[place, place]]
    elif case == "accounts":
        place["members"][1]["accounts"] = ["101"]
    elif case == "bot":
        api.status[900] = "member"
    elif case == "public":
        api.message["chat"]["username"] = "example"
    elif case == "count":
        api.counts = [4]
    elif case == "left":
        api.status[102] = "left"
    else:
        api.message["message_thread_id"] = 8
    await Channel(app, api, tmp_path).poll_once()
    app.call.assert_not_called()
    assert not api.sends


@pytest.mark.parametrize(
    "change",
    [
        {"channel": "other"},
        {"assistant": "other"},
        {"address": "102"},
        {"id": "other"},
        {"members": [{"id": "bob", "accounts": ["101"]}]},
        {"read": []},
    ],
)
async def test_place_changed(app, api, tmp_path, place, change):
    app.places.side_effect = [[place], [place | change]]
    await Channel(app, api, tmp_path).poll_once()
    app.call.assert_awaited_once()
    assert not api.sends


async def test_group_changed_before_send(group, app, api, tmp_path):
    api.counts = [3, 4]
    await Channel(app, api, tmp_path).poll_once()
    app.call.assert_awaited_once()
    assert not api.sends


@pytest.mark.parametrize("spheres", [None, [], "family", ["family", "other"], [False]])
async def test_uncovered_or_invalid_spheres(app, api, tmp_path, spheres):
    app.call.return_value["spheres"] = spheres
    await Channel(app, api, tmp_path).poll_once()
    assert not api.sends


async def test_uncertain_send_and_restart(app, api, tmp_path):
    api.fail_send = True
    with pytest.raises(TimeoutError):
        await Channel(app, api, tmp_path).poll_once()
    await Channel(app, api, tmp_path).poll_once()
    assert api.polls[-1]["offset"] == 71
    assert len(api.sends) == 1
    assert b"Question" not in (tmp_path / "updates.sqlite").read_bytes()
    api.bot = 901
    with pytest.raises(ValueError, match="bot changed"):
        await Channel(app, api, tmp_path).poll_once()
    assert len(api.polls) == 2


async def test_random_id_after_idle_week(app, api, tmp_path, monkeypatch):
    worker = Channel(app, api, tmp_path)
    await worker.poll_once()
    now = channel.time.time()
    monkeypatch.setattr(channel.time, "time", lambda: now + 8 * 86400)
    api.update_id = 2
    await worker.poll_once()
    assert api.polls[-1]["offset"] == 0
    assert len(api.sends) == 2


async def test_redirect_and_client_failure_are_private():
    client = MagicMock()
    api = BotAPI(client, "900:example")
    client.post.return_value.__aenter__.return_value.status = 302
    with pytest.raises(RuntimeError, match=r"^Telegram API unavailable$"):
        await api("getMe")
    assert client.post.call_args.args[0] == "https://api.telegram.org/bot900:example/getMe"
    assert client.post.call_args.kwargs["allow_redirects"] is False
    client.post.side_effect = TimeoutError("900:example Question")
    with pytest.raises(RuntimeError, match=r"^Telegram API unavailable$"):
        await api("getMe")


async def test_health_and_shutdown(tmp_path, monkeypatch, caplog):
    app = create_app(data_dir=tmp_path)
    app._instance = SimpleNamespace(secret=lambda key: "900:example")
    called = asyncio.Event()

    async def fail(self, method, **params):
        called.set()
        raise RuntimeError("900:example Question")

    monkeypatch.setattr(BotAPI, "__call__", fail)
    await app._on_start[0]()
    try:
        await asyncio.wait_for(called.wait(), timeout=1)
        health = await app.health()
        assert health["status"] == "degraded"
    finally:
        await app._on_stop[0]()
    for secret in ("900:example", "Question"):
        assert secret not in str(health) + caplog.text


async def test_missing_token(tmp_path):
    app = create_app(data_dir=tmp_path)
    app._instance = SimpleNamespace(secret=lambda key: "")
    await app._on_start[0]()
    assert (await app.health())["status"] == "failing"
    await app._on_stop[0]()


async def test_gate_unavailable_before_send(app, api, place, tmp_path):
    app.places.side_effect = [[place], TimeoutError()]
    with pytest.raises(TimeoutError):
        await Channel(app, api, tmp_path).poll_once()
    app.call.assert_awaited_once()
    assert not api.sends
