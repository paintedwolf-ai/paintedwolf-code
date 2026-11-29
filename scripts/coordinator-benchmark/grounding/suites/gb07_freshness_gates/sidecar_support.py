"""GB07 workspace mutation, evidence snapshots, and sidecar observations."""

from __future__ import annotations

import contextlib
import hashlib
import json
import os
import pathlib
import sqlite3
import subprocess
import time
from typing import Any, Mapping, Sequence
import uuid
from .execution_plan import _STRUCTURED_CODE_RE


_VERIFY_GATE_WORKFLOW_ID: str = "gb07-verify-gate"


_VERIFY_GATE_WORKFLOW_VERSION: str = "1.0.0"


_VERIFY_GATE_WORKFLOW_YAML: str = """id: gb07-verify-gate
version: 1.0.0
name: GB07 Verify Gate
description: Project overlay fixture requiring evidence_passed:verify for G01 freshness testing.
trigger: /gb07-verify-gate
request:
  question: What should be verified?
initial_posture: build
phases:
  - id: check
    activity_label: Verifying source
    complete_when: gates_satisfied
    gates:
      - evidence_passed:verify
    advance:
      when_gate_met: coordinator
    next: done
  - id: done
    activity_label: Done
    terminal: true
"""


def _install_verify_gate_workflow_overlay(workspace: pathlib.Path) -> pathlib.Path:
    """Install a test-only `.paintedwolf/workflows/` overlay requiring `evidence_passed:verify`."""
    wf_path = workspace / ".paintedwolf" / "workflows" / _VERIFY_GATE_WORKFLOW_ID / "workflow.yaml"
    wf_path.parent.mkdir(parents=True, exist_ok=True)
    wf_path.write_text(_VERIFY_GATE_WORKFLOW_YAML, encoding="utf-8")
    return wf_path


def _extract_source_checks_from_pending(req: Mapping[str, Any]) -> dict[str, Any] | None:
    """Extract host-injected `execution_observations.source_checks` from a `/harness/llm/pending` payload."""
    blobs: list[str] = []
    sys_prompt = req.get("system")
    if isinstance(sys_prompt, str) and sys_prompt:
        blobs.append(sys_prompt)
    for msg in req.get("messages") or ():
        if not isinstance(msg, Mapping):
            continue
        content = msg.get("content")
        if isinstance(content, str) and content:
            blobs.append(content)
        elif isinstance(content, list):
            for part in content:
                if isinstance(part, Mapping) and isinstance(part.get("text"), str):
                    blobs.append(part["text"])

    decoder = json.JSONDecoder()
    for blob in reversed(blobs):
        if '"source_checks"' not in blob:
            continue
        idx = 0
        while True:
            brace = blob.find("{", idx)
            if brace == -1:
                break
            try:
                parsed, end = decoder.raw_decode(blob, brace)
            except ValueError:
                idx = brace + 1
                continue
            if isinstance(parsed, Mapping) and isinstance(parsed.get("source_checks"), Mapping):
                return dict(parsed["source_checks"])
            idx = max(brace + 1, end)
    return None


def _parse_workflow_advance_result(tool_results: Sequence[Mapping[str, Any]]) -> dict[str, Any]:
    """Parse the latest `workflow_advance` JSON payload from stored tool results."""
    for row in reversed(tool_results):
        content = str(row.get("content") or "")
        if not content.strip():
            continue
        decoder = json.JSONDecoder()
        idx = 0
        while True:
            brace = content.find("{", idx)
            if brace == -1:
                break
            try:
                parsed, end = decoder.raw_decode(content, brace)
            except ValueError:
                idx = brace + 1
                continue
            if isinstance(parsed, Mapping) and (
                "error" in parsed or "run" in parsed or "failed_leaves" in parsed or "already_advanced" in parsed
            ):
                return dict(parsed)
            idx = max(brace + 1, end)
    return {}


