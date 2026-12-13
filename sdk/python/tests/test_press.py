"""Decision 125: a press pass is good only for one executor's button call."""

import json
from pathlib import Path

import pytest

from alterme import Denied, Module
from alterme.instance import Instance
from alterme.module import _Rpc
from alterme.passes import Pass


def make_pass(kind: str, executor: str | None = None) -> Pass:
    return Pass(
        token="t",
        jti="j",
        kind=kind,
        sub="m_alice",
        place="pl_test",
        bearer="bot",
        read=frozenset(),
        write=frozenset({"family"}),
        acts=frozenset(),
        iat=0,
        exp=60,
        executor=executor,
    )


@pytest.fixture
def app(tmp_path: Path) -> Module:
    module = Module()
    module._instance = Instance(name="notes", nats_url="nats://x", contract=1, run=tmp_path)
    return module


async def noop(req):
    return None


def rpc(interface: str, method: str) -> _Rpc:
    return _Rpc(interface, method, noop, needs_pass=True)


BUTTON = rpc("button.v1", "press")
PLAN = rpc("tool.v1", "plan.commit")
NOTES = rpc("notes.v1", "edit")


def test_press_pass_reaches_own_button_call(app):
    app._check_press(BUTTON, "rpc.button.v1.press.notes", make_pass("press", "notes"))
    app._check_press(PLAN, "rpc.tool.v1.plan.commit.notes", make_pass("press", "notes"))
    app._check_press(NOTES, "rpc.notes.v1.edit.notes", make_pass("member"))
    app._check_press(NOTES, "rpc.notes.v1.edit.notes", None)


@pytest.mark.parametrize(
    ("handler", "subject", "pass_"),
    [
        (BUTTON, "rpc.button.v1.press.notes", make_pass("press", "other")),
        (BUTTON, "rpc.button.v1.press", make_pass("press", "notes")),
        (BUTTON, "rpc.button.v1.press.notes", make_pass("member")),
        (BUTTON, "rpc.button.v1.press.notes", None),
        (PLAN, "rpc.tool.v1.plan.commit.notes", make_pass("member")),
        (NOTES, "rpc.notes.v1.edit.notes", make_pass("press", "notes")),
    ],
)
def test_press_pass_refused(app, handler, subject, pass_):
    with pytest.raises(Denied):
        app._check_press(handler, subject, pass_)


def test_timezone_from_installation_file(app, tmp_path):
    assert app.instance.read_timezone().key == "UTC"
    (tmp_path / "installation.json").write_text(json.dumps({"timezone": "Europe/Berlin"}))
    assert app.instance.read_timezone().key == "Europe/Berlin"
    for bad in ("+03:00", "Europe/Nowhere", "", 3):
        (tmp_path / "installation.json").write_text(json.dumps({"timezone": bad}))
        with pytest.raises(ValueError):
            app.instance.read_timezone()


class _Msg:
    reply = ""


async def test_config_changed_rereads_timezone(app, tmp_path):
    (tmp_path / "installation.json").write_text(json.dumps({"timezone": "Asia/Tokyo"}))
    await app._on_config_changed(_Msg())
    assert app.timezone.key == "Asia/Tokyo"
