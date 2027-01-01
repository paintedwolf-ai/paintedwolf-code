"""Worker rounds, commands and settlement as the product recorded them."""
import contextlib
import json
import pathlib
import sqlite3
from typing import Any


def _rows(db_path: pathlib.Path, sql: str, params: tuple) -> list[tuple]:
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        return db.execute(sql, params).fetchall()


def row_refusal(db_path: pathlib.Path, call_id: str) -> str:
    """The code with which the product refused a row that this call wrote; '' when it refused none."""
    for outcomes in _rows(db_path, "SELECT commit_outcome, end_outcome FROM record_commits WHERE tool_call_id=? ORDER BY position", (call_id,)):
        for outcome in outcomes:
            refused = json.loads(outcome).get("refused") if outcome else None
            if refused:
                return str(refused["code"])
    settled = _rows(db_path, "SELECT code FROM result_decisions WHERE tool_call_id=? AND outcome IN ('conflicts', 'refused')", (call_id,))
    return str(settled[0][0]) if settled else ""


def started_job(db_path: pathlib.Path, session_id: str, worker: str, result: dict[str, Any], code: str) -> str:
    """The round that a completed start or instruction opened for the session's worker; '' for a refused one."""
    if code or result.get("outcome") != "completed":
        return ""
    rows = _rows(
        db_path,
        "SELECT j.id FROM worker_jobs j JOIN workers w ON w.child_session_id = j.child_session_id "
        "WHERE j.parent_session_id=? AND w.name=? ORDER BY j.created_at DESC, j.rowid DESC LIMIT 1",
        (session_id, worker),
    )
    return str(rows[0][0]) if rows else ""


def job_status(db_path: pathlib.Path, job_id: str) -> tuple[str, str]:
    """The status and the error of a round; empty while it has no record."""
    rows = _rows(db_path, "SELECT status, error FROM worker_jobs WHERE id=?", (job_id,))
    return (str(rows[0][0]), str(rows[0][1] or "")) if rows else ("", "")


def latest_result(db_path: pathlib.Path, job_id: str) -> str:
    """The handle of a round's result; '' when it has none."""
    rows = _rows(db_path, "SELECT id FROM worker_results WHERE worker_job_id=? ORDER BY created_at DESC LIMIT 1", (job_id,))
    return str(rows[0][0]) if rows else ""


def pending_results(content: str, *workers: str) -> dict[str, str]:
    """Exactly one result for each worker, from the printed rows of `record_rows.results_to_decide`."""
    handles: dict[str, str] = {}
    for line in content.splitlines():
        worker, separator, handle = line.partition("|")
        if not separator or worker not in workers:
            continue
        if worker in handles or not handle.strip() or handle in handles.values():
            raise RuntimeError("Ambiguous pending worker result")
        handles[worker] = handle
    if not all(name in handles for name in workers):
        raise RuntimeError("Missing pending worker result")
    return {name: handles[name] for name in workers}


def undispatched_run(start: dict, code: str) -> dict:
    return {"job_id": "", "start_res": start, "start_code": code}


def command_observation(command: str, result: dict, code: str) -> dict:
    return {"command": command, "outcome": result.get("outcome"), "code": code, "result": result}


def settled_run(*, job_id: str, child_sid: str, worker_name: str, result_handle: str,
                start_res: dict, cmd_results: list[dict], delivery_res: dict) -> dict:
    return {
        "job_id": job_id,
        "child_sid": child_sid,
        "worker_name": worker_name,
        "result_handle": result_handle,
        "start_res": start_res,
        "cmd_results": cmd_results,
        "delivery_res": delivery_res,
    }
