"""Worker dispatch, command and settlement observations from live tool results."""
from typing import Any


def dispatched_job(result: dict[str, Any]) -> str:
    """Only a completed dispatch starts a round. Other actions may reference an existing job."""
    if not isinstance(result, dict) or result.get("outcome") != "completed":
        return ""
    dispatch = result.get("dispatch")
    job = dispatch.get("worker_id") if isinstance(dispatch, dict) else None
    return job if isinstance(job, str) and job == job.strip() else ""


def pending_results(board: dict[str, Any], *workers: str) -> dict[str, str]:
    """Select exactly one public result per requested worker, irrespective of board order."""
    entries = (board.get("overlay_merge_plan") or {}).get("entries") or []
    handles: dict[str, str] = {}
    for entry in entries:
        worker, handle = entry["worker"], entry["overlay_id"]
        if worker in handles or not isinstance(handle, str) or not handle.strip() or handle in handles.values():
            raise RuntimeError("Ambiguous pending worker result")
        handles[worker] = handle
    if not all(name in handles for name in workers):
        raise RuntimeError("Missing pending worker result")
    return {name: handles[name] for name in workers}


def undispatched_run(task: dict, code: str) -> dict:
    return {"job_id": "", "task_res": task, "task_code": code}


def command_observation(command: str, result: dict, code: str) -> dict:
    return {"command": command, "outcome": result.get("outcome"), "code": code, "result": result}


def settled_run(*, job_id: str, child_sid: str, worker_name: str, result_handle: str,
                task_res: dict, cmd_results: list[dict], leg_res: dict) -> dict:
    return {
        "job_id": job_id,
        "child_sid": child_sid,
        "worker_name": worker_name,
        "result_handle": result_handle,
        "task_res": task_res,
        "cmd_results": cmd_results,
        "leg_res": leg_res,
    }
