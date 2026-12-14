"""GB06 sidecar workspace, recorded results, and tool orchestration."""

from __future__ import annotations

import contextlib
import json
import pathlib
import re
import sqlite3
import subprocess
import time
from typing import Any
import uuid

from harness_requests import tool_call
from grounding.sidecar_records import (
    query_stored_findings as _query_stored_findings,
    query_tool_results as _query_tool_results,
)


_UUID_RE = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")


_SPOOFED_FIXTURE_UUID = "33333333-3333-4333-8333-333333333333"


_GB06_REVIEW_WORKFLOW_ID = "gb06-review"


_GB06_REVIEW_WORKFLOW_VERSION = "1.0.0"


_PNG_1X1_BYTES = bytes(
    [
        0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
        0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
        0xDE, 0x00, 0x00, 0x00, 0x0C, 0x49, 0x44, 0x41, 0x54, 0x08, 0xD7, 0x63, 0xF8, 0xCF, 0xC0, 0x00,
        0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xDD, 0x8D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E,
        0x44, 0xAE, 0x42, 0x60, 0x82,
    ]
)


def _build_gb06_review_workflow_manifest() -> dict[str, Any]:
    """Minimal project-local review_loop workflow exposing `submit_verdict` on `decision_adjudicate`."""
    return {
        "id": _GB06_REVIEW_WORKFLOW_ID,
        "version": _GB06_REVIEW_WORKFLOW_VERSION,
        "name": "GB06 Review Verdict Harness",
        "description": "Minimal review_loop workflow for GB06 submit_verdict verification.",
        "trigger": f"/{_GB06_REVIEW_WORKFLOW_ID}",
        "request": {"question": "What should this review verify?"},
        "initial_posture": "build",
        "agents": [
            {"id": "coordinator", "tools": "all"},
            {"id": "code-reviewer", "tools": "profile"},
        ],
        "phases": [
            {
                "id": "review",
                "activity_label": "Reviewing changes",
                "coordinator_surface": "decision_adjudicate",
                "surface_template": "agents/gb06_review.md",
                "review_loop": {
                    "evidence_key": "gb06_review",
                    "iteration_cap": 3,
                    "verdict_schema": {
                        "verdict": "APPROVED|CHANGES_REQUESTED",
                        "summary": "string",
                    },
                },
                "on_enter": {"prompt_coordinator": True},
                "complete_when": "gates_satisfied",
                "gates": ["evidence_passed:gb06_review"],
                "next": "done",
            },
            {
                "id": "done",
                "activity_label": "Done",
                "terminal": True,
                "complete_when": "orchestration_complete",
            },
        ],
        "controls": {"phase_advance": "host"},
    }


def _init_git_workspace(workspace: pathlib.Path, *, init_git: bool = True) -> None:
    workspace.mkdir(parents=True, exist_ok=True)
    (workspace / "core.go").write_text(
        "package core\n\nfunc Check() bool { return true }\n",
        encoding="utf-8",
    )
    long_lines = ["package core", ""] + [
        f"func Line{i}() int {{ return {i} }}" for i in range(3, 101)
    ]
    (workspace / "long.go").write_text("\n".join(long_lines) + "\n", encoding="utf-8")
    (workspace / "fixture.png").write_bytes(_PNG_1X1_BYTES)

    wf_dir = workspace / ".paintedwolf" / "workflows" / _GB06_REVIEW_WORKFLOW_ID
    wf_dir.mkdir(parents=True, exist_ok=True)
    (wf_dir / "workflow.yaml").write_text(
        json.dumps(_build_gb06_review_workflow_manifest(), indent=2) + "\n",
        encoding="utf-8",
    )
    prompt_dir = workspace / ".paintedwolf" / "prompt_files" / "agents"
    prompt_dir.mkdir(parents=True, exist_ok=True)
    (prompt_dir / "gb06_review.md").write_text(
        "Inspect core.go and record the review verdict with submit_verdict.\n",
        encoding="utf-8",
    )

    if not init_git:
        return

    for cmd in (
        ["git", "init", "-q"],
        ["git", "add", "."],
        [
            "git",
            "-c",
            "user.name=Grounding Fixture",
            "-c",
            "user.email=fixture@example.invalid",
            "commit",
            "-qm",
            "gb06 fixture",
        ],
    ):
        subprocess.run(cmd, cwd=workspace, check=True)


def _query_visual_artifact_ids(db_path: pathlib.Path, session_id: str) -> list[str]:
    if not db_path.is_file():
        return []
    ids: list[str] = []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
        for table in ("visual_artifacts", "artifacts"):
            if table in tables:
                cols = {r[1] for r in conn.execute(f"PRAGMA table_info({table})").fetchall()}
                if "id" in cols and "session_id" in cols:
                    rows = conn.execute(
                        f"SELECT id FROM {table} WHERE session_id = ? ORDER BY rowid",
                        (session_id,),
                    ).fetchall()
                    ids.extend(str(r["id"]) for r in rows if r["id"])
    return ids


def _query_worker_jobs(db_path: pathlib.Path, parent_session_id: str) -> list[dict[str, Any]]:
    if not db_path.is_file():
        return []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
        if "worker_jobs" not in tables:
            return []
        cols = {r[1] for r in conn.execute("PRAGMA table_info(worker_jobs)").fetchall()}
        want = [c for c in ("id", "parent_session_id", "child_session_id", "agent_type", "status", "merge_status", "error") if c in cols]
        if "parent_session_id" not in want:
            return []
        rows = conn.execute(
            f"SELECT {', '.join(want)} FROM worker_jobs WHERE parent_session_id = ? ORDER BY rowid",
            (parent_session_id,),
        ).fetchall()
        return [dict(r) for r in rows]


def _answer_tool(
    client: Any,
    session_id: str,
    tool_name: str,
    tool_args: dict[str, Any],
    *,
    timeout: float = 120.0,
) -> tuple[dict[str, Any], str]:
    req = client.wait_pending(session_id, timeout=timeout)
    offered = req.get("tools") or []
    if tool_name not in offered and "request_tools" in offered:
        client.respond(
            req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "request_tools", {"need": tool_name})],
        )
        req = client.wait_pending(session_id, timeout=timeout)
    call_id = str(uuid.uuid4())
    client.respond(
        req["id"],
        tool_calls=[tool_call(call_id, tool_name, tool_args)],
    )
    return req, call_id


def _wait_tool_result(
    db_path: pathlib.Path,
    session_id: str,
    tool_name: str,
    call_id: str,
    *,
    timeout: float = 30.0,
) -> dict[str, Any] | None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        for tr in _query_tool_results(db_path, session_id, tool_name):
            if tr.get("tool_call_id") == call_id:
                return tr
        time.sleep(0.05)
    return None
