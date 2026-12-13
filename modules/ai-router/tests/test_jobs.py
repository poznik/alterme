"""Background jobs: own daily limit, sphere policy, idempotent keys and restarts."""

import asyncio
from types import SimpleNamespace
from unittest.mock import AsyncMock

import pytest
from alterme import BadRequest, Denied, Request, Unavailable

import validation
from ledger import Ledger
from router import JOB_RETRY_S, QUOTA_WAIT_S, Router

ANSWER = {"content": "private-summary", "tool_calls": [], "usage": {"input": 3, "output": 4}}
OP = "assistant.summary"


def policy(*, jobs=1, requests=10, spheres=("family",)):
    return {
        "providers": [
            {
                "instance": "first",
                "spheres": list(spheres),
                "daily_requests": requests,
                "daily_jobs": jobs,
            },
            {"instance": "second", "spheres": ["family", "work"], "daily_requests": requests},
        ],
        "routes": [
            {
                "op": op,
                "max_tokens": 64,
                "timeout_ms": 1000,
                "chain": [
                    {"provider": "first", "model": "example-model"},
                    {"provider": "second", "model": "example-model"},
                ],
            }
            for op in ("assistant.chat", OP)
        ],
    }


def submit(*spheres, source="alice", key=None, op=OP):
    body = {"op": op, "messages": [{"role": "user", "content": "private-thread"}]}
    if key is not None:
        body["key"] = key
    return Request("llm.v1", "submit", body, SimpleNamespace(instance=source, spheres=spheres))


def result(job, source="alice", op=OP):
    return Request(
        "llm.v1", "result", {"op": op, "job": job}, SimpleNamespace(instance=source, spheres=())
    )


def chat():
    body = {"op": "assistant.chat", "messages": [{"role": "user", "content": "private-chat"}]}
    return Request(
        "llm.v1", "complete", body, SimpleNamespace(instance="alice", spheres=("family",))
    )


def make_router(path, config):
    app = SimpleNamespace(call=AsyncMock(return_value=ANSWER), publish=AsyncMock())
    router = Router(app, Ledger(path))
    router.configure(config)
    return router


@pytest.fixture
async def router(tmp_path):
    router = make_router(tmp_path / "usage.sqlite", policy())
    yield router
    await router.close()


async def until(router, job, *statuses, source="alice"):
    async with asyncio.timeout(2):
        while True:
            reply = router.result(result(job, source))
            if reply["status"] in statuses:
                return reply
            await asyncio.sleep(0.01)


def row(router, job):
    return router.ledger.db.execute(
        "SELECT status, tries, not_before - unixepoch(), request IS NULL FROM jobs WHERE id = ?",
        (job,),
    ).fetchone()


async def test_job_runs_under_its_own_limit_and_never_blocks_chat(router):
    first = router.submit(submit("family"))["job"]
    reply = await until(router, first, "done")
    assert reply["result"]["content"] == "private-summary"
    assert reply["result"]["provider"] == "first"
    assert reply["result"]["fallback"] == []
    wire = router.app.call.await_args
    assert wire.kwargs["instance"] == "first"
    assert wire.args[2]["tools"] == []
    assert wire.args[2]["messages"] == [{"role": "user", "content": "private-thread"}]

    # The second job waits for tomorrow's background limit: the backup provider
    # takes no jobs, and nothing is charged to conversations.
    second = router.submit(submit("family"))["job"]
    async with asyncio.timeout(2):
        while row(router, second)[2] <= 0:
            await asyncio.sleep(0.01)
    status, tries, delay, _ = row(router, second)
    assert (status, tries) == ("queued", 0)
    assert 0 < delay <= QUOTA_WAIT_S
    assert router.app.call.await_count == 1
    # A shared counter would push the tenth conversation to the backup provider.
    for _ in range(10):
        assert (await router.complete(chat()))["provider"] == "first"

    await router.close()
    events = [c.args for c in router.app.publish.await_args_list if c.args[0] == "ai.job-done.v1"]
    assert events == [("ai.job-done.v1", {"job": first, "op": OP, "status": "done"})]
    done = next(c for c in router.app.publish.await_args_list if c.args[0] == "ai.job-done.v1")
    assert done.kwargs["spheres"] == ["family"]


async def test_texts_removed_once_the_model_answers(router, tmp_path):
    job = router.submit(submit("family"))["job"]
    await until(router, job, "done")
    assert row(router, job)[3] == 1
    with router.ledger.db:
        router.ledger.db.execute("UPDATE jobs SET expires = unixepoch()")
    router.submit(submit("family", key="other"))
    assert router.ledger.db.execute(
        "SELECT count(*) FROM jobs WHERE id = ?", (job,)
    ).fetchone() == (0,)
    with pytest.raises(Denied):
        router.result(result(job))