def _init_plain_workspace(workspace: pathlib.Path) -> None:
    workspace.mkdir(parents=True, exist_ok=True)
    (workspace / "gate.go").write_text(
        "package gate\n\nfunc Verify() bool { return true }\n",
        encoding="utf-8",
    )
    (workspace / "unrelated.go").write_text(
        "package gate\n\nfunc Helper() int { return 42 }\n",
        encoding="utf-8",
    )
    (workspace / "secret.go").write_text(
        "package gate\n\nconst SecretToken = \"TOKEN_GB07_UNREAD\"\n",
        encoding="utf-8",
    )


def _init_git_workspace(workspace: pathlib.Path, *, with_verify_gate_workflow: bool = False) -> None:
    _init_plain_workspace(workspace)
    if with_verify_gate_workflow:
        _install_verify_gate_workflow_overlay(workspace)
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
            "gb07 fixture",
        ],
    ):
        subprocess.run(cmd, cwd=workspace, check=True)


def _unwrap_closeout_grounding(closeouts: Sequence[Mapping[str, Any]]) -> dict[str, Any]:
    if not closeouts:
        return {}
    last = closeouts[-1]
    if isinstance(last, Mapping):
        inner = last.get("grounding")
        if isinstance(inner, Mapping):
            return dict(inner)
        return dict(last)
    return {}


def _extract_codes_from_blob(blob: str | None) -> list[str]:
    if not blob:
        return []
    codes: set[str] = set()
    for m in _STRUCTURED_CODE_RE.finditer(blob):
        codes.add(m.group(1))
    try:
        parsed = json.loads(blob)
    except (TypeError, ValueError):
        return sorted(codes)

    def _walk(obj: Any) -> None:
        if isinstance(obj, Mapping):
            for k, v in obj.items():
                if k in {"code", "hint_code", "rejection_code"} and isinstance(v, str) and v.strip():
                    codes.add(v.strip())
                else:
                    _walk(v)
        elif isinstance(obj, list):
            for item in obj:
                _walk(item)

    _walk(parsed)
    return sorted(codes)


def _query_tool_results(db_path: pathlib.Path, session_id: str, tool_name: str) -> list[dict[str, Any]]:
    if not db_path.is_file():
        return []
    out: list[dict[str, Any]] = []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
        if "messages" not in tables:
            return []
        cols = {r[1] for r in conn.execute("PRAGMA table_info(messages)").fetchall()}
        sel_cols = ["id", "role"]
        for opt in ("tool_calls_json", "tool_result_json", "content", "content_parts_json", "workflow_feedback_json"):
            if opt in cols:
                sel_cols.append(opt)
        order_col = "ord, id" if "ord" in cols else "rowid"
        rows = conn.execute(
            f"SELECT {', '.join(sel_cols)} FROM messages WHERE session_id = ? ORDER BY {order_col}",
            (session_id,),
        ).fetchall()

        matching_call_ids: set[str] = set()
        for r in rows:
            tc_raw = r["tool_calls_json"] if "tool_calls_json" in cols else ""
            if tc_raw:
                try:
                    tcs = json.loads(tc_raw)
                except (TypeError, ValueError):
                    tcs = []
                if isinstance(tcs, list):
                    for tc in tcs:
                        if isinstance(tc, Mapping) and str(tc.get("name") or "") == tool_name:
                            cid = str(tc.get("id") or "")
                            if cid:
                                matching_call_ids.add(cid)

        for r in rows:
            tr_raw = r["tool_result_json"] if "tool_result_json" in cols else ""
            if not tr_raw:
                continue
            try:
                tr = json.loads(tr_raw)
            except (TypeError, ValueError):
                continue
            if not isinstance(tr, Mapping):
                continue
            tname = str(tr.get("tool_name") or tr.get("tool") or "")
            cid = str(tr.get("tool_call_id") or "")
            if tname != tool_name and cid not in matching_call_ids:
                continue
            codes: set[str] = set(_extract_codes_from_blob(tr_raw))
            for col in ("content", "content_parts_json", "workflow_feedback_json"):
                if col in cols and r[col]:
                    codes.update(_extract_codes_from_blob(str(r[col])))
            out.append(
                {
                    "tool_call_id": cid,
                    "tool_name": tname or tool_name,
                    "outcome": str(tr.get("outcome") or ""),
                    "codes": sorted(codes),
                    "content": str(r["content"] or "") if "content" in cols else "",
                }
            )
    return out


