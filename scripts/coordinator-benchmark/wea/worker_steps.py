"""Scripted turns of a coordinator and its workers, through the session records."""
from __future__ import annotations

import pathlib
import uuid
from typing import Any

import record_rows
from capture_storage import ledger_path
from harness_requests import tool_call
from vocab_catalog import worker_unsuccessful
from wea.observers import wait_child_session
from wea.runner import _extract_refusal_code, _send_tool_call, _wait_pending, _wait_tool_result
from wea.worker_runs import (
    command_observation, job_status, latest_result, row_refusal, settled_run, started_job, undispatched_run,
)


def call_tool(
    app: Any, session_id: str, name: str, args: dict[str, Any], *, checkpoint_policy: str | None = None,
) -> tuple[str, dict[str, Any], str]:
    """Call a tool and return its id, its result and the code of a refused call or a refused row."""
    call_id, res, _ = _send_tool_call(app, session_id, name, args, checkpoint_policy=checkpoint_policy)
    return call_id, res, _extract_refusal_code(res) or row_refusal(ledger_path(app.directory), call_id)


def start_worker(
    app: Any,
    session_id: str,
    *,
    goal: str,
    paths: list[str] | None = None,
    agent_type: str = "implementer",
    worker_name: str | None = None,
    **columns: Any,
) -> tuple[str, dict[str, Any], str]:
    """Start a worker that writes the paths, or one that only reads when it has none."""
    name = worker_name or f"worker-{uuid.uuid4().hex[:8]}"
    row = record_rows.worker(
        name, agent_type, goal=goal, done_when=goal, mode="write" if paths else "read", paths=paths or ["."], **columns)
    _, res, code = call_tool(app, session_id, "command", record_rows.start(row))
    return started_job(ledger_path(app.directory), session_id, name, res, code), res, code


def instruct(app: Any, session_id: str, worker_name: str, text: str, **columns: Any) -> tuple[str, dict[str, Any], str]:
    """Instruct a worker and return the round that this opened."""
    _, res, code = call_tool(app, session_id, "command", record_rows.instruct(worker_name, text, **columns))
    return started_job(ledger_path(app.directory), session_id, worker_name, res, code), res, code


def park_wait(app: Any, session_id: str, program: str = record_rows.WORKER_CAME_BACK, *, seconds: int = 60) -> str:
    """Leave the coordinator in a wait, so that its workers' model turns come next."""
    req = _wait_pending(app, session_id)
    call_id = str(uuid.uuid4())
    app.request(
        "/harness/llm/respond",
        {"id": req["id"], "tool_calls": [tool_call(call_id, "command", record_rows.wait(program, seconds))]},
    )
    return call_id


def settle_worker(
    app: Any, db_path: pathlib.Path, child_sid: str, job_id: str, parent_sid: str, *, brief: str, leg_status: str = "complete",
) -> dict[str, Any]:
    """Deliver the worker's result and wait until its round is complete."""
    _, delivery, _ = call_tool(app, child_sid, "command", record_rows.deliver(brief, [brief], leg_status=leg_status))

    def settled() -> bool:
        status, error = job_status(db_path, job_id)
        if worker_unsuccessful(status):
            raise RuntimeError(f"worker job {job_id} ended in {status}: {error!r}")
        return status == "complete"

    app.wait_for(settled, f"worker {job_id} settled", parent_sid)
    return delivery


def run_write_worker(
    app: Any,
    db_path: pathlib.Path,
    parent_sid: str,
    *,
    goal: str,
    scope_paths: list[str],
    commands: list[str],
    worker_name: str | None = None,
    brief: str = "Applied requested workspace update.",
    leg_status: str = "complete",
    checkpoint_policy: str | None = None,
) -> dict[str, Any]:
    """Run one worker from its start to its delivered result."""
    name = worker_name or f"worker-{uuid.uuid4().hex[:8]}"
    job_id, start_res, start_code = start_worker(app, parent_sid, goal=goal, paths=scope_paths, worker_name=name)
    if not job_id:
        return undispatched_run(start_res, start_code)
    wait_id = park_wait(app, parent_sid)
    child_sid = wait_child_session(app, db_path, job_id, parent_sid)
    cmd_results = []
    for cmd in commands:
        _, res, code = call_tool(app, child_sid, "command", {"command": cmd}, checkpoint_policy=checkpoint_policy)
        cmd_results.append(command_observation(cmd, res, code))
    delivery_res = settle_worker(app, db_path, child_sid, job_id, parent_sid, brief=brief, leg_status=leg_status)
    _wait_tool_result(app, parent_sid, wait_id)
    return settled_run(
        job_id=job_id, child_sid=child_sid, worker_name=name, result_handle=latest_result(db_path, job_id),
        start_res=start_res, cmd_results=cmd_results, delivery_res=delivery_res,
    )
