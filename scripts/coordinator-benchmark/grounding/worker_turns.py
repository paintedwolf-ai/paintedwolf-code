"""Scripted turns that start workers and answer for them through the session records."""
from __future__ import annotations

import contextlib
import pathlib
import sqlite3
import time
import uuid
from typing import Any, Mapping, Sequence

import plan_rows
import record_rows
from harness_requests import tool_call
from vocab_catalog import worker_unsuccessful

from .sidecar_records import query_row_results, query_tool_results


def command_calls(args: Mapping[str, Any]) -> list[dict[str, Any]]:
    """One call of the command tool, with an id of its own."""
    return [tool_call(str(uuid.uuid4()), "command", dict(args))]


def wait_calls() -> list[dict[str, Any]]:
    """The coordinator's wait for a worker that finished or asks something."""
    return command_calls(record_rows.wait(record_rows.WORKER_CAME_BACK, 15))


def delivery_calls(summary: str, findings: Sequence[Mapping[str, Any]], leg_status: str = "complete") -> list[dict[str, Any]]:
    """The worker's result, which ends its round."""
    return command_calls(record_rows.deliver(summary, [summary], leg_status=leg_status, findings=list(findings)))


def worker_rounds(db_path: pathlib.Path, parent_session_id: str) -> list[dict[str, Any]]:
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        return [dict(row) for row in conn.execute(
            "SELECT id, child_session_id, status, error FROM worker_jobs WHERE parent_session_id = ? ORDER BY rowid",
            (parent_session_id,),
        )]


def wait_row_result(db_path: pathlib.Path, session_id: str, call_id: str, *, timeout: float = 30.0) -> dict[str, Any] | None:
    """What became of a command that wrote rows; None when it has no result in time."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if query_tool_results(db_path, session_id, "command", call_id):
            return query_row_results(db_path, session_id, call_id)[0]
        time.sleep(0.05)
    return None


def _command(client: Any, db_path: pathlib.Path, session_id: str, args: Mapping[str, Any], what: str, timeout: float) -> None:
    request = client.wait_pending(session_id, timeout=timeout)
    calls = command_calls(args)
    client.respond(request["id"], tool_calls=calls)
    result = wait_row_result(db_path, session_id, calls[0]["id"])
    if result is None or result["outcome"] != "completed":
        raise RuntimeError(f"{what} was not accepted: {result}")


def start_worker(
    client: Any,
    *,
    db_path: pathlib.Path,
    root_sid: str,
    agent_type: str,
    scope_mode: str,
    scope_paths: Sequence[str],
    goal: str,
    ignore_sessions: set[str],
    prompt: bool = True,
    timeout: float = 180.0,
) -> tuple[str, dict[str, Any]]:
    """Plan and start one worker; return its session and its first model turn, while the coordinator waits."""
    if prompt:
        client.send_prompt(root_sid, f"Dispatch {agent_type} to {goal}.")
    _command(client, db_path, root_sid, plan_rows.add(goal), "The plan item", timeout)
    _command(client, db_path, root_sid, record_rows.start(record_rows.worker(
        f"worker-{uuid.uuid4().hex[:8]}", agent_type, goal=goal, done_when="The declared scope is delivered.",
        mode=scope_mode, paths=scope_paths,
    )), "The worker", timeout)
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        for job in worker_rounds(db_path, root_sid):
            if worker_unsuccessful(str(job["status"] or "")):
                raise RuntimeError(f"Worker round {job['id']} ({agent_type}) ended with {job['status']}: {job['error']}")
            child = str(job["child_session_id"] or "")
            request = client.get_pending(child) if child and child not in ignore_sessions else None
            if request is not None:
                ignore_sessions.add(child)
                return child, request
        request = client.get_pending(root_sid)
        if request is not None:
            client.respond(request["id"], tool_calls=wait_calls())
        time.sleep(0.15)
    raise TimeoutError(f"The worker of {root_sid} ({agent_type}) never asked its model: {worker_rounds(db_path, root_sid)}")


def wait_worker_turn(client: Any, child_sid: str, root_sid: str, *, timeout: float = 120.0) -> dict[str, Any]:
    """The worker's next model turn, while the coordinator waits."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        request = client.get_pending(child_sid)
        if request is not None:
            return request
        request = client.get_pending(root_sid)
        if request is not None:
            client.respond(request["id"], tool_calls=wait_calls())
        time.sleep(0.15)
    raise TimeoutError(f"Timed out waiting for a model turn of {child_sid}")