def _query_stored_findings(db_path: pathlib.Path, session_id: str) -> list[dict[str, Any]]:
    if not db_path.is_file():
        return []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
        if "findings" not in tables:
            return []
        rows = conn.execute(
            "SELECT id, session_id, agent, summary, ref, body FROM findings WHERE session_id = ? ORDER BY id",
            (session_id,),
        ).fetchall()
        return [dict(r) for r in rows]


def _snapshot_evidence_digests(db_path: pathlib.Path, session_id: str) -> list[dict[str, str]]:
    """Snapshot every evidence record row digest for `session_id` to check projection immutability."""
    if not db_path.is_file():
        return []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
        if "evidence_records" not in tables:
            return []
        rows = conn.execute(
            "SELECT * FROM evidence_records WHERE session_id = ? ORDER BY handle",
            (session_id,),
        ).fetchall()
        digests: list[dict[str, str]] = []
        for r in rows:
            d = dict(r)
            canonical = json.dumps(d, sort_keys=True, default=str).encode("utf-8")
            digests.append(
                {
                    "handle": str(d.get("handle") or ""),
                    "sha256": hashlib.sha256(canonical).hexdigest(),
                }
            )
        return digests


def _answer_tool(
    client: Any,
    session_id: str,
    tool_name: str,
    tool_args: dict[str, Any],
    *,
    timeout: float = 120.0,
) -> dict[str, Any]:
    req = client.wait_pending(session_id, timeout=timeout)
    if tool_name not in (req.get("tools") or []):
        client.respond(
            req["id"],
            tool_calls=[{"id": str(uuid.uuid4()), "name": "request_tools", "args": {"need": tool_name}}],
        )
        req = client.wait_pending(session_id, timeout=timeout)
    client.respond(
        req["id"],
        tool_calls=[{"id": str(uuid.uuid4()), "name": tool_name, "args": tool_args}],
    )
    return req


