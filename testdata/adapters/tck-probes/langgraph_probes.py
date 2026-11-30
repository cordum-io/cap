"""TCK probe workloads for cap-adapter-langgraph, driven by `cap-framework-tck __shim`.

The harness's adapter config registers each factory under its capability
(tck-succeed, tck-fail, ...); a packet selects a probe only through that exact key.
Every probe's first node emits the progress marker `invoked`. Probes read no
environment variables, files or packet fields.
"""
import asyncio
from typing import TypedDict

import cap
from langgraph.config import get_stream_writer
from langgraph.graph import END, START, StateGraph
from pydantic import BaseModel, ConfigDict


class ProbeInput(BaseModel):
    """Accepts any input object and keeps none of it."""
    model_config = ConfigDict(extra="ignore")


class State(TypedDict, total=False):
    done: bool


def _progress(marker: str) -> None:
    get_stream_writer()({"cap.progress": marker})


async def invoked(state: State) -> State:
    _progress("invoked")
    return {}


async def succeed(state: State) -> State:
    return {"done": True}


async def fail(state: State) -> State:
    raise RuntimeError("tck-fail probe")


async def fail_retryable(state: State) -> State:
    raise cap.JobFailure(1001, retryable=True)


async def fail_fatal(state: State) -> State:
    raise cap.JobFailure(1002, retryable=False)


async def progress_again(state: State) -> State:
    _progress("progressed")
    return {"done": True}


async def wait_for_cancel(state: State) -> State:
    await asyncio.sleep(60)
    return {"done": True}


def _probe(node):
    def factory():
        graph = StateGraph(State)
        graph.add_node("invoked", invoked)
        graph.add_node(node.__name__, node)
        graph.add_edge(START, "invoked")
        graph.add_edge("invoked", node.__name__)
        graph.add_edge(node.__name__, END)
        return graph.compile()
    return factory


build_succeed = _probe(succeed)
build_fail = _probe(fail)
build_fail_retryable = _probe(fail_retryable)
build_fail_fatal = _probe(fail_fatal)
build_progress_twice = _probe(progress_again)
build_wait_for_cancel = _probe(wait_for_cancel)
