"""Direct-subscription admission precedes handler-slot backpressure."""

import asyncio
import hashlib
from types import SimpleNamespace
from unittest.mock import call, patch

import pytest

from cap.production_events import seal_production_event
from cap.dispatch_fence import FenceDecision
from test_dispatch_fence import Harness, TOPIC, dropped


def subject(h):
    return f"worker.{h.agent._sender_id}.jobs"


def message(h, attempt=1, dispatch_id="d1", worker=None, job="job-1"):
    packet = h.request(attempt, dispatch_id, worker)
    packet.job_request.job_id = job
    raw = (seal_production_event(packet, key=h.key, key_id="k1", audience=subject(h))
           if h.production else h.wire(packet))
    return SimpleNamespace(data=raw, subject=subject(h))


async def setup(production=False, block=False):
    h = Harness(production, block, max_parallel=1)
    h.agent._max_parallel = 1  # Harness's production factory ignores options.
    await h.store.set("ctx:job-1", b"{}")
    await h.agent._subscribe_handlers()
    return h


async def deliver(h, msg):
    await asyncio.wait_for(h.nats.deliver(subject(h), msg), 0.5)


async def drained(h):
    await asyncio.sleep(0)  # Let already-done tasks' bookkeeping callbacks run.
    await asyncio.wait_for(h.agent._await_handlers(None), 2)


@pytest.mark.parametrize("production", [False, True], ids=["legacy", "production"])
def test_future_attempt_drops_at_receipt(production, caplog):
    async def run():
        h = await setup(production, block=True)
        try:
            await deliver(h, message(h, 2, "active"))
            await asyncio.wait_for(h.started.wait(), 2)
            await deliver(h, message(h, 9, "future"))
            assert (h.calls, len(h.results())) == (1, 0)
            assert dropped(caplog) == ["dispatch dropped: future attempt job_id=job-1"]
        finally:
            h.release.set()
            await drained(h)
        await deliver(h, message(h, 3, "next"))
        await drained(h)
        assert (h.calls, len(h.results())) == (2, 2)
        if production:  # Only production results carry bound dispatch authority.
            assert [r.job_result.dispatch.attempt for r in h.results()] == [2, 3]
    asyncio.run(run())


async def interrupt_delivery(h, msg, case):
    if case == "closed":
        h.agent._dispatch_closed = True
        await deliver(h, msg)
        h.agent._dispatch_closed = False
    elif case == "before-start":
        # No deliver() sleep: cancel before the newly-created task's first turn.
        await h.nats.subscriptions[subject(h)](msg)
        task, = h.agent._handler_tasks
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)
        await drained(h)
    else:
        await deliver(h, message(h))
        await asyncio.wait_for(h.started.wait(), 2)
        waiting = asyncio.create_task(h.nats.deliver(subject(h), msg))
        await asyncio.sleep(0)
        assert not waiting.done()
        if case == "waiting":
            waiting.cancel()
            with pytest.raises(asyncio.CancelledError):
                await waiting
        else:
            h.agent._trust_admitting = False
        h.release.set()
        await asyncio.wait_for(asyncio.gather(waiting, return_exceptions=True), 2)
        await drained(h)
        h.agent._trust_admitting = True


@pytest.mark.parametrize("case", ["closed", "waiting", "before-start", "admissions-stopped"])
def test_never_run_dispatch_is_finished(case, caplog):
    async def run():
        h = await setup(block=True)
        msg = message(h, job="job-2")
        with patch.object(h.agent._dispatch_fence, "finish",
                          wraps=h.agent._dispatch_fence.finish) as finish:
            try:
                await interrupt_delivery(h, msg, case)
            finally:
                h.release.set()
                await drained(h)
            expected = int(case in ("waiting", "admissions-stopped"))
            assert (h.calls, len(h.results())) == (expected, expected)
            assert finish.call_args_list.count(call("job-2", ("d1", 1, h.agent._sender_id))) == 1
        await deliver(h, msg)
        await drained(h)
        assert (h.calls, len(h.results()), dropped(caplog)) == (expected + 1, expected + 1, [])
    asyncio.run(run())


@pytest.mark.parametrize("production", [False, True], ids=["legacy", "production"])
def test_inflight_duplicate_drops_then_replays(production, caplog):
    async def run():
        h = await setup(production, block=True)
        msg = message(h)
        try:
            await deliver(h, msg)
            await asyncio.wait_for(h.started.wait(), 2)
            await deliver(h, msg)
            assert (h.calls, len(h.results())) == (1, 0)
            expected = [] if production else ["dispatch dropped: in flight job_id=job-1"]
            assert dropped(caplog) == expected
        finally:
            h.release.set()
            await drained(h)
        await deliver(h, msg)
        assert (h.calls, len(h.results())) == (1, 2)
        assert h.results()[0].job_result == h.results()[1].job_result
    asyncio.run(run())


@pytest.mark.parametrize("attempt,worker,reason", [(1, None, "stale attempt"),
                                                  (3, "foreign", "wrong worker")])
def test_rejected_dispatch_does_not_wait_for_slot(attempt, worker, reason, caplog):
    async def run():
        h = await setup(block=True)
        try:
            await deliver(h, message(h, 2, "active"))
            await asyncio.wait_for(h.started.wait(), 2)
            await deliver(h, message(h, attempt, "rejected", worker))
            assert (h.calls, len(h.results())) == (1, 0)
            assert dropped(caplog) == [f"dispatch dropped: {reason} job_id=job-1"]
        finally:
            h.release.set()
            await drained(h)
    asyncio.run(run())


def test_receipt_exception_is_logged_without_escaping(caplog):
    async def run():
        h = await setup()
        with patch.object(h.agent, "_admit_request_packet", side_effect=RuntimeError("secret")):
            await deliver(h, message(h))
            await drained(h)
        assert (h.calls, len(h.results())) == (0, 0)
        record, = caplog.records
        assert record.getMessage() == "agent cleanup stage failed"
        assert record.exception_type == "RuntimeError"
        assert "secret" not in caplog.text
    asyncio.run(run())


def test_late_done_callback_cannot_finish_a_replacement_claim():
    async def run():
        h = await setup(block=True)
        packet = h.request()
        dispatch = ("d1", 1, h.agent._sender_id)
        digest = hashlib.sha256(packet.job_request.SerializeToString(deterministic=True)).digest()
        fence = h.agent._dispatch_fence
        finished = h.agent._handler_finished
        claims = []

        def reclaim(task):
            finished(task)
            # This callback precedes the receipt callback. Model an identical
            # redelivery claiming the interrupted attempt before the latter runs.
            claims.append(fence.admit("job-1", dispatch, digest, h.agent._sender_id))

        with patch.object(h.agent, "_handler_finished", side_effect=reclaim):
            await deliver(h, message(h))
        await asyncio.wait_for(h.started.wait(), 2)
        task, = h.agent._handler_tasks
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)
        await asyncio.sleep(0)
        assert claims == [(FenceDecision.RUN, "new dispatch", None)]
        assert fence.admit("job-1", dispatch, digest, h.agent._sender_id) == (
            FenceDecision.DROP, "in flight", None)
        assert (h.calls, len(h.results())) == (1, 0)
        fence.finish("job-1", dispatch)
    asyncio.run(run())