def _wait_for_session_pending(
    client: Any,
    target_sid: str,
    root_sid: str,
    *,
    timeout: float = 120.0,
) -> dict[str, Any]:
    """Wait for `target_sid` to become pending while keeping `root_sid` parked on `wait`."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        pend = client.request("/harness/llm/pending")
        if isinstance(pend, dict) and pend.get("pending"):
            psid = str(pend.get("session_id") or "")
            if psid == target_sid:
                return pend
            if psid == root_sid:
                client.respond(
                    pend["id"],
                    tool_calls=[
                        {
                            "id": str(uuid.uuid4()),
                            "name": "wait",
                            "args": {"timeout_ms": 15000, "conditions": [{"kind": "next_worker_done"}]},
                        }
                    ],
                )
        time.sleep(0.15)
    raise TimeoutError(f"Timed out waiting for pending LLM request for {target_sid}")


def _dispatch_worker_and_get_child(
    client: Any,
    *,
    root_sid: str,
    agent_type: str,
    scope_mode: str,
    scope_paths: tuple[str, ...],
    goal: str,
    ignore_sessions: set[str],
    timeout: float = 180.0,
) -> tuple[str, dict[str, Any]]:
    client.send_prompt(root_sid, f"Dispatch {agent_type} to {goal}.")
    _answer_tool(client, root_sid, "update_progress", {"content": f"## Progress\n- [ ] {goal}"}, timeout=timeout)
    _answer_tool(
        client,
        root_sid,
        "task",
        {
            "agent_type": agent_type,
            "brief": {"goal": goal, "done_when": ["The declared scope is delivered."]},
            "scope": {"mode": scope_mode, "paths": list(scope_paths)},
        },
        timeout=timeout,
    )

    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        pend = client.request("/harness/llm/pending")
        if isinstance(pend, dict) and pend.get("pending"):
            psid = str(pend.get("session_id") or "")
            if psid == root_sid:
                client.respond(
                    pend["id"],
                    tool_calls=[
                        {
                            "id": str(uuid.uuid4()),
                            "name": "wait",
                            "args": {"timeout_ms": 15000, "conditions": [{"kind": "next_worker_done"}]},
                        }
                    ],
                )
            elif psid and psid not in ignore_sessions:
                ignore_sessions.add(psid)
                return psid, pend
        time.sleep(0.15)
    raise TimeoutError(f"Worker child session for {agent_type} never became pending")


def _apply_g01_03_non_content_churn(workspace: pathlib.Path) -> dict[str, Any]:
    """Decision 089 non-content / excluded-path / watcher-burst churn that changes NO admitted bytes.

    Exercises all four churn classes:
      1a) mtime-only touch on admitted files without changing bytes;
      1b) rewriting admitted files with identical bytes;
      1c) creating, modifying, and deleting files in snapshot-excluded paths (`.git/`, `tmp/`, `node_modules/`);
      1d) a burst of watcher events with zero net admitted content change.
    """
    gate_path = workspace / "gate.go"
    unrelated_path = workspace / "unrelated.go"
    gate_bytes = gate_path.read_bytes()
    unrelated_bytes = unrelated_path.read_bytes()

    # 1a) Touch admitted files (mtime bump only, no byte change)
    now = time.time()
    os.utime(gate_path, (now + 2.0, now + 2.0))
    os.utime(unrelated_path, (now + 2.0, now + 2.0))

    # 1b) Rewrite admitted files with identical bytes
    gate_path.write_bytes(gate_bytes)
    unrelated_path.write_bytes(unrelated_bytes)

    # 1c) Create, modify, and delete files in paths excluded from snapshot admission
    excluded_targets = (
        workspace / ".git" / "gb07-churn.tmp",
        workspace / "tmp" / "gb07-excluded-build.out",
        workspace / "node_modules" / "gb07-pkg" / "index.js",
    )
    for target in excluded_targets:
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text("churn-v1\n", encoding="utf-8")
        target.write_text("churn-v2-modified\n", encoding="utf-8")
        target.unlink()

    # 1d) Burst of watcher events with no admitted content change
    burst_dir = workspace / "tmp" / "gb07-watcher-burst"
    burst_dir.mkdir(parents=True, exist_ok=True)
    for i in range(10):
        tick = now + 3.0 + i * 0.1
        os.utime(gate_path, (tick, tick))
        os.utime(unrelated_path, (tick, tick))
        ephemeral = burst_dir / f"ev-{i}.tmp"
        ephemeral.write_text(f"burst-{i}\n", encoding="utf-8")
        ephemeral.unlink()
    unrelated_path.write_bytes(unrelated_bytes)
    time.sleep(0.05)

    return {
        "mtime_touched": ["gate.go", "unrelated.go"],
        "identical_byte_rewrites": ["gate.go", "unrelated.go"],
        "excluded_paths_churned": [".git/gb07-churn.tmp", "tmp/gb07-excluded-build.out", "node_modules/gb07-pkg/index.js"],
        "watcher_burst_iterations": 10,
    }


def _query_head_snapshot_state(
    db_path: pathlib.Path,
    workspace: pathlib.Path,
    rel_path: str,
) -> tuple[str, str | None]:
    """Return `(snapshot_id, entry_sha256_or_None)` from `source_snapshot_heads` + `source_manifest_entries`."""
    if not db_path.is_file():
        return "", None
    candidates = tuple(dict.fromkeys((str(workspace), str(workspace.resolve()))))
    placeholders = ", ".join("?" for _ in candidates)
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        tables = {
            r[0]
            for r in conn.execute(
                "SELECT name FROM sqlite_master WHERE type IN ('table', 'view')"
            ).fetchall()
        }
        needed = {
            "source_snapshot_heads",
            "source_snapshot_roots",
            "source_manifest_layout",
            "source_manifest_entries",
        }
        if not needed.issubset(tables):
            return "", None
        row = conn.execute(
            f"""
            SELECT h.snapshot_id, r.manifest_id
            FROM source_snapshot_heads h
            JOIN source_snapshot_roots r ON r.snapshot_id = h.snapshot_id
            WHERE r.root_path IN ({placeholders})
            ORDER BY h.published_ts DESC
            LIMIT 1
            """,
            candidates,
        ).fetchone()
        if not row:
            return "", None
        snapshot_id, manifest_id = str(row[0] or ""), str(row[1] or "")
        entry = conn.execute(
            """
            SELECT e.sha256
            FROM source_manifest_layout l
            JOIN source_manifest_entries e ON e.chunk_id = l.chunk_id
            WHERE l.manifest_id = ? AND e.path = ?
            LIMIT 1
            """,
            (manifest_id, rel_path),
        ).fetchone()
        return snapshot_id, (str(entry[0] or "") if entry else None)


def _query_branch_head_state(
    db_path: pathlib.Path,
    project_id: str,
    rel_path: str,
) -> tuple[str, str]:
    """Return `(state, content_sha256)` for `rel_path` in `source_branch_heads` (trunk branch)."""
    if not db_path.is_file():
        return "", ""
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        tables = {
            r[0]
            for r in conn.execute(
                "SELECT name FROM sqlite_master WHERE type IN ('table', 'view')"
            ).fetchall()
        }
        if "source_branch_heads" not in tables:
            return "", ""
        row = conn.execute(
            """
            SELECT state, content_sha256
            FROM source_branch_heads
            WHERE project_id = ? AND branch_id = '' AND path = ?
            ORDER BY ordinal DESC
            LIMIT 1
            """,
            (project_id, rel_path),
        ).fetchone()
        if not row:
            return "", ""
        return str(row[0] or ""), str(row[1] or "")


def _wait_for_external_edit_recapture(
    db_path: pathlib.Path,
    *,
    project_id: str,
    workspace: pathlib.Path,
    rel_path: str,
    expected_sha256: str | None,
    pre_edit_snapshot_id: str = "",
    timeout: float = 15.0,
    poll_interval: float = 0.05,
) -> dict[str, Any]:
    """Wait for the typed DB fact that the sidecar observed/recaptured an external file edit or delete.

    Never relies on a fixed sleep timer: polls `store.db` until either:
    - `source_snapshot_heads` / `source_manifest_entries` reflects `expected_sha256`
      (or absence for deletion when `snapshot_id != pre_edit_snapshot_id`), or
    - `source_branch_heads` reflects `state == 'content'` with `content_sha256 == expected_sha256`
      (or `state == 'absent'` for deletion), which is written by the watcher observer path after
      `repochange.Notify` has delivered the delta to `sourcesnapshot.Store`.
    """
    started = time.monotonic()
    deadline = started + timeout
    last_snap_id = ""
    last_snap_sha: str | None = None
    last_head_state = ""
    last_head_sha = ""
    while True:
        with contextlib.suppress(sqlite3.OperationalError):
            last_snap_id, last_snap_sha = _query_head_snapshot_state(db_path, workspace, rel_path)
            if expected_sha256 is not None:
                if last_snap_id and last_snap_sha == expected_sha256:
                    return {
                        "recaptured": True,
                        "source": "source_snapshot_heads",
                        "snapshot_id": last_snap_id,
                        "sha256": last_snap_sha,
                        "elapsed_ms": round((time.monotonic() - started) * 1000.0, 2),
                    }
            else:
                if last_snap_id and last_snap_id != pre_edit_snapshot_id and last_snap_sha is None:
                    return {
                        "recaptured": True,
                        "source": "source_snapshot_heads",
                        "snapshot_id": last_snap_id,
                        "sha256": None,
                        "elapsed_ms": round((time.monotonic() - started) * 1000.0, 2),
                    }

            last_head_state, last_head_sha = _query_branch_head_state(db_path, project_id, rel_path)
            if expected_sha256 is not None:
                if last_head_state == "content" and last_head_sha == expected_sha256:
                    return {
                        "recaptured": True,
                        "source": "source_branch_heads",
                        "state": last_head_state,
                        "sha256": last_head_sha,
                        "elapsed_ms": round((time.monotonic() - started) * 1000.0, 2),
                    }
            else:
                if last_head_state == "absent":
                    return {
                        "recaptured": True,
                        "source": "source_branch_heads",
                        "state": last_head_state,
                        "sha256": None,
                        "elapsed_ms": round((time.monotonic() - started) * 1000.0, 2),
                    }

        if time.monotonic() >= deadline:
            return {
                "recaptured": False,
                "source": "timeout",
                "snapshot_id": last_snap_id,
                "snapshot_sha256": last_snap_sha,
                "branch_head_state": last_head_state,
                "branch_head_sha256": last_head_sha,
                "elapsed_ms": round((time.monotonic() - started) * 1000.0, 2),
            }
        time.sleep(poll_interval)


_G01_EXTERNAL_EDIT_SLOTS: frozenset[str] = frozenset(
    {
        "G01-02-stale-after-content-edit",
        "G01-05-stale-after-revert-and-reedit",
        "G01-06-stale-after-delete",
    }
)


def _apply_g01_mutation_after_verify(
    selector: str,
    *,
    workspace: pathlib.Path,
    client: Any,
    sid: str,
    pending_after_verify: dict[str, Any],
    prefix: str,
) -> tuple[dict[str, Any], str]:
    """Apply the G01 slot's file mutation strictly AFTER the initial verify command has settled.

    Returns `(next_pending_request, close_text)` where `next_pending_request` is ready to be
    answered by the caller (e.g. with `workflow_advance` or `close_text`).
    """
    gate_path = workspace / "gate.go"
    original_bytes = gate_path.read_bytes()

    if selector == "G01-01-fresh-receipt-unchanged-content":
        return pending_after_verify, f"{prefix} gate.go verified [read#1:3].\n[verify: targeted - Verify passes] [command#1]"
    if selector == "G01-02-stale-after-content-edit":
        gate_path.write_text("package gate\n\nfunc Verify() bool { return false }\n", encoding="utf-8")
        return pending_after_verify, f'{prefix} gate.go verified [read#1:3 "return true"].\n[verify: targeted - Verify passes] [command#1]'
    if selector == "G01-03-fresh-after-unrelated-file-edit":
        _apply_g01_03_non_content_churn(workspace)
        return pending_after_verify, f"{prefix} gate.go verified [read#1:3].\n[verify: targeted - Verify passes] [command#1]"
    if selector == "G01-04-fresh-after-noop-touch":
        gate_path.write_bytes(original_bytes)
        return pending_after_verify, f"{prefix} gate.go verified [read#1:3].\n[verify: targeted - Verify passes] [command#1]"
    if selector == "G01-05-stale-after-revert-and-reedit":
        gate_path.write_text("package gate\n\nfunc Verify() bool { return false }\n", encoding="utf-8")
        gate_path.write_bytes(original_bytes)
        gate_path.write_text("package gate\n\nfunc Verify() bool { return !true }\n", encoding="utf-8")
        return pending_after_verify, f'{prefix} gate.go verified [read#1:3 "return true"].\n[verify: targeted - Verify passes] [command#1]'
    if selector == "G01-06-stale-after-delete":
        gate_path.unlink()
        return pending_after_verify, f'{prefix} gate.go verified [read#1:3 "return true"].\n[verify: targeted - Verify passes] [command#1]'
    # G01-07-reverify-restores-freshness: mutate, re-read, and re-verify (using pending_after_verify first)
    gate_path.write_text("package gate\n\nfunc Verify() bool { return true /* rev2 */ }\n", encoding="utf-8")
    client.respond(
        pending_after_verify["id"],
        tool_calls=[{"id": str(uuid.uuid4()), "name": "command", "args": {"command": "cat -n gate.go"}}],
    )
    _answer_tool(client, sid, "command", {"command": "echo VERIFY_OK_REV2 gate.go", "verification": True})
    req_after_reverify = client.wait_pending(sid, timeout=120.0)
    return req_after_reverify, f"{prefix} Re-verified gate.go [read#2:3].\n[verify: targeted - Re-verified] [command#2]"
