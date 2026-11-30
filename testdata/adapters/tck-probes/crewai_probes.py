"""TCK probe crews for cap-adapter-crewai, driven by `cap-framework-tck __shim`.

The harness's adapter config registers each factory under its capability
(tck-succeed, tck-fail, ...); a packet selects a probe only through that exact key.
Every crew's first task is named `invoked`, so its completion emits that progress
marker. Crews run on a deterministic BaseLLM double and make no network calls.
Probes read no environment variables, files or packet fields.
"""
import time

import cap
from pydantic import BaseModel, ConfigDict


class ProbeInput(BaseModel):
    """Accepts any input object and keeps none of it."""
    model_config = ConfigDict(extra="ignore")


def _answer(step: str) -> str:
    if step == "fail":
        raise RuntimeError("tck-fail probe")
    if step == "fail-retryable":
        raise cap.JobFailure(1001, retryable=True)
    if step == "fail-fatal":
        raise cap.JobFailure(1002, retryable=False)
    if step == "wait":
        time.sleep(60)
    return "done"


def _crew(*steps):
    from crewai import Agent, BaseLLM, Crew, Process, Task

    class ScriptedLLM(BaseLLM):
        def call(self, messages, tools=None, callbacks=None, available_functions=None,
                 from_task=None, from_agent=None, response_model=None):
            return "Final Answer: " + _answer(from_task.description)

        def supports_function_calling(self):
            return False

    agent = Agent(role="probe", goal="Return scripted outputs", backstory="Offline test double",
                  llm=ScriptedLLM(model="scripted-double"), max_retry_limit=0, max_iter=2, verbose=False)
    tasks = [Task(name=name, description=step, expected_output="scripted output", agent=agent)
             for name, step in (("invoked", "ready"),) + steps]
    return Crew(agents=[agent], tasks=tasks, process=Process.sequential, tracing=False, verbose=False)


def build_succeed():
    return _crew()


def build_fail():
    return _crew((None, "fail"))


def build_fail_retryable():
    return _crew((None, "fail-retryable"))


def build_fail_fatal():
    return _crew((None, "fail-fatal"))


def build_progress_twice():
    return _crew(("progressed", "ready"))


def build_wait_for_cancel():
    return _crew((None, "wait"))