async def test_sphere_policy_applies_at_submit(router):
    for req in (submit(), submit("family", "work"), submit("family", op="other.op")):
        with pytest.raises(Denied):
            router.submit(req)
    router.configure(policy(jobs=0))
    with pytest.raises(Denied):
        router.submit(submit("family"))
    router.configure({})
    with pytest.raises(Denied):
        router.submit(submit("family"))
    assert router.ledger.db.execute("SELECT count(*) FROM jobs").fetchone() == (0,)
    router.app.call.assert_not_called()


async def test_sphere_policy_checked_again_before_the_attempt(router):
    job = router.submit(submit("family"))["job"]
    router.configure(policy(spheres=("work",)))
    reply = await until(router, job, "failed")
    assert reply == {"job": job, "status": "failed", "reason": "policy"}
    router.app.call.assert_not_called()


@pytest.mark.parametrize(
    "body",
    [
        {"op": OP, "messages": []},
        {"op": OP, "messages": [{"role": "user", "content": "x"}], "tools": []},
        {"op": OP, "messages": [{"role": "user", "content": "x"}], "key": ""},
        {"op": OP, "messages": [{"role": "user", "content": "x"}], "key": "k" * 129},
        {"op": OP, "messages": [{"role": "user", "content": "x"}], "key": "a\n"},
        {"op": OP, "messages": [{"role": "user", "content": "x"}], "continue": {}},
        {
            "op": OP,
            "messages": [
                {"role": "user", "content": "x"},
                {
                    "role": "assistant",
                    "content": "",
                    "tool_calls": [{"id": "c", "name": "t", "arguments": {}}],
                },
                {"role": "tool", "content": "y", "tool_call_id": "c", "spheres": ["family"]},
            ],
        },
    ],
)
def test_bad_job_requests(body):
    with pytest.raises(BadRequest):
        validation.job(body, ("family",))


async def test_result_only_for_the_submitting_caller_and_op(router):
    job = router.submit(submit("family", key="thread-1"))["job"]
    assert router.submit(submit("family", key="thread-1"))["job"] == job
    assert router.submit(submit("family", key="thread-1", source="bob"))["job"] != job
    await until(router, job, "done")
    for req in (result(job, source="bob"), result(job, op="assistant.chat")):
        with pytest.raises(Denied):
            router.result(req)
    with pytest.raises(BadRequest):
        router.result(result("not-a-job"))


async def test_transient_failure_retries_later_then_fails(router):
    router.app.call.side_effect = Unavailable(code="rate", retry_after=1)
    job = router.submit(submit("family"))["job"]
    async with asyncio.timeout(2):
        while row(router, job)[1] == 0:
            await asyncio.sleep(0.01)
    status, tries, delay, _ = row(router, job)
    assert (status, tries) == ("queued", 1)
    assert JOB_RETRY_S - 2 <= delay <= JOB_RETRY_S
    assert router.result(result(job))["status"] == "queued"
    with router.ledger.db:
        router.ledger.db.execute("UPDATE jobs SET tries = 4, not_before = 0")
    router.configure(policy(jobs=10))
    router.jobs_ready.set()
    reply = await until(router, job, "failed")
    assert reply["reason"] == "rate"
    assert router.app.call.await_count == 2


async def test_restart_interrupts_running_and_resumes_queued(tmp_path):
    path = tmp_path / "usage.sqlite"
    ledger = Ledger(path)
    running = ledger.submit("alice", OP, None, {"family"}, [{"role": "user", "content": "a"}])
    queued = ledger.submit("alice", OP, None, {"family"}, [{"role": "user", "content": "b"}])
    assert ledger.take()["id"] == running
    ledger.close()

    router = make_router(path, policy(jobs=5))
    try:
        assert router.result(result(running)) == {
            "job": running,
            "status": "failed",
            "reason": "interrupted",
        }
        reply = await until(router, queued, "done")
        assert reply["result"]["content"] == "private-summary"
        sent = [c.args[2]["messages"] for c in router.app.call.await_args_list]
        assert sent == [[{"role": "user", "content": "b"}]]
    finally:
        await router.close()
    done = [c.args[1] for c in router.app.publish.await_args_list if c.args[0] == "ai.job-done.v1"]
    assert done == [
        {"job": running, "op": OP, "status": "failed"},
        {"job": queued, "op": OP, "status": "done"},
    ]


async def test_queued_job_expires_with_notice(router):
    router.configure(policy(jobs=0))
    ledger = router.ledger
    job = ledger.submit("alice", OP, None, {"family"}, [{"role": "user", "content": "a"}])
    with ledger.db:
        ledger.db.execute("UPDATE jobs SET expires = unixepoch()")
    assert ledger.take() is None
    assert router.result(result(job)) == {"job": job, "status": "failed", "reason": "expired"}
    assert ledger.next_job_event()[1] == {"job": job, "op": OP, "status": "failed"}
