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


def capture_projection(capture: Path) -> dict[str, list[str]]:
    """Retain transport request IDs and the tool result IDs visible in each."""
    return {
        path.name.removesuffix("-request.json"): sorted(tool_result_ids(json.loads(path.read_bytes())))
        for path in sorted(capture.glob("*-request.json"))
    }


def compaction_receipt(
    *,
    initial_generation: int,
    generation: int,
    checkpoints: list[str],
    original_requests: dict[str, list[str]],
    next_requests: dict[str, list[str]],
) -> dict:
    original_ids = set().union(*original_requests.values())
    # Absence must hold in every next-request projection, including retries.
    any_retained = sorted(original_ids & set().union(*next_requests.values()))
    checks = {
        "typed_checkpoint": bool(checkpoints),
        "context_generation_raised": generation > initial_generation,
        "original_tool_results_observed": bool(original_ids),
        "next_request_observed": bool(next_requests),
        "original_tool_results_absent": not any_retained,
    }
    return {
        "checks": checks,
        "passed": all(checks.values()),
        "initial_generation": initial_generation,
        "generation": generation,
        "checkpoint_ids": checkpoints,
        "original_tool_result_ids": sorted(original_ids),
        "next_request_tool_result_ids": next_requests,
        "tool_result_ids_retained_by_any_request": any_retained,
    }
