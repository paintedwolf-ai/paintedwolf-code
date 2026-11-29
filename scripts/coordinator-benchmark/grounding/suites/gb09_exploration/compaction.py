"""Prove that a later provider request lost the original tool-result frames."""
from __future__ import annotations

from contextlib import closing
import json
from pathlib import Path
import sqlite3


def checkpoint_projection(db_path: Path, session_id: str) -> dict:
    """Read the host's typed projected checkpoint, separate from the canonical transcript."""
    with closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as db:
        row = db.execute(
            "SELECT generation, view_json FROM compaction_views WHERE session_id = ?", (session_id,),
        ).fetchone()
    if row is None or not row[1]:
        return {"generation": 0, "checkpoint_ids": []}
    projection = json.loads(row[1])
    if not isinstance(projection, dict) or projection.get("format") != 1:
        return {"generation": row[0], "checkpoint_ids": []}
    return {
        "generation": row[0],
        "checkpoint_ids": [
            message["id"] for message in projection["messages"]
            if message.get("compaction_checkpoint") is True and message.get("id")
        ],
    }


def tool_result_ids(request: dict) -> set[str]:
    return {
        row["tool_call_id"] for row in request.get("messages", ())
        if row.get("role") == "tool" and row.get("tool_call_id")
    }


def compaction_receipt(
    *,
    initial_generation: int,
    generation: int,
    checkpoints: list[str],
    original_requests: dict[str, dict],
    next_requests: dict[str, dict],
) -> dict:
    original_ids = set().union(*(tool_result_ids(body) for body in original_requests.values()))
    projected_ids = {request: sorted(tool_result_ids(body)) for request, body in next_requests.items()}
    # Absence must hold in every next-request projection, including retries.
    any_retained = sorted(original_ids & set().union(*map(set, projected_ids.values())))
    checks = {
        "typed_checkpoint": bool(checkpoints),
        "context_generation_raised": generation > initial_generation,
        "original_tool_results_observed": bool(original_ids),
        "next_request_observed": bool(projected_ids),
        "original_tool_results_absent": not any_retained,
    }
    return {
        "checks": checks,
        "passed": all(checks.values()),
        "initial_generation": initial_generation,
        "generation": generation,
        "checkpoint_ids": checkpoints,
        "original_tool_result_ids": sorted(original_ids),
        "next_request_tool_result_ids": projected_ids,
        "tool_result_ids_retained_by_any_request": any_retained,
    }
