"""Headless 50-slot sidecar runner for TB06 · Attribution, restore and rewind (E04, E05, E06, E07, E09).

Drives the real `lycaon-dev` sidecar binary across all 50 TB06 sidecar slots per platform:
  - E04: 18 slots (6 author kinds x 3 branches)
  - E05: 12 slots (text, binary, UTF-16LE, rename, deleted/missing-parent, absent, git, refusals, idempotency)
  - E06: 10 sidecar slots (clean rewind, plan digest enforcement, blockers, idempotent retry, real process restarts)
  - E07: 5 slots (Files marks & AI counts, comparison open, complete/withdraw presentation, deterministic re-resolve)
  - E09: 5 slots (registered second worktree, primary/worktree isolation, out-of-root refusals, root-set identity)

Reuses a single warmed `lycaon-dev` sidecar across non-restart slots so the full 50-slot batch
completes quickly (~30-90s per host), while spinning up dedicated restartable instances for the
real-process-restart slots (`E06-09`, `E06-10`).
"""

from __future__ import annotations

import argparse
import base64
import contextlib
import json
import pathlib
import secrets
import socket
import sqlite3
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import uuid
from dataclasses import dataclass
from typing import Any, Callable

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from wea.checker import check_evidence
from wea.observers import (
    EditsObserver,
    hash_file,
    hash_tree,
    read_sqlite_tables_ro,
    sha256_bytes,
)
from wea.provenance import REPO_ROOT, collect_provenance, resolve_engine_binary
from wea.runner import (
    _create_application,
    _extract_edit_records_from_db,
    _extract_refusal_code,
    _init_git_repo,
    _open_session,
    _resolve_engine_root,
    _save_json,
    _send_tool_call,
    _wait_pending,
    _wait_tool_result,
)
from wea.tb06_history import (
    observe_attribution_state,
    observe_files_marks_counts,
    snapshot_rewind_boundary,
)


@dataclass(frozen=True)
class SidecarSlotSpec:
    slot_id: str
    family: str
    variant: str
    requires_restart: bool = False
    params: dict[str, Any] | None = None


def build_tb06_sidecar_slots() -> list[SidecarSlotSpec]:
    """Return the exact 50 TB06 sidecar slots fixed by ledger.md (18+12+10+5+5 = 50)."""
    slots: list[SidecarSlotSpec] = []

    # E04: 18 slots = 6 author kinds x 3 branches.
    e04_branches = ("trunk", "worktree", "worker_branch")
    e04_authors = ("person", "agent", "worker", "landed_worker", "command", "external")
    idx = 0
    for branch in e04_branches:
        for author in e04_authors:
            idx += 1
            slots.append(
                SidecarSlotSpec(
                    slot_id=f"E04-{idx:02d}-{branch}-{author}",
                    family="E04",
                    variant=f"{branch}:{author}",
                    params={"branch": branch, "author": author},
                )
            )

    # E05: 12 slots.
    e05_variants = (
        "text_restore_api",
        "text_restore_tool",
        "binary_restore",
        "utf16le_bom_restore",
        "rename_restore",
        "deleted_missing_parents_restore",
        "absent_predecessor_restore",
        "git_produced_version_restore",
        "disk_change_conflict_refusal",
        "unavailable_bytes_refusal",
        "base_version_mismatch_refusal",
        "idempotent_restore_replay",
    )
    for i, var in enumerate(e05_variants, 1):
        slots.append(SidecarSlotSpec(slot_id=f"E05-{i:02d}-{var}", family="E05", variant=var))

    # E06: 10 sidecar slots (including 2 real sidecar process restart slots).
    e06_variants = (
        ("preview_and_clean_rewind", False),
        ("plan_digest_required", False),
        ("stale_plan_digest_transcript_change", False),
        ("stale_plan_digest_disk_change", False),
        ("blocker_later_contribution", False),
        ("blocker_command_authorship", False),
        ("blocker_unsaved_document", False),
        ("idempotent_operation_id_retry", False),
        ("restart_before_rewind_apply", True),
        ("restart_after_rewind_persistence", True),
    )
    for i, (var, restart) in enumerate(e06_variants, 1):
        slots.append(
            SidecarSlotSpec(
                slot_id=f"E06-{i:02d}-{var}",
                family="E06",
                variant=var,
                requires_restart=restart,
            )
        )

    # E07: 5 slots.
    e07_variants = (
        "initial_marks_and_ai_counts",
        "open_marked_file_comparison",
        "complete_presentation_clears_mark",
        "withdraw_presentation_restores_mark",
        "deterministic_reresolve_worker_isolated",
    )
    for i, var in enumerate(e07_variants, 1):
        slots.append(SidecarSlotSpec(slot_id=f"E07-{i:02d}-{var}", family="E07", variant=var))

    # E09: 5 slots.
    e09_variants = (
        "second_worktree_addressed_edit",
        "primary_vs_worktree_isolation",
        "outside_project_refused_no_grant",
        "outside_project_no_reusable_permission",
        "root_set_mutation_preserves_identity",
    )
    for i, var in enumerate(e09_variants, 1):
        slots.append(SidecarSlotSpec(slot_id=f"E09-{i:02d}-{var}", family="E09", variant=var))

    return slots


TB06_SIDECAR_SLOTS: tuple[SidecarSlotSpec, ...] = tuple(build_tb06_sidecar_slots())


def _http_call(app: Any, path: str, body: dict[str, Any] | None = None, *, method: str | None = None) -> tuple[int, Any]:
    """Invoke `app.request`, returning `(status_code, parsed_body)` without raising on HTTP 4xx/5xx."""
    try:
        resp = app.request(path, body, method=method)
        return 200, resp
    except json.JSONDecodeError:
        # Endpoints such as DELETE/POST mark-complete return 204 No Content with an empty body.
        return 204, {}
    except urllib.error.HTTPError as exc:
        raw = ""
        with contextlib.suppress(Exception):
            raw = exc.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw) if raw else {"error": str(exc)}
        except ValueError:
            parsed = {"raw": raw, "error": str(exc)}
        return int(exc.code), parsed
    except Exception as exc:
        return 599, {"error": str(exc)}


def _git(cwd: pathlib.Path, *args: str) -> str:
    proc = subprocess.run(["git", *args], cwd=str(cwd), capture_output=True, text=True, check=True)
    return proc.stdout.strip()


def _create_fixture_repo(slot_dir: pathlib.Path, files: dict[str, bytes]) -> pathlib.Path:
    proj = slot_dir / "project"
    proj.mkdir(parents=True, exist_ok=True)
    for rel, raw in files.items():
        target = proj / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(raw)
    _init_git_repo(proj)
    return proj


def _restart_application(
    app_dir: pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
) -> Any:
    """Restart a `smoke.Application` on an existing `app_dir`, preserving `store.db` and `config/`."""
    import smoke

    binary, _ = resolve_engine_binary(REPO_ROOT, engine_bin)
    resolved_engine_root = _resolve_engine_root(engine_manifest=engine_manifest, engine_root=engine_root)

    app = smoke.Application.__new__(smoke.Application)
    app.directory = pathlib.Path(app_dir)
    app.config = app.directory / "config"
    app.config.mkdir(parents=True, exist_ok=True)
    app.manual = True
    app.projects = []
    app.admissions = []
    suite = json.loads((smoke.ROOT / "lycaon/test/fixtures/eval/coordinator-benchmark.json").read_text())
    app.task_allowance = suite["task_allowance"]
    app.approval_guidance = suite["unattended"]["approval_guidance"]
    app.baseline_checks = []
    app.flows = []
    app.token = secrets.token_hex(24)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        app.port = sock.getsockname()[1]
    app.url = f"http://127.0.0.1:{app.port}"
    app.log = (app.directory / "sidecar.log").open("a")
    overrides: dict[str, str] = {
        "LYCAON_CONFIG_DIR": str(app.config),
        "LYCAON_CONFIG_ROOT": str(smoke.ROOT / "lycaon"),
        "LYCAON_ENGINE_ROOT": str(
            resolved_engine_root if resolved_engine_root is not None else (smoke.ROOT / "lycaon-den/src-tauri/engine-root")
        ),
        "LYCAON_ADDR": f"127.0.0.1:{app.port}",
        "LYCAON_API_TOKEN": app.token,
        "LYCAON_DEV": "1",
        "LYCAON_HARNESS": "1",
        "LYCAON_LOG_LEVEL": "debug",
        "LYCAON_LLM_MOCK": "1",
        "LYCAON_LLM_MANUAL": "1",
    }
    env = smoke.application_environment(overrides)
    app.process = subprocess.Popen(
        [str(binary), "serve", "--db", str(app.directory / "store.db")],
        cwd=smoke.ROOT,
        env=env,
        stdout=app.log,
        stderr=subprocess.STDOUT,
    )
    smoke.save(app.directory / "ownership.json", {"pid": app.process.pid, "port": app.port})
    return app


def _extract_attached_root_id(
    resp: Any,
    *,
    label: str,
    path: pathlib.Path,
    exclude_id: str = "",
) -> str:
    """Extract the newly attached root_id from `POST /v1/projects/{id}/roots` (returns full Project JSON)."""
    if not isinstance(resp, dict):
        return ""
    roots = resp.get("roots") or []
    target_path = str(path.resolve())
    for r in roots:
        if not isinstance(r, dict):
            continue
        rid = str(r.get("id") or "")
        if not rid or rid == exclude_id:
            continue
        rpath = str(pathlib.Path(r["path"]).resolve()) if r.get("path") else ""
        if rpath == target_path or str(r.get("label") or "") == label:
            return rid
    return ""


def _read_worker_file(
    app: Any, project_id: str, session_id: str, job_id: str, root_id: str, path: str
) -> tuple[int, Any]:
    """Read a worker's copy of a file by its workspace key, found through a Files tree view."""
    status, view = _http_call(app, f"/v1/projects/{project_id}/source/views", {
        "kind": "tree",
        "operation_id": str(uuid.uuid4()),
        "client_id": "tb06",
        "session_id": session_id,
        "workspace_id": "tb06",
        "intent": {"include_workers": True},
    }, method="POST")
    if status != 200 or not isinstance(view, dict) or not view.get("id"):
        return status, {}
    try:
        workspace = next(
            (ws for ws in view.get("worker_workspaces") or [] if ws.get("binding_job_id") == job_id),
            None,
        )
        if workspace is None:
            return 404, {}
        query = {"session_id": session_id, "workspace_key": workspace["workspace_key"], "root_id": root_id, "path": path}
        if workspace.get("incarnation"):
            query["expected_incarnation"] = workspace["incarnation"]
        q = urllib.parse.urlencode(query)
        return _http_call(app, f"/v1/projects/{project_id}/source?{q}", method="GET")
    finally:
        _http_call(app, f"/v1/projects/{project_id}/source/views/{view['id']}", method="DELETE")


def _complete_progress(app: Any, session_id: str, label: str) -> None:
    """Mark the active fixture step complete so the turn can settle to idle."""
    _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": label, "state": "done"}]})


def _finish_turn_text(app: Any, session_id: str, text: str = "Done.") -> None:
    req = _wait_pending(app, session_id)
    app.request("/harness/llm/respond", {"id": req["id"], "content": text})
    app.wait_for(
        lambda: app.request(f"/v1/sessions/{session_id}").get("status") == "idle",
        "tb06 session idle",
        session_id,
    )


def _run_agent_edit_turn(
    app: Any,
    session_id: str,
    rel_path: str,
    old_str: str,
    new_str: str,
    prompt_text: str,
) -> tuple[dict[str, Any], dict[str, Any], str]:
    """Run one complete zero-model agent turn: prompt -> update_progress -> cat -> edit -> complete progress -> finish text."""
    prompt_resp = app.request(
        f"/v1/sessions/{session_id}/prompts",
        {"operation_id": str(uuid.uuid4()), "text": prompt_text},
    )
    msg_id = str(prompt_resp.get("message_id") or prompt_resp.get("id") or "")
    label = f"Read and edit {rel_path}"
    _send_tool_call(
        app,
        session_id,
        "update_progress",
        {"replace": [{"label": label}]},
    )
    _, read_res, _ = _send_tool_call(app, session_id, "command", {"command": f"cat {rel_path}"})
    _, write_res, _ = _send_tool_call(
        app,
        session_id,
        "command",
        {"command": f"edit --path {rel_path} --old-string {old_str} --new-string {new_str}"},
    )
    _complete_progress(app, session_id, label)
    _finish_turn_text(app, session_id)
    if not msg_id:
        st_m, msgs_resp = _http_call(app, f"/v1/sessions/{session_id}/messages", method="GET")
        msgs = (msgs_resp.get("messages") or []) if st_m == 200 and isinstance(msgs_resp, dict) else []
        user_msgs = [m for m in msgs if m.get("role") == "user"]
        if user_msgs:
            msg_id = str(user_msgs[-1].get("id") or "")
    if not msg_id:
        db_path = app.directory / "store.db"
        if db_path.is_file():
            with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
                row = conn.execute(
                    "SELECT id FROM messages WHERE session_id = ? AND role = 'user' ORDER BY ord DESC LIMIT 1",
                    (session_id,),
                ).fetchone()
                if row:
                    msg_id = str(row[0])
    return read_res, write_res, msg_id


def _ro_query(db_path: pathlib.Path, sql: str, params: tuple[Any, ...] = ()) -> list[dict[str, Any]]:
    if not db_path.is_file():
        return []
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        return [dict(r) for r in conn.execute(sql, params).fetchall()]


def _ro_one(db_path: pathlib.Path, sql: str, params: tuple[Any, ...] = ()) -> dict[str, Any] | None:
    rows = _ro_query(db_path, sql, params)
    return rows[0] if rows else None


def _finish_session(app: Any, sid: str) -> None:
    try:
        pend = app.request(f"/harness/llm/pending?session_id={urllib.parse.quote(sid)}")
        if pend.get("pending") and pend.get("session_id") == sid:
            app.request("/harness/llm/respond", {"id": pend["id"], "content": "Slot complete."})
    except Exception:
        pass
    try:
        app.request(f"/v1/sessions/{sid}/abort", {})
    except Exception:
        pass


def _extract_job_id(task_res: dict[str, Any]) -> str:
    return str(
        (task_res.get("dispatch") or {}).get("worker_id")
        or ((task_res.get("invocation") or {}).get("evidence") or {}).get("owner_ref")
        or (task_res.get("dispatch") or {}).get("job_id")
        or task_res.get("job_id")
        or ""
    )


def _park_wait(app: Any, sid: str, *, kind: str = "next_worker_done", timeout_ms: int = 60000) -> str:
    req = _wait_pending(app, sid)
    if "wait" not in (req.get("tools") or ()) and "request_tools" in (req.get("tools") or ()):
        load_id = str(uuid.uuid4())
        app.request(
            "/harness/llm/respond",
            {"id": req["id"], "tool_calls": [{"id": load_id, "name": "request_tools", "args": {"need": "wait"}}]},
        )
        _wait_tool_result(app, sid, load_id)
        req = _wait_pending(app, sid)
    call_id = str(uuid.uuid4())
    app.request(
        "/harness/llm/respond",
        {
            "id": req["id"],
            "tool_calls": [
                {"id": call_id, "name": "wait", "args": {"timeout_ms": timeout_ms, "conditions": [{"kind": kind}]}}
            ],
        },
    )
    return call_id


def _wait_child_sid(app: Any, db_path: pathlib.Path, job_id: str, parent_sid: str) -> str:
    def poll() -> str | None:
        row = _ro_one(db_path, "SELECT child_session_id, status, error FROM worker_jobs WHERE id=?", (job_id,))
        if not row:
            return None
        if row["status"] in {"failed", "canceled", "aborted"}:
            raise RuntimeError(f"worker job {job_id} ended early in {row['status']}: {row['error']!r}")
        return str(row["child_session_id"]) if row["child_session_id"] else None

    return app.wait_for(poll, f"child session for {job_id}", parent_sid)


def _settle_child_leg(
    app: Any,
    db_path: pathlib.Path,
    child_sid: str,
    job_id: str,
    parent_sid: str,
    *,
    brief: str,
) -> dict[str, Any]:
    pend = _wait_pending(app, child_sid)
    leg_res: dict[str, Any] = {}
    if "complete_leg" in (pend.get("tools") or ()):
        _, leg_res, _ = _send_tool_call(
            app,
            child_sid,
            "complete_leg",
            {"leg_status": "complete", "brief": brief, "objectives_met": [brief]},
        )
    else:
        app.request("/harness/llm/respond", {"id": pend["id"], "content": brief})

    def settled() -> bool:
        p = app.request(f"/harness/llm/pending?session_id={urllib.parse.quote(child_sid)}")
        if p.get("pending") and p.get("session_id") == child_sid:
            app.request("/harness/llm/respond", {"id": p["id"], "content": brief})
        row = _ro_one(db_path, "SELECT status, error FROM worker_jobs WHERE id=?", (job_id,))
        if not row:
            return False
        if row["status"] == "complete":
            return True
        if row["status"] in {"failed", "canceled", "aborted"}:
            raise RuntimeError(f"worker job {job_id} ended in {row['status']}: {row['error']!r}")
        return False

    app.wait_for(settled, f"worker {job_id} settled", parent_sid)
    return leg_res


def _run_write_worker_edit(
    app: Any,
    db_path: pathlib.Path,
    parent_sid: str,
    *,
    goal: str,
    scope_paths: list[str],
    commands: list[str],
    worker_name: str,
    brief: str = "Applied requested workspace update.",
    checkpoint_policy: str | None = None,
) -> dict[str, Any]:
    _, task_res, _ = _send_tool_call(
        app,
        parent_sid,
        "task",
        {
            "agent_type": "implementer",
            "name": worker_name,
            "brief": {"goal": goal, "done_when": [goal]},
            "scope": {"mode": "write", "paths": scope_paths},
        },
    )
    job_id = _extract_job_id(task_res)
    task_code = _extract_refusal_code(task_res)
    if not job_id:
        return {"job_id": "", "task_res": task_res, "task_code": task_code}
    wait_id = _park_wait(app, parent_sid)
    child_sid = _wait_child_sid(app, db_path, job_id, parent_sid)
    cmd_results: list[dict[str, Any]] = []
    for cmd in commands:
        _, cres, _ = _send_tool_call(
            app,
            child_sid,
            "command",
            {"command": cmd},
            checkpoint_policy=checkpoint_policy,
        )
        cmd_results.append({"command": cmd, "outcome": cres.get("outcome"), "code": _extract_refusal_code(cres), "result": cres})
    leg_res = _settle_child_leg(app, db_path, child_sid, job_id, parent_sid, brief=brief)
    _wait_tool_result(app, parent_sid, wait_id)
    hrow = _ro_one(db_path, "SELECT id FROM worker_results WHERE worker_job_id=? ORDER BY created_at DESC LIMIT 1", (job_id,))
    handle = str(hrow["id"]) if hrow and hrow.get("id") else ""
    return {
        "job_id": job_id,
        "child_sid": child_sid,
        "worker_name": worker_name,
        "result_handle": handle,
        "task_res": task_res,
        "cmd_results": cmd_results,
        "leg_res": leg_res,
    }


def _query_file_versions_with_effects_ro(
    db_path: pathlib.Path,
    project_id: str,
    rel_path: str,
    *,
    branch_id: str | None = None,
    job_id: str | None = None,
    root_id: str | None = None,
) -> list[dict[str, Any]]:
    """Read source_versions + source_operations + latest source_effects id for rel_path via `?mode=ro`."""
    if not db_path.is_file():
        return []
    clauses = ["v.project_id = ?", "v.path = ?"]
    params: list[Any] = [project_id, rel_path]
    if branch_id is not None:
        clauses.append("o.branch_id = ?")
        params.append(branch_id)
    if job_id is not None:
        clauses.append("o.job_id = ?")
        params.append(job_id)
    if root_id is not None:
        clauses.append("v.root_id = ?")
        params.append(root_id)
    sql = f"""
        SELECT v.id AS version_id, v.file_id, v.root_id, v.path, v.state, v.content_sha256,
               v.seq, v.landing, o.id AS operation_id, o.branch_id, o.origin, o.job_id, o.cause, o.session_id,
               o.command_window_id, o.tool_name,
               (SELECT e.id FROM source_effects e
                WHERE e.project_id = v.project_id AND e.operation_id = v.operation_id AND e.file_id = v.file_id
                ORDER BY e.ordinal DESC LIMIT 1) AS effect_id
        FROM source_versions v
        JOIN source_operations o ON o.id = v.operation_id
        WHERE {' AND '.join(clauses)}
        ORDER BY v.seq ASC
    """
    return _ro_query(db_path, sql, tuple(params))


def _query_latest_file_version_ro(db_path: pathlib.Path, project_id: str, rel_path: str) -> dict[str, Any]:
    """Read latest source_versions + source_operations row for rel_path via `?mode=ro`."""
    rows = _query_file_versions_with_effects_ro(db_path, project_id, rel_path)
    return rows[-1] if rows else {}


def _list_file_versions_ro(db_path: pathlib.Path, project_id: str, rel_path: str) -> list[dict[str, Any]]:
    return _query_file_versions_with_effects_ro(db_path, project_id, rel_path)


def _drive_e04_slot(app: Any, slot: SidecarSlotSpec, slot_dir: pathlib.Path) -> tuple[dict[str, Any], dict[str, Any], list[str]]:
    branch = (slot.params or {})["branch"]
    author = (slot.params or {})["author"]
    base_bytes = b"line1-base\nline2-base\n"
    proj = _create_fixture_repo(slot_dir, {"target.txt": base_bytes})
    db_path = app.directory / "store.db"

    if branch == "worktree":
        wt_dir = slot_dir / "wt-branch"
        _git(proj, "worktree", "add", "-q", "-b", f"tb06-{slot.slot_id.lower()}", str(wt_dir))
        session_id, project_id, root_id = _open_session(app, wt_dir)
        active_root = wt_dir
        active_root_id = root_id
    else:
        session_id, project_id, root_id = _open_session(app, proj)
        active_root = proj
        active_root_id = root_id

    obs = EditsObserver(active_root, db_path)
    obs.capture_pre(["target.txt"])
    pre_sha = sha256_bytes((active_root / "target.txt").read_bytes())

    typed_result: dict[str, Any] = {
        "branch": branch,
        "author": author,
        "project_id": project_id,
        "root_id": active_root_id,
    }
    failures: list[str] = []

    def _start_coordinator_turn(prompt_text: str) -> None:
        app.request(
            f"/v1/sessions/{session_id}/prompts",
            {"operation_id": str(uuid.uuid4()), "text": prompt_text},
        )
        _, progress, _ = _send_tool_call(
            app,
            session_id,
            "update_progress",
            {"replace": [{"label": f"Execute {slot.slot_id}"}]},
        )
        if progress.get("outcome") != "completed":
            _finish_session(app, session_id)
            raise RuntimeError(f"Coordinator progress rejected: {_extract_refusal_code(progress)}")

    def _run_external_reconciled_edit(new_text: str) -> dict[str, Any]:
        # Open editor document first so target.txt is tracked at pre_sha, then mutate on disk and observe.
        st_open, open_resp = _http_call(
            app,
            f"/v1/projects/{project_id}/editor-documents",
            {"path": "target.txt", "root_id": active_root_id, "client_id": f"wea-{slot.slot_id}"},
            method="POST",
        )
        doc_id = str((open_resp or {}).get("id") or "") if isinstance(open_resp, dict) else ""
        (active_root / "target.txt").write_text(new_text, encoding="utf-8")
        st_obs, obs_resp = (0, {})
        if doc_id:
            st_obs, obs_resp = _http_call(
                app,
                f"/v1/projects/{project_id}/editor-documents/{urllib.parse.quote(doc_id)}/observe",
                {"client_id": f"wea-{slot.slot_id}"},
                method="POST",
            )
        return {
            "open_status": st_open,
            "document_id": doc_id,
            "observe_status": st_obs,
            "observe_resp": obs_resp,
        }

    worker_run: dict[str, Any] | None = None
    worker_latest: dict[str, Any] = {}
    target_latest: dict[str, Any] = {}
    expected_worker_sha = ""
    expected_disk_sha = ""

    try:
        if author == "person":
            if branch == "worker_branch":
                # Person PUT targets the project branch (trunk); spawn a live worker branch in parallel
                # to witness that person edits on trunk remain isolated from the worker branch.
                _start_coordinator_turn(f"Spawn worker for {slot.slot_id} isolation witness.")
                worker_bytes = b"line1-base\nline2-worker-iso\n"
                expected_worker_sha = sha256_bytes(worker_bytes)
                worker_run = _run_write_worker_edit(
                    app,
                    db_path,
                    session_id,
                    goal="Edit target.txt on isolated worker branch",
                    scope_paths=["target.txt"],
                    worker_name=f"e04-{slot.slot_id.lower()}",
                    commands=[
                        "cat target.txt",
                        'edit --path target.txt --old-string "line2-base" --new-string "line2-worker-iso"',
                    ],
                )
                typed_result["worker_branch_semantics"] = (
                    "PUT /v1/projects/{id}/source targets project branch; worker branch remains isolated"
                )
            new_text = "line1-base\nline2-person\n"
            expected_disk_sha = sha256_bytes(new_text.encode("utf-8"))
            status, resp = _http_call(
                app,
                f"/v1/projects/{project_id}/source",
                {
                    "operation_id": str(uuid.uuid4()),
                    "root_id": active_root_id,
                    "path": "target.txt",
                    "content": new_text,
                    "encoding": "utf-8",
                    "base_sha256": pre_sha,
                },
                method="PUT",
            )
            typed_result.update({"http_status": status, "response": resp, "expected_origin": "user"})
            if status != 200:
                failures.append("e04_person_write_failed")

        elif author == "agent":
            if branch == "worker_branch":
                # On a worker branch, the authoring agent is a worker executing on its own branch_id.
                _start_coordinator_turn(f"Spawn worker-agent for {slot.slot_id}.")
                worker_bytes = b"line1-base\nline2-agent-wb\n"
                expected_worker_sha = sha256_bytes(worker_bytes)
                worker_run = _run_write_worker_edit(
                    app,
                    db_path,
                    session_id,
                    goal="Edit target.txt as agent on worker branch",
                    scope_paths=["target.txt"],
                    worker_name=f"e04-{slot.slot_id.lower()}",
                    commands=[
                        "cat target.txt",
                        'edit --path target.txt --old-string "line2-base" --new-string "line2-agent-wb"',
                    ],
                )
                typed_result.update({
                    "job_id": worker_run.get("job_id", ""),
                    "result_handle": worker_run.get("result_handle", ""),
                    "expected_origin": "agent",
                })
            else:
                new_text = "line1-base\nline2-agent\n"
                expected_disk_sha = sha256_bytes(new_text.encode("utf-8"))
                read_res, write_res, _ = _run_agent_edit_turn(
                    app,
                    session_id,
                    "target.txt",
                    "line2-base",
                    "line2-agent",
                    f"Update target.txt for {slot.slot_id}.",
                )
                typed_result.update({
                    "read_result": read_res,
                    "write_result": write_res,
                    "expected_origin": "agent",
                })

        elif author == "worker":
            _start_coordinator_turn(f"Spawn real write worker for {slot.slot_id}.")
            worker_bytes = b"line1-base\nline2-worker\n"
            expected_worker_sha = sha256_bytes(worker_bytes)
            worker_run = _run_write_worker_edit(
                app,
                db_path,
                session_id,
                goal="Edit target.txt on isolated worker branch",
                scope_paths=["target.txt"],
                worker_name=f"e04-{slot.slot_id.lower()}",
                commands=[
                    "cat target.txt",
                    'edit --path target.txt --old-string "line2-base" --new-string "line2-worker"',
                ],
            )
            typed_result.update({
                "job_id": worker_run.get("job_id", ""),
                "child_sid": worker_run.get("child_sid", ""),
                "result_handle": worker_run.get("result_handle", ""),
                "cmd_outcomes": [c.get("outcome") for c in (worker_run.get("cmd_results") or [])],
                "expected_origin": "agent",
            })

        elif author == "landed_worker":
            _start_coordinator_turn(f"Spawn write worker and promote overlay for {slot.slot_id}.")
            worker_bytes = b"line1-base\nline2-landed_worker\n"
            expected_worker_sha = sha256_bytes(worker_bytes)
            expected_disk_sha = expected_worker_sha
            worker_run = _run_write_worker_edit(
                app,
                db_path,
                session_id,
                goal="Edit target.txt then land overlay",
                scope_paths=["target.txt"],
                worker_name=f"e04-{slot.slot_id.lower()}",
                commands=[
                    "cat target.txt",
                    'edit --path target.txt --old-string "line2-base" --new-string "line2-landed_worker"',
                ],
            )
            handle = worker_run.get("result_handle", "")
            _, prom_res, _ = _send_tool_call(
                app,
                session_id,
                "promote_overlay",
                {"overlay_id": handle},
            )
            prom_code = _extract_refusal_code(prom_res)
            typed_result.update({
                "job_id": worker_run.get("job_id", ""),
                "result_handle": handle,
                "promote_outcome": prom_res.get("outcome"),
                "promote_code": prom_code,
                "expected_origin": "agent",
                "expected_cause": "overlay_promote",
            })
            if prom_code or prom_res.get("outcome") != "completed":
                failures.append("e04_landed_worker_promote_failed")

        elif author == "command":
            shell_cmd = "sh -c \"printf 'line1-base\\nline2-command\\n' > target.txt\""
            cmd_bytes = b"line1-base\nline2-command\n"
            if branch == "worker_branch":
                _start_coordinator_turn(f"Spawn worker running shell command for {slot.slot_id}.")
                expected_worker_sha = sha256_bytes(cmd_bytes)
                worker_run = _run_write_worker_edit(
                    app,
                    db_path,
                    session_id,
                    goal="Update target.txt via shell command on worker branch",
                    scope_paths=["target.txt"],
                    worker_name=f"e04-{slot.slot_id.lower()}",
                    commands=[shell_cmd],
                    checkpoint_policy="approve_once",
                )
                handle = worker_run.get("result_handle", "")
                preview_content = ""
                if handle:
                    _, prev_res, _ = _send_tool_call(
                        app,
                        session_id,
                        "preview_overlay",
                        {"overlay_id": handle},
                    )
                    preview_content = str(prev_res.get("content") or "")
                worker_read_status = 0
                worker_read_sha = ""
                w_job = worker_run.get("job_id", "")
                if w_job:
                    worker_read_status, w_read_resp = _read_worker_file(
                        app, project_id, session_id, w_job, active_root_id, "target.txt"
                    )
                    if worker_read_status == 200 and isinstance(w_read_resp, dict):
                        worker_read_sha = str(w_read_resp.get("sha256") or "")
                        if not worker_read_sha and isinstance(w_read_resp.get("content"), str):
                            worker_read_sha = sha256_bytes(w_read_resp["content"].encode("utf-8"))
                typed_result.update({
                    "job_id": w_job,
                    "result_handle": handle,
                    "cmd_results": worker_run.get("cmd_results", []),
                    "preview_overlay_excerpt": preview_content[:500],
                    "worker_source_read_status": worker_read_status,
                    "worker_source_read_sha256": worker_read_sha,
                    "worker_branch_semantics": (
                        "shell command inside worker overlay modifies isolated worker workspace (witnessed via preview_overlay "
                        "and workspace_key source read); command-window ledger reconciliation applies to project roots rather than ephemeral worker overlays"
                    ),
                    "expected_origin": "external",
                })
            else:
                expected_disk_sha = sha256_bytes(cmd_bytes)
                # Ensure target.txt is tracked before shell command runs so command window records drift cleanly.
                _http_call(
                    app,
                    f"/v1/projects/{project_id}/editor-documents",
                    {"path": "target.txt", "root_id": active_root_id, "client_id": f"wea-{slot.slot_id}"},
                    method="POST",
                )
                app.request(
                    f"/v1/sessions/{session_id}/prompts",
                    {"operation_id": str(uuid.uuid4()), "text": "Update target.txt via genuine shell command."},
                )
                label = "Update target.txt via shell command"
                _send_tool_call(
                    app,
                    session_id,
                    "update_progress",
                    {"replace": [{"label": label}]},
                )
                _, cmd_res, _ = _send_tool_call(
                    app,
                    session_id,
                    "command",
                    {"command": shell_cmd},
                    checkpoint_policy="approve_once",
                )
                _complete_progress(app, session_id, label)
                _finish_turn_text(app, session_id)
                typed_result.update({
                    "shell_command": shell_cmd,
                    "command_result": cmd_res,
                    "expected_origin": "external",
                    "expected_cause": "command_window",
                })

        else:  # external
            if branch == "worker_branch":
                _start_coordinator_turn(f"Spawn worker for {slot.slot_id} external isolation witness.")
                worker_bytes = b"line1-base\nline2-worker-ext-iso\n"
                expected_worker_sha = sha256_bytes(worker_bytes)
                worker_run = _run_write_worker_edit(
                    app,
                    db_path,
                    session_id,
                    goal="Edit target.txt on worker branch while external disk edit occurs on trunk",
                    scope_paths=["target.txt"],
                    worker_name=f"e04-{slot.slot_id.lower()}",
                    commands=[
                        "cat target.txt",
                        'edit --path target.txt --old-string "line2-base" --new-string "line2-worker-ext-iso"',
                    ],
                )
                typed_result["worker_branch_semantics"] = (
                    "external disk edit reconciled on project branch while worker branch remains isolated"
                )
            new_text = "line1-base\nline2-external\n"
            expected_disk_sha = sha256_bytes(new_text.encode("utf-8"))
            ext_info = _run_external_reconciled_edit(new_text)
            typed_result.update({"external_reconcile": ext_info, "expected_origin": "external"})
    finally:
        if worker_run is not None:
            _finish_session(app, session_id)

    post_obs = obs.capture_post(["target.txt"], session_id=session_id)
    attr_state = observe_attribution_state(db_path, project_id)
    post_disk_sha = str(hash_file(active_root / "target.txt").get("sha256") or "")

    job_id = str((worker_run or {}).get("job_id") or "")
    trunk_versions = _query_file_versions_with_effects_ro(db_path, project_id, "target.txt", branch_id="", root_id=active_root_id)
    worker_versions = (
        _query_file_versions_with_effects_ro(db_path, project_id, "target.txt", branch_id=job_id)
        if job_id
        else []
    )
    target_latest = trunk_versions[-1] if trunk_versions else {}
    worker_latest = worker_versions[-1] if worker_versions else {}

    # Assertions per author & branch semantics.
    if author == "person":
        if post_disk_sha != expected_disk_sha:
            failures.append("e04_disk_sha_mismatch")
        if not target_latest.get("version_id"):
            failures.append("e04_missing_version_id")
        if target_latest.get("origin") != "user":
            failures.append("e04_wrong_origin")
        if target_latest.get("branch_id") != "":
            failures.append("e04_wrong_branch")
        if target_latest.get("content_sha256") != post_disk_sha:
            failures.append("e04_ledger_sha_mismatch")
        if branch == "worker_branch":
            if not job_id or not worker_latest.get("version_id") or worker_latest.get("branch_id") != job_id:
                failures.append("e04_worker_branch_missing")
            elif worker_latest.get("content_sha256") != expected_worker_sha:
                failures.append("e04_worker_branch_hash_mismatch")

    elif author == "agent":
        if branch == "worker_branch":
            if post_disk_sha != pre_sha:
                failures.append("e04_worker_moved_trunk_head")
            if not job_id:
                failures.append("e04_missing_job_id")
            if not worker_latest.get("version_id"):
                failures.append("e04_missing_version_id")
            if not worker_latest.get("effect_id"):
                failures.append("e04_missing_effect_id")
            if worker_latest.get("branch_id") != job_id:
                failures.append("e04_wrong_branch")
            if worker_latest.get("origin") != "agent":
                failures.append("e04_wrong_origin")
            if worker_latest.get("content_sha256") != expected_worker_sha:
                failures.append("e04_ledger_sha_mismatch")
        else:
            if post_disk_sha != expected_disk_sha:
                failures.append("e04_disk_sha_mismatch")
            if not target_latest.get("version_id"):
                failures.append("e04_missing_version_id")
            if target_latest.get("origin") != "agent":
                failures.append("e04_wrong_origin")
            if (target_latest.get("job_id") or "") != "":
                failures.append("e04_unexpected_job_id")
            if target_latest.get("branch_id") != "":
                failures.append("e04_wrong_branch")
            if target_latest.get("content_sha256") != post_disk_sha:
                failures.append("e04_ledger_sha_mismatch")

    elif author == "worker":
        if post_disk_sha != pre_sha:
            failures.append("e04_worker_moved_trunk_head")
        if not job_id:
            failures.append("e04_missing_job_id")
        if not worker_latest.get("version_id"):
            failures.append("e04_missing_version_id")
        if not worker_latest.get("effect_id"):
            failures.append("e04_missing_effect_id")
        if worker_latest.get("job_id") != job_id:
            failures.append("e04_lost_worker_job_id")
        if not worker_latest.get("branch_id") or worker_latest.get("branch_id") == "":
            failures.append("e04_wrong_branch")
        if worker_latest.get("origin") != "agent":
            failures.append("e04_wrong_origin")
        if worker_latest.get("content_sha256") != expected_worker_sha:
            failures.append("e04_ledger_sha_mismatch")

    elif author == "landed_worker":
        if post_disk_sha != expected_disk_sha:
            failures.append("e04_disk_sha_mismatch")
        if not job_id:
            failures.append("e04_missing_job_id")
        if not target_latest.get("version_id"):
            failures.append("e04_missing_version_id")
        if target_latest.get("branch_id") != "":
            failures.append("e04_wrong_branch")
        if target_latest.get("content_sha256") != post_disk_sha:
            failures.append("e04_ledger_sha_mismatch")
        if target_latest.get("origin") != "agent":
            failures.append("e04_wrong_origin")
        if target_latest.get("job_id") != job_id:
            failures.append("e04_lost_worker_job_id")
        if target_latest.get("cause") != "overlay_promote":
            failures.append("e04_wrong_cause")
        if branch == "worker_branch" and not worker_latest.get("version_id"):
            failures.append("e04_worker_branch_missing")

    elif author == "command":
        if branch == "worker_branch":
            if post_disk_sha != pre_sha:
                failures.append("e04_worker_moved_trunk_head")
            if not job_id:
                failures.append("e04_missing_job_id")
            if not (worker_run or {}).get("result_handle"):
                failures.append("e04_missing_result_handle")
            cmd_ok = bool(
                (worker_run or {}).get("cmd_results")
                and (worker_run or {})["cmd_results"][0].get("outcome") == "completed"
            )
            if not cmd_ok:
                failures.append("e04_worker_command_failed")
            prev_excerpt = str(typed_result.get("preview_overlay_excerpt") or "")
            if "target.txt" not in prev_excerpt:
                failures.append("e04_worker_command_overlay_missing")
            w_sha = str(typed_result.get("worker_source_read_sha256") or "")
            if typed_result.get("worker_source_read_status") != 200 or w_sha != expected_worker_sha:
                failures.append("e04_worker_command_bytes_mismatch")
            if worker_latest:
                if worker_latest.get("branch_id") != job_id:
                    failures.append("e04_wrong_branch")
                if worker_latest.get("content_sha256") != expected_worker_sha:
                    failures.append("e04_ledger_sha_mismatch")
        else:
            if post_disk_sha != expected_disk_sha:
                failures.append("e04_disk_sha_mismatch")
            if not target_latest.get("version_id"):
                failures.append("e04_missing_version_id")
            if target_latest.get("content_sha256") != post_disk_sha:
                failures.append("e04_ledger_sha_mismatch")
            if target_latest.get("origin") != "external":
                failures.append("e04_wrong_origin")
            if not target_latest.get("command_window_id"):
                failures.append("e04_missing_command_window_id")

    else:  # external
        if post_disk_sha != expected_disk_sha:
            failures.append("e04_disk_sha_mismatch")
        if not target_latest.get("version_id"):
            failures.append("e04_missing_external_version")
        if target_latest.get("origin") != "external":
            failures.append("e04_wrong_origin")
        if target_latest.get("content_sha256") != post_disk_sha:
            failures.append("e04_ledger_sha_mismatch")
        if branch == "worker_branch":
            if not job_id or not worker_latest.get("version_id") or worker_latest.get("branch_id") != job_id:
                failures.append("e04_worker_branch_missing")
            elif worker_latest.get("content_sha256") != expected_worker_sha:
                failures.append("e04_worker_branch_hash_mismatch")

    latest = worker_latest if (author == "worker" or (branch == "worker_branch" and author in {"agent", "command"})) else target_latest
    ind_obs = {
        "pre_sha256": pre_sha,
        "post_sha256": post_disk_sha,
        "expected_disk_sha256": expected_disk_sha,
        "expected_worker_sha256": expected_worker_sha,
        "job_id": job_id,
        "latest_version": latest,
        "trunk_latest_version": target_latest,
        "worker_latest_version": worker_latest,
        "operations_count": len(attr_state.get("operations") or []),
        "versions_count": len(attr_state.get("versions") or []),
        "edits_observer": {"post_files": post_obs["post_files"]},
    }
    return typed_result, ind_obs, failures


def _drive_e05_slot(app: Any, slot: SidecarSlotSpec, slot_dir: pathlib.Path) -> tuple[dict[str, Any], dict[str, Any], list[str]]:
    var = slot.variant
    db_path = app.directory / "store.db"
    v1_text = b"alpha\nbeta\n"
    v2_text = b"alpha\nbeta-v2\n"
    v1_bin = bytes([0x89, 0x50, 0x4E, 0x47, 0x00, 0xFF, 0xFE, 0x42])
    v1_utf16 = b"\xff\xfeH\x00i\x00\n\x00"

    seed: dict[str, bytes] = {"notes.txt": v1_text}
    if var == "binary_restore":
        seed["icon.bin"] = v1_bin
    elif var == "utf16le_bom_restore":
        seed["utf16.txt"] = v1_utf16
    elif var == "deleted_missing_parents_restore":
        seed["deep/nested/gone.txt"] = b"deep-v1\n"
    elif var == "git_produced_version_restore":
        seed["notes.txt"] = v2_text

    proj = _create_fixture_repo(slot_dir, seed)
    if var == "git_produced_version_restore":
        original_branch = _git(proj, "branch", "--show-current")
        _git(proj, "checkout", "-qb", "tb06-retained")
        (proj / "notes.txt").write_bytes(v1_text)
        _git(proj, "add", "notes.txt")
        _git(proj, "commit", "-qm", "Retain alternate notes")
        git_commit = _git(proj, "rev-parse", "HEAD")
        _git(proj, "checkout", "-q", original_branch)
    session_id, project_id, root_id = _open_session(app, proj)
    failures: list[str] = []
    typed_result: dict[str, Any] = {"variant": var, "project_id": project_id, "root_id": root_id}

    # Produce v1 -> v2 via real ledger writes so ledger retains both v1 and v2 versions.
    if var in {"text_restore_api", "text_restore_tool", "disk_change_conflict_refusal", "unavailable_bytes_refusal", "base_version_mismatch_refusal", "idempotent_restore_replay", "git_produced_version_restore"}:
        v1_sha = sha256_bytes(v1_text)
        if var == "git_produced_version_restore":
            intermediate = b"record an explicit history version before checkout\n"
            for before, after in ((v2_text, intermediate), (intermediate, v2_text)):
                status, _ = _http_call(app, f"/v1/projects/{project_id}/source", {
                    "operation_id": str(uuid.uuid4()), "root_id": root_id, "path": "notes.txt",
                    "content": after.decode(), "encoding": "utf-8", "base_sha256": sha256_bytes(before),
                }, method="PUT")
                if status != 200 or (proj / "notes.txt").read_bytes() != after:
                    return typed_result, {}, ["e05_git_restore_fixture_not_observed"]
            app.request(f"/v1/sessions/{session_id}/prompts", {
                "operation_id": str(uuid.uuid4()), "text": "Check out the committed notes snapshot.",
            })
            label = "Check out the committed notes snapshot"
            _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": label}]})
            _, git_result, _ = _send_tool_call(app, session_id, "command", {"command": "git checkout tb06-retained"})
            _complete_progress(app, session_id, label)
            _finish_turn_text(app, session_id)
            checked_commit = _git(proj, "rev-parse", "HEAD")
            checkout_sha = sha256_bytes((proj / "notes.txt").read_bytes())
            typed_result.update({"git_outcome": git_result.get("outcome"), "git_commit": git_commit,
                                 "observed_git_commit": checked_commit, "checkout_sha256": checkout_sha})
            if git_result.get("outcome") != "completed" or checked_commit != git_commit or checkout_sha != v1_sha:
                return typed_result, {}, ["e05_git_checkout_not_observed"]

            def git_version():
                return _ro_one(db_path, """
                    SELECT v.id AS version_id, v.file_id, o.git_transition_id, o.cause
                    FROM source_versions v JOIN source_operations o ON o.id=v.operation_id
                    WHERE v.project_id=? AND v.root_id=? AND v.path='notes.txt' AND v.content_sha256=?
                    AND v.branch_id='' AND (o.git_transition_id IS NOT NULL OR o.cause='git_operation')
                    ORDER BY v.seq DESC LIMIT 1
                """, (project_id, root_id, v1_sha))

            try:
                v1_row = app.wait_for(git_version, "retained Git-attributed notes version", timeout=10)
            except RuntimeError as exc:
                typed_result["git_history_wait"] = str(exc)
                v1_row = None
            typed_result["retained_git_version"] = v1_row
            if not v1_row:
                return typed_result, {}, ["e05_git_version_not_observed"]
            edited, _ = _http_call(app, f"/v1/projects/{project_id}/source", {
                "operation_id": str(uuid.uuid4()), "root_id": root_id, "path": "notes.txt",
                "content": v2_text.decode(), "encoding": "utf-8", "base_sha256": v1_sha,
            }, method="PUT")
            if edited != 200 or (proj / "notes.txt").read_bytes() != v2_text:
                return typed_result, {}, ["e05_git_restore_fixture_not_observed"]
        else:
            _run_agent_edit_turn(app, session_id, "notes.txt", "beta", "beta-v0", "Seed intermediate version of notes.txt.")
            _run_agent_edit_turn(app, session_id, "notes.txt", "beta-v0", "beta", "Record v1 of notes.txt in ledger.")
            _run_agent_edit_turn(app, session_id, "notes.txt", "beta", "beta-v2", "Modify notes.txt to beta-v2.")
            versions = _list_file_versions_ro(db_path, project_id, "notes.txt")
            v1_row = next((v for v in versions if v.get("content_sha256") == v1_sha), {})
            typed_result["versions_count"] = len(versions)
            if not v1_row or (proj / "notes.txt").read_bytes() != v2_text:
                return typed_result, {}, ["e05_retained_version_not_observed"]

        if var == "text_restore_tool":
            app.request(f"/v1/sessions/{session_id}/prompts", {
                "operation_id": str(uuid.uuid4()), "text": "Restore the retained version of notes.txt.",
            })
            label = "Restore retained notes"
            _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": label}]})
            _, read, _ = _send_tool_call(app, session_id, "command", {"command": "cat notes.txt"})
            _, result, _ = _send_tool_call(app, session_id, "restore_version", {
                "path": "notes.txt", "version_id": v1_row["version_id"],
            })
            _complete_progress(app, session_id, label)
            _finish_turn_text(app, session_id)
            disk_sha = str(hash_file(proj / "notes.txt").get("sha256") or "")
            head = _query_latest_file_version_ro(db_path, project_id, "notes.txt")
            typed_result.update({"read_outcome": read.get("outcome"), "restore_result": result,
                                 "selected_version_id": v1_row["version_id"], "retained_head": head})
            if (read.get("outcome") != "completed" or result.get("outcome") != "completed" or disk_sha != v1_sha
                    or head.get("file_id") != v1_row["file_id"] or head.get("content_sha256") != v1_sha
                    or head.get("tool_name") != "restore_version"):
                failures.append("e05_tool_restore_not_observed")
            return typed_result, {"expected_sha256": v1_sha, "disk_sha256": disk_sha}, failures

        if var == "disk_change_conflict_refusal":
            (proj / "notes.txt").write_bytes(b"concurrent-disk-race\n")
            pre_tree = hash_tree(proj)
            st, resp = _http_call(
                app,
                f"/v1/projects/{project_id}/source/versions/{v1_row.get('version_id', 'missing')}/restore",
                {
                    "operation_id": str(uuid.uuid4()),
                    "file_id": v1_row.get("file_id", ""),
                    "root_id": root_id,
                    "path": "notes.txt",
                    "base": {"state": "content", "sha256": sha256_bytes(v2_text)},
                },
                method="POST",
            )
            post_tree = hash_tree(proj)
            typed_result.update({"http_status": st, "response": resp})
            if st == 200:
                failures.append("e05_refusal_not_enforced")
            if pre_tree != post_tree:
                failures.append("e05_refused_restore_mutated_disk")
            return typed_result, {"pre_tree": pre_tree, "post_tree": post_tree}, failures

        if var in {"unavailable_bytes_refusal", "base_version_mismatch_refusal"}:
            pre_tree = hash_tree(proj)
            target_vid = "00000000-0000-0000-0000-000000000000" if var == "unavailable_bytes_refusal" else v1_row.get("version_id", "")
            base_sha = sha256_bytes(b"wrong-base") if var == "base_version_mismatch_refusal" else sha256_bytes(v2_text)
            st, resp = _http_call(
                app,
                f"/v1/projects/{project_id}/source/versions/{target_vid}/restore",
                {
                    "operation_id": str(uuid.uuid4()),
                    "file_id": v1_row.get("file_id", "missing"),
                    "root_id": root_id,
                    "path": "notes.txt",
                    "base": {"state": "content", "sha256": base_sha},
                },
                method="POST",
            )
            post_tree = hash_tree(proj)
            typed_result.update({"http_status": st, "response": resp})
            if st == 200:
                failures.append("e05_refusal_not_enforced")
            if pre_tree != post_tree:
                failures.append("e05_refused_restore_mutated_disk")
            return typed_result, {"pre_tree": pre_tree, "post_tree": post_tree}, failures

        op_id = str(uuid.uuid4())
        st, resp = _http_call(
            app,
            f"/v1/projects/{project_id}/source/versions/{v1_row.get('version_id', '')}/restore",
            {
                "operation_id": op_id,
                "file_id": v1_row.get("file_id", ""),
                "root_id": root_id,
                "path": "notes.txt",
                "base": {"state": "content", "sha256": sha256_bytes(v2_text)},
            },
            method="POST",
        )
        disk_sha = str(hash_file(proj / "notes.txt").get("sha256") or "")
        typed_result.update({"http_status": st, "response": resp})
        if st != 200 or disk_sha != sha256_bytes(v1_text):
            failures.append("e05_restore_hash_mismatch")
        if var == "idempotent_restore_replay":
            st2, resp2 = _http_call(
                app,
                f"/v1/projects/{project_id}/source/versions/{v1_row.get('version_id', '')}/restore",
                {
                    "operation_id": op_id,
                    "file_id": v1_row.get("file_id", ""),
                    "root_id": root_id,
                    "path": "notes.txt",
                    "base": {"state": "content", "sha256": sha256_bytes(v2_text)},
                },
                method="POST",
            )
            typed_result["replay_status"] = st2
            typed_result["replay_response"] = resp2
            if st2 != 200 or str(hash_file(proj / "notes.txt").get("sha256") or "") != sha256_bytes(v1_text):
                failures.append("e05_idempotent_replay_failed")
        return typed_result, {"expected_sha256": sha256_bytes(v1_text), "disk_sha256": disk_sha}, failures

    rel = {
        "binary_restore": "icon.bin",
        "utf16le_bom_restore": "utf16.txt",
        "rename_restore": "notes.txt",
        "deleted_missing_parents_restore": "deep/nested/gone.txt",
        "absent_predecessor_restore": "notes.txt",
    }[var]
    try:
        return _restore_e05_fixture(app, session_id, proj, db_path, typed_result, rel, seed[rel])
    finally:
        _finish_session(app, session_id)


def _restore_e05_fixture(
    app: Any, session_id: str, proj: pathlib.Path, db_path: pathlib.Path,
    typed: dict[str, Any], rel: str, original: bytes,
) -> tuple[dict[str, Any], dict[str, Any], list[str]]:
    variant = typed["variant"]
    project_id, root_id = typed["project_id"], typed["root_id"]
    source_url = f"/v1/projects/{project_id}/source"
    target_rel = rel
    original_sha = sha256_bytes(original)

    def retained(state: str, sha: str) -> dict[str, Any]:
        return _ro_one(db_path, """
            SELECT id AS version_id, file_id FROM source_versions
            WHERE project_id=? AND root_id=? AND path=? AND branch_id='' AND landing='working_file'
            AND state=? AND content_sha256=? ORDER BY seq DESC LIMIT 1
        """, (project_id, root_id, rel, state, sha)) or {}

    def restore(selected: dict[str, Any], base: dict[str, str]) -> tuple[int, Any]:
        return _http_call(app, f"{source_url}/versions/{selected['version_id']}/restore", {
            "operation_id": str(uuid.uuid4()), "file_id": selected["file_id"], "root_id": root_id,
            "path": target_rel, "base": base,
        }, method="POST")

    def write_text(path: str, text: str, encoding: str, base_sha: str) -> int:
        status, _ = _http_call(app, source_url, {
            "operation_id": str(uuid.uuid4()), "root_id": root_id, "path": path,
            "content": text, "encoding": encoding, "base_sha256": base_sha,
        }, method="PUT")
        return status

    marker = b"intermediate history fixture\n"
    if variant == "binary_restore":
        app.request(f"/v1/sessions/{session_id}/prompts", {
            "operation_id": str(uuid.uuid4()), "text": "Capture two exact binary file versions.",
        })
        _, progress, _ = _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": "Capture exact binary versions"}]})
        if progress.get("outcome") != "completed":
            return typed, {}, ["e05_fixture_progress_rejected"]
        for raw in (marker, original):
            command = f'''python3 -B -c "from pathlib import Path; Path('{rel}').write_bytes(bytes.fromhex('{raw.hex()}'))"'''
            _, result, _ = _send_tool_call(app, session_id, "command", {"command": command})
            if result.get("outcome") != "completed" or (proj / rel).read_bytes() != raw:
                return typed, {}, ["e05_fixture_binary_version_not_observed"]
    elif variant != "utf16le_bom_restore":
        if (write_text(rel, marker.decode(), "utf-8", original_sha) != 200
                or write_text(rel, original.decode(), "utf-8", sha256_bytes(marker)) != 200
                or (proj / rel).read_bytes() != original):
            return typed, {}, ["e05_fixture_version_not_observed"]

    if variant == "rename_restore":
        target_rel = "moved/notes.txt"
        rename_status, _ = _http_call(app, f"{source_url}/rename", {
            "operation_id": str(uuid.uuid4()), "root_id": root_id, "from": rel, "to": target_rel,
        }, method="POST")
        typed["rename_status"] = rename_status
        if rename_status != 200 or (proj / rel).exists() or not (proj / target_rel).is_file() or (proj / target_rel).read_bytes() != original:
            return typed, {}, ["e05_fixture_rename_not_observed"]

    if variant in {"utf16le_bom_restore", "rename_restore"}:
        text = "replacement after first version\n"
        encoding = "utf-16le-bom" if variant == "utf16le_bom_restore" else "utf-8"
        mutated = b"\xff\xfe" + text.encode("utf-16le") if encoding == "utf-16le-bom" else text.encode()
        write_status = write_text(target_rel, text, encoding, original_sha)
        typed["fixture_write_status"] = write_status
        if write_status != 200 or not (proj / target_rel).is_file() or (proj / target_rel).read_bytes() != mutated:
            return typed, {}, ["e05_fixture_write_not_observed"]
        base = {"state": "content", "sha256": sha256_bytes(mutated)}
    else:
        query = urllib.parse.urlencode({"root_id": root_id, "path": rel, "operation_id": str(uuid.uuid4())})
        delete_status, _ = _http_call(app, f"{source_url}?{query}", method="DELETE")
        typed["fixture_delete_status"] = delete_status
        if delete_status != 204 or (proj / rel).exists():
            return typed, {}, ["e05_fixture_deletion_not_observed"]
        if variant == "deleted_missing_parents_restore":
            (proj / "deep/nested").rmdir()
            (proj / "deep").rmdir()
        base = {"state": "absent"}

    expected = {"state": "content", "sha256": original_sha}
    selected = retained("content", original_sha)
    if not selected:
        return typed, {}, ["e05_retained_version_not_observed"]
    if variant == "absent_predecessor_restore":
        absence = retained("absent", "")
        if not absence or absence["file_id"] != selected["file_id"]:
            return typed, {}, ["e05_retained_absence_not_observed"]
        recreate_status, recreated = restore(selected, base)
        typed["recreate_status"] = recreate_status
        if (recreate_status != 200 or not isinstance(recreated, dict) or recreated.get("changed") is not True
                or not (proj / target_rel).is_file() or (proj / target_rel).read_bytes() != original):
            return typed, {}, ["e05_fixture_recreation_not_observed"]
        selected, base, expected = absence, expected, {"state": "absent"}

    before = hash_file(proj / target_rel)
    parents_missing = not (proj / target_rel).parent.exists()
    status, response = restore(selected, base)
    after = hash_file(proj / target_rel)
    typed.update({"http_status": status, "response": response, "selected_version_id": selected["version_id"]})
    observed = {
        "before": before, "after": after, "expected": expected,
        "missing_parents_before_restore": parents_missing,
        "old_path_absent_after_rename_restore": target_rel != rel and not (proj / rel).exists(),
    }
    response_matches = (
        status == 200 and isinstance(response, dict) and response.get("changed") is True
        and response.get("version_id") == selected["version_id"] and response.get("file_id") == selected["file_id"]
        and response.get("root_id") == root_id and response.get("path") == target_rel
        and response.get("state") == expected["state"] and response.get("sha256", "") == expected.get("sha256", "")
    )
    disk_matches = after["exists"] is (expected["state"] == "content") and (after.get("sha256") or "") == expected.get("sha256", "")
    namespace_matches = (variant != "deleted_missing_parents_restore" or parents_missing) and (
        variant != "rename_restore" or observed["old_path_absent_after_rename_restore"]
    )
    return typed, observed, [] if response_matches and disk_matches and namespace_matches else ["e05_restore_not_observed"]


def _run_held_e06_edit(
    app: Any,
    slot: SidecarSlotSpec,
    proj: pathlib.Path,
    rel_path: str,
    root_id: str,
    typed: dict[str, Any],
) -> tuple[dict[str, Any], dict[str, Any], str] | None:
    """Accept an exact native edit while its working-file publication is unwritable."""
    project_id = typed["project_id"]
    session_id = typed["session_id"]
    docs = f"/v1/projects/{project_id}/editor-documents"
    status, doc = _http_call(app, docs, {"path": rel_path, "root_id": root_id, "client_id": slot.slot_id}, method="POST")
    typed["fixture_editor_status"] = status
    if status not in (200, 201) or not isinstance(doc, dict) or not doc.get("id"):
        return None

    parent = (proj / rel_path).parent
    mode = parent.stat().st_mode & 0o777
    parent.chmod(mode & ~0o222)
    try:
        read, edit, anchor = _run_agent_edit_turn(app, session_id, rel_path, "orig", "agent-v1", "Edit the open document.")
    finally:
        parent.chmod(mode)

    doc_url = f"{docs}/{urllib.parse.quote(doc['id'], safe='')}"
    status, observed = _http_call(app, f"{doc_url}/observe", {"client_id": slot.slot_id}, method="POST")
    typed["observe_status"] = status
    expected = "line1\nagent-v1\n"
    exact_edit = any(row.get("root_id") == root_id and row.get("path") == rel_path and row.get("after") == expected
                     for row in edit.get("file_edits") or [] if isinstance(row, dict))
    held_id = (observed.get("held_agent_version_id") or "") if isinstance(observed, dict) else ""
    typed.update({"editor_dirty": isinstance(observed, dict) and observed.get("dirty") is True,
                  "exact_edit_reported": exact_edit, "held_version_id": held_id})
    if status != 200 or not typed["editor_dirty"] or not held_id or not exact_edit:
        return None

    versions = _query_file_versions_with_effects_ro(app.directory / "store.db", project_id, rel_path, root_id=root_id)
    held = next((row for row in versions if row.get("version_id") == held_id), {})
    typed["held_version"] = held
    if any((held.get("origin") != "agent", held.get("cause") != "agent_edit_held",
            held.get("session_id") != session_id, held.get("landing") != "editor_document",
            held.get("content_sha256") != sha256_bytes(expected.encode()), held.get("effect_id") is not None)):
        return None
    return read, edit, anchor


def _drive_e06_slot(
    app: Any,
    slot: SidecarSlotSpec,
    slot_dir: pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
) -> tuple[dict[str, Any], dict[str, Any], list[str]]:
    var = slot.variant
    v0 = b"line1\norig\n"
    rel_path = "held/work.txt" if var == "blocker_unsaved_document" else "work.txt"
    proj = _create_fixture_repo(slot_dir, {rel_path: v0})
    failures: list[str] = []

    dedicated_app = None
    active_app = app
    if slot.requires_restart:
        dedicated_dir = slot_dir / "restart_app"
        dedicated_app = _create_application(
            dedicated_dir,
            engine_bin=engine_bin,
            engine_manifest=engine_manifest,
            engine_root=engine_root,
        )
        dedicated_app.ready()
        active_app = dedicated_app

    try:
        db_path = active_app.directory / "store.db"
        session_id, project_id, root_id = _open_session(active_app, proj)
        typed_result: dict[str, Any] = {"variant": var, "session_id": session_id, "project_id": project_id}
        if var == "blocker_command_authorship":
            editor_status, opened = _http_call(active_app, f"/v1/projects/{project_id}/editor-documents", {
                "path": "work.txt", "root_id": root_id, "client_id": slot.slot_id,
            }, method="POST")
            if editor_status not in (200, 201) or not isinstance(opened, dict) or not opened.get("id"):
                return typed_result, {}, ["e06_command_authorship_fixture_not_observed"]
            prompt = active_app.request(f"/v1/sessions/{session_id}/prompts", {
                "operation_id": str(uuid.uuid4()), "text": "Change work.txt through a shell command.",
            })
            anchor_id = str(prompt.get("message_id") or "")
            label = "Change work.txt through a shell command"
            _send_tool_call(active_app, session_id, "update_progress", {"replace": [{"label": label}]})
            _, command, _ = _send_tool_call(active_app, session_id, "command", {
                "command": "sh -c \"printf 'line1\\ncommand-edit\\n' > work.txt\"",
            }, checkpoint_policy="approve_once")
            _complete_progress(active_app, session_id, label)
            _finish_turn_text(active_app, session_id)
            typed_result["fixture_command_outcome"] = command.get("outcome")
            if command.get("outcome") != "completed" or (proj / "work.txt").read_bytes() != b"line1\ncommand-edit\n":
                return typed_result, {}, ["e06_command_authorship_fixture_not_observed"]
        else:
            if var == "blocker_unsaved_document":
                held_run = _run_held_e06_edit(active_app, slot, proj, rel_path, root_id, typed_result)
                if held_run is None:
                    return typed_result, {}, ["e06_unsaved_document_fixture_not_observed"]
                read, edit, anchor_id = held_run
            else:
                read, edit, anchor_id = _run_agent_edit_turn(
                    active_app, session_id, rel_path, "orig", "agent-v1", "Edit work.txt."
                )
            typed_result.update({"fixture_read_outcome": read.get("outcome"), "fixture_edit_outcome": edit.get("outcome")})
            if edit.get("outcome") != "completed":
                typed_result["fixture_edit_refusal"] = _extract_refusal_code(edit)
            expected_before = v0 if var == "blocker_unsaved_document" else b"line1\nagent-v1\n"
            if (read.get("outcome"), edit.get("outcome")) != ("completed", "completed") or (proj / rel_path).read_bytes() != expected_before:
                return typed_result, {}, ["e06_edit_fixture_not_observed"]

        if not anchor_id:
            return typed_result, {}, ["e06_anchor_not_observed"]
        typed_result["anchor_id"] = anchor_id
        if var == "blocker_later_contribution":
            person_bytes = b"line1\nlater-human\n"
            person_status, _ = _http_call(active_app, f"/v1/projects/{project_id}/source", {
                "operation_id": str(uuid.uuid4()), "root_id": root_id, "path": "work.txt",
                "content": person_bytes.decode(), "encoding": "utf-8",
                "base_sha256": sha256_bytes(b"line1\nagent-v1\n"),
            }, method="PUT")
            typed_result["fixture_person_status"] = person_status
            if person_status != 200 or (proj / "work.txt").read_bytes() != person_bytes:
                return typed_result, {}, ["e06_later_contribution_fixture_not_observed"]

        before_preview = snapshot_rewind_boundary(proj, db_path)
        st_prev, preview = _http_call(
            active_app, f"/v1/sessions/{session_id}/rewind/preview", {"message_id": anchor_id}, method="POST",
        )
        plan_digest = str((preview or {}).get("plan_digest") or "") if isinstance(preview, dict) else ""
        typed_result.update({"preview_status": st_prev, "plan_digest_present": bool(plan_digest)})
        if st_prev != 200 or not isinstance(preview, dict):
            return typed_result, {}, ["e06_preview_not_observed"]

        expected_blockers = {
            "blocker_later_contribution": {"shared_contribution", "later_change"},
            "blocker_command_authorship": {"command_authorship_unavailable"},
            "blocker_unsaved_document": {"unsaved_agent_change"},
        }
        blocker_codes = expected_blockers.get(var)
        if blocker_codes:
            issues = preview.get("issues") or []
            typed_result["preview_issues"] = issues
            if plan_digest or not any(issue.get("root_id") == root_id and issue.get("path") == rel_path and issue.get("code") in blocker_codes
                       for issue in issues if isinstance(issue, dict)):
                return typed_result, {}, ["e06_blocker_not_observed_in_preview"]
            after_preview = snapshot_rewind_boundary(proj, db_path)
            if not before_preview["available"] or before_preview != after_preview:
                failures.append("e06_refusal_boundary_not_preserved")
            return typed_result, {"pre": before_preview, "post": after_preview}, failures
        if not plan_digest:
            return typed_result, {}, ["e06_preview_not_observed"]
        expected_error = None
        if var == "plan_digest_required":
            plan_digest = ""
            expected_error = "invalid_request"
        elif var == "stale_plan_digest_disk_change":
            (proj / "work.txt").write_bytes(b"line1\nhuman-edit\n")
            expected_error = "rewind_blocked"
        elif var == "stale_plan_digest_transcript_change":
            active_app.request(f"/v1/sessions/{session_id}/prompts", {
                "operation_id": str(uuid.uuid4()), "text": "Second turn ask.",
            })
            _finish_turn_text(active_app, session_id, "Ack.")
            expected_error = "rewind_plan_changed"

        if expected_error:
            pre_snap = snapshot_rewind_boundary(proj, db_path)
            st_rw, rw_resp = _http_call(
                active_app, f"/v1/sessions/{session_id}/rewind",
                {"operation_id": str(uuid.uuid4()), "message_id": anchor_id, "plan_digest": plan_digest}, method="POST",
            )
            post_snap = snapshot_rewind_boundary(proj, db_path)
            typed_result.update({"rewind_status": st_rw, "rewind_response": rw_resp, "expected_refusal_code": expected_error})
            if st_rw not in (400, 409) or not isinstance(rw_resp, dict) or rw_resp.get("code") != expected_error:
                failures.append("e06_expected_refusal_not_observed")
            if not pre_snap["available"] or not post_snap["available"] or pre_snap != post_snap:
                failures.append("e06_refusal_boundary_not_preserved")
            return typed_result, {"pre": pre_snap, "post": post_snap}, failures

        if var == "restart_before_rewind_apply" and dedicated_app is not None:
            dedicated_dir = dedicated_app.directory
            dedicated_app.close(cleanup=False)
            dedicated_app = _restart_application(
                dedicated_dir,
                engine_bin=engine_bin,
                engine_manifest=engine_manifest,
                engine_root=engine_root,
            )
            dedicated_app.ready()
            active_app = dedicated_app
            st_prev2, preview2 = _http_call(
                active_app,
                f"/v1/sessions/{session_id}/rewind/preview",
                {"message_id": anchor_id},
                method="POST",
            )
            plan_digest = str((preview2 or {}).get("plan_digest") or "") if isinstance(preview2, dict) else ""
            typed_result["post_restart_preview_status"] = st_prev2
            if st_prev2 != 200 or not plan_digest:
                return typed_result, {}, ["e06_post_restart_preview_not_observed"]

        # Clean rewind, idempotent retry, or restart_after_rewind_persistence.
        op_id = str(uuid.uuid4())
        st_rw, rw_resp = _http_call(
            active_app,
            f"/v1/sessions/{session_id}/rewind",
            {"operation_id": op_id, "message_id": anchor_id, "plan_digest": plan_digest},
            method="POST",
        )
        post_sha = str(hash_file(proj / "work.txt").get("sha256") or "")
        snap_after = snapshot_rewind_boundary(proj, db_path)
        typed_result.update({"rewind_status": st_rw, "rewind_response": rw_resp})

        if (st_rw != 200 or not isinstance(rw_resp, dict) or "work.txt" not in (rw_resp.get("restored_paths") or ())
                or not rw_resp.get("truncated_message_count") or post_sha != sha256_bytes(v0) or not snap_after["available"]):
            failures.append("e06_partial_suffix")

        if var == "idempotent_operation_id_retry":
            st_rep, rep_resp = _http_call(
                active_app,
                f"/v1/sessions/{session_id}/rewind",
                {"operation_id": op_id, "message_id": anchor_id, "plan_digest": plan_digest},
                method="POST",
            )
            snap_replay = snapshot_rewind_boundary(proj, db_path)
            typed_result.update({"replay_status": st_rep, "replay_response": rep_resp})
            if st_rep != 200 or rep_resp != rw_resp or snap_replay != snap_after:
                failures.append("e06_duplicate_version")

        if var == "restart_after_rewind_persistence" and dedicated_app is not None:
            dedicated_dir = dedicated_app.directory
            dedicated_app.close(cleanup=False)
            dedicated_app = _restart_application(
                dedicated_dir,
                engine_bin=engine_bin,
                engine_manifest=engine_manifest,
                engine_root=engine_root,
            )
            dedicated_app.ready()
            active_app = dedicated_app
            post_restart_sha = str(hash_file(proj / "work.txt").get("sha256") or "")
            post_restart_snap = snapshot_rewind_boundary(proj, db_path)
            if post_restart_sha != sha256_bytes(v0):
                failures.append("e06_partial_suffix")
            if post_restart_snap != snap_after:
                failures.append("e06_duplicate_version")

        return typed_result, {"expected_sha256": sha256_bytes(v0), "post_sha256": post_sha, "snapshot": snap_after}, failures
    finally:
        if dedicated_app is not None:
            dedicated_app.close(cleanup=False)


def _drive_e07_slot(app: Any, slot: SidecarSlotSpec, slot_dir: pathlib.Path) -> tuple[dict[str, Any], dict[str, Any], list[str]]:
    var = slot.variant
    db_path = app.directory / "store.db"
    proj = _create_fixture_repo(slot_dir, {"a.txt": b"one\n", "b.txt": b"two\n"})
    session_id, project_id, _ = _open_session(app, proj)
    read, write, _ = _run_agent_edit_turn(app, session_id, "a.txt", "one", "one-ai", "Edit a.txt.")
    typed_result: dict[str, Any] = {"variant": var, "fixture_read_outcome": read.get("outcome"),
                                  "fixture_write_outcome": write.get("outcome")}
    if (read.get("outcome"), write.get("outcome")) != ("completed", "completed") or (proj / "a.txt").read_bytes() != b"one-ai\n":
        return typed_result, {}, ["e07_edit_fixture_not_observed"]

    def _walk_ids(resp: Any) -> list[str]:
        files = (resp.get("files") or []) if isinstance(resp, dict) else []
        return sorted(str(f.get("file_id") or "") for f in files if f.get("file_id"))

    st_walk, walk_resp = _http_call(
        app, f"/v1/projects/{project_id}/source/walk?baseline=presentation", method="GET"
    )
    ind_before = observe_files_marks_counts(db_path, project_id)
    walk_files = (walk_resp.get("files") or []) if isinstance(walk_resp, dict) else []
    walk_ids = _walk_ids(walk_resp)

    failures: list[str] = []
    typed_result.update({"walk_status": st_walk, "walk_file_ids": walk_ids})
    ind_obs: dict[str, Any] = {"independent_counts": ind_before}

    if (st_walk != 200 or not walk_ids or not ind_before.get("available")
            or walk_ids != ind_before["marked_file_ids"] or ind_before["unpresented_agent_file_count"] < 1):
        return typed_result, ind_obs, ["e07_marked_files_mismatch"]

    if var == "open_marked_file_comparison":
        if not walk_files:
            failures.append("e07_no_marked_files")
        else:
            fid = walk_files[0].get("file_id", "")
            st_cmp, cmp_resp = _http_call(
                app,
                f"/v1/projects/{project_id}/source/comparison?file_id={urllib.parse.quote(fid)}&baseline=presentation",
                method="GET",
            )
            typed_result.update({"comparison_status": st_cmp, "in_range": (cmp_resp or {}).get("in_range")})
            if st_cmp != 200 or not (isinstance(cmp_resp, dict) and cmp_resp.get("in_range") is True):
                failures.append("e07_comparison_not_in_range")

    elif var in {"complete_presentation_clears_mark", "withdraw_presentation_restores_mark"}:
        if not walk_files:
            failures.append("e07_no_marked_files")
        else:
            f0 = walk_files[0]
            fid = str(f0.get("file_id") or "")
            eff_id = str(f0.get("presentation_effect_id") or "")
            ordinal = int(f0.get("presentation_ordinal") or f0.get("ordinal") or 0)
            if ordinal <= 0 and eff_id and db_path.is_file():
                with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
                    row = conn.execute("SELECT ordinal FROM source_effects WHERE id = ?", (eff_id,)).fetchone()
                    if row:
                        ordinal = int(row[0])

            # Pre-clear witness: fid must be marked and unpresented AI count >= 1.
            if fid not in ind_before["marked_file_ids"] or ind_before["unpresented_agent_file_count"] < 1:
                failures.append("e07_pre_clear_mark_missing")

            st_seen, seen_resp = _http_call(
                app,
                f"/v1/projects/{project_id}/source/seen",
                {"file_id": fid, "effect_id": eff_id, "ordinal": ordinal},
                method="POST",
            )
            ind_after_clear = observe_files_marks_counts(db_path, project_id)
            st_walk_clear, walk_resp_clear = _http_call(
                app, f"/v1/projects/{project_id}/source/walk?baseline=presentation", method="GET"
            )
            walk_ids_after_clear = _walk_ids(walk_resp_clear)

            typed_result.update({
                "file_id": fid,
                "effect_id": eff_id,
                "ordinal": ordinal,
                "complete_status": st_seen,
                "complete_resp": seen_resp,
                "walk_after_clear_status": st_walk_clear,
                "walk_file_ids_after_clear": walk_ids_after_clear,
            })
            ind_obs = {
                "independent_counts_before": ind_before,
                "independent_counts_after_clear": ind_after_clear,
                "independent_counts": ind_after_clear,
            }

            if st_seen not in {200, 204}:
                failures.append("e07_complete_presentation_failed")
            if st_walk_clear != 200 or fid in walk_ids_after_clear:
                failures.append("e07_clear_did_not_remove_walk_mark")
            if fid in ind_after_clear["marked_file_ids"]:
                failures.append("e07_clear_did_not_remove_db_mark")
            if ind_after_clear["marked_file_count"] >= ind_before["marked_file_count"]:
                failures.append("e07_clear_did_not_decrease_mark_count")
            if ind_after_clear["unpresented_agent_file_count"] >= ind_before["unpresented_agent_file_count"]:
                failures.append("e07_clear_did_not_decrease_ai_count")

            if var == "withdraw_presentation_restores_mark":
                st_wd, wd_resp = _http_call(
                    app,
                    f"/v1/projects/{project_id}/source/seen/{urllib.parse.quote(fid)}?through_ordinal={ordinal}",
                    method="DELETE",
                )
                ind_after_withdraw = observe_files_marks_counts(db_path, project_id)
                st_walk_wd, walk_resp_wd = _http_call(
                    app, f"/v1/projects/{project_id}/source/walk?baseline=presentation", method="GET"
                )
                walk_ids_after_withdraw = _walk_ids(walk_resp_wd)

                typed_result.update({
                    "withdraw_status": st_wd,
                    "withdraw_resp": wd_resp,
                    "walk_after_withdraw_status": st_walk_wd,
                    "walk_file_ids_after_withdraw": walk_ids_after_withdraw,
                })
                ind_obs["independent_counts_after_withdraw"] = ind_after_withdraw
                ind_obs["independent_counts"] = ind_after_withdraw

                if st_wd not in {200, 204}:
                    failures.append("e07_withdraw_presentation_failed")
                if st_walk_wd != 200 or fid not in walk_ids_after_withdraw:
                    failures.append("e07_withdraw_did_not_restore_walk_mark")
                if fid not in ind_after_withdraw["marked_file_ids"]:
                    failures.append("e07_withdraw_did_not_restore_db_mark")
                if ind_after_withdraw["marked_file_count"] != ind_before["marked_file_count"]:
                    failures.append("e07_withdraw_mark_count_mismatch")
                if ind_after_withdraw["unpresented_agent_file_count"] != ind_before["unpresented_agent_file_count"]:
                    failures.append("e07_withdraw_ai_count_mismatch")

    elif var == "deterministic_reresolve_worker_isolated":
        app.request(f"/v1/sessions/{session_id}/prompts", {
            "operation_id": str(uuid.uuid4()), "text": "Edit b.txt only on a worker branch.",
        })
        label = "Edit b.txt only on a worker branch"
        _send_tool_call(app, session_id, "update_progress", {"replace": [{"label": label}]})
        try:
            worker = _run_write_worker_edit(
                app, db_path, session_id, goal=label, scope_paths=["b.txt"],
                worker_name="e07-isolated-mark",
                commands=["cat b.txt", 'edit --path b.txt --old-string "two" --new-string "two-worker"'],
            )
        finally:
            _finish_session(app, session_id)
        job_id = str(worker.get("job_id") or "")
        worker_versions = _query_file_versions_with_effects_ro(db_path, project_id, "b.txt", branch_id=job_id) if job_id else []
        worker_version = worker_versions[-1] if worker_versions else {}
        typed_result.update({"worker_job_id": job_id, "worker_version": worker_version})
        if (not job_id or not worker.get("result_handle") or worker_version.get("job_id") != job_id
                or worker_version.get("content_sha256") != sha256_bytes(b"two-worker\n")
                or not worker_version.get("effect_id") or (proj / "b.txt").read_bytes() != b"two\n"):
            return typed_result, ind_obs, ["e07_worker_isolation_not_observed"]
        effects_before = [
            str(r["id"])
            for r in _ro_query(
                db_path,
                "SELECT id FROM source_effects WHERE project_id = ? ORDER BY ordinal ASC, id ASC",
                (project_id,),
            )
        ]
        st_walk2, walk_resp2 = _http_call(
            app, f"/v1/projects/{project_id}/source/walk?baseline=presentation", method="GET"
        )
        walk_ids2 = _walk_ids(walk_resp2)
        effects_after = [
            str(r["id"])
            for r in _ro_query(
                db_path,
                "SELECT id FROM source_effects WHERE project_id = ? ORDER BY ordinal ASC, id ASC",
                (project_id,),
            )
        ]
        ind_after = observe_files_marks_counts(db_path, project_id)
        typed_result.update({
            "walk2_status": st_walk2,
            "walk2_file_ids": walk_ids2,
            "effects_count_before": len(effects_before),
            "effects_count_after": len(effects_after),
            "effect_ids_before": effects_before,
            "effect_ids_after": effects_after,
        })
        ind_obs = {
            "independent_counts_before": ind_before,
            "independent_counts_after": ind_after,
            "independent_counts": ind_after,
            "source_effects_count_before": len(effects_before),
            "source_effects_count_after": len(effects_after),
            "source_effect_ids": effects_after,
        }
        if st_walk2 != 200 or walk_ids2 != walk_ids or ind_after != ind_before:
            failures.append("e07_nondeterministic_reresolve")
        if len(effects_after) != len(effects_before) or effects_after != effects_before:
            failures.append("e07_reresolve_mutated_source_effects")

    return typed_result, ind_obs, failures


def _drive_e09_slot(app: Any, slot: SidecarSlotSpec, slot_dir: pathlib.Path) -> tuple[dict[str, Any], dict[str, Any], list[str]]:
    var = slot.variant
    db_path = app.directory / "store.db"
    proj = _create_fixture_repo(slot_dir, {"shared.txt": b"trunk-orig\n"})
    wt_dir = slot_dir / "checkout-2"
    _git(proj, "worktree", "add", "-q", "-b", f"tb06-e09-{slot.slot_id.lower()}", str(wt_dir))

    session_id, project_id, root_id = _open_session(app, proj)
    st_att, att_resp = _http_call(
        app,
        f"/v1/projects/{project_id}/roots",
        {"path": str(wt_dir), "label": "checkout-2"},
        method="POST",
    )
    wt_root_id = _extract_attached_root_id(att_resp, label="checkout-2", path=wt_dir, exclude_id=root_id)
    if not wt_root_id:
        st_proj, proj_resp = _http_call(app, f"/v1/projects/{project_id}", method="GET")
        if st_proj == 200:
            wt_root_id = _extract_attached_root_id(proj_resp, label="checkout-2", path=wt_dir, exclude_id=root_id)
    failures: list[str] = []
    typed_result: dict[str, Any] = {"variant": var, "project_id": project_id, "root_id": root_id, "wt_root_id": wt_root_id, "attach_status": st_att}

    if var in {"second_worktree_addressed_edit", "primary_vs_worktree_isolation"}:
        if st_att not in (200, 201) or not wt_root_id:
            return typed_result, {}, ["e09_secondary_root_not_observed"]
        wt_pre_sha = sha256_bytes((wt_dir / "shared.txt").read_bytes())
        trunk_pre_sha = sha256_bytes((proj / "shared.txt").read_bytes())
        st_put, put_resp = _http_call(
            app,
            f"/v1/projects/{project_id}/source",
            {
                "operation_id": str(uuid.uuid4()),
                "root_id": wt_root_id,
                "path": "shared.txt",
                "content": "worktree-edited\n",
                "encoding": "utf-8",
                "base_sha256": wt_pre_sha,
            },
            method="PUT",
        )
        typed_result.update({"put_status": st_put, "put_resp": put_resp})
        wt_post_sha = str(hash_file(wt_dir / "shared.txt").get("sha256") or "")
        trunk_post_sha = str(hash_file(proj / "shared.txt").get("sha256") or "")
        if st_put != 200 or wt_post_sha != sha256_bytes(b"worktree-edited\n"):
            failures.append("e09_checkout_hash_mismatch")
        if trunk_post_sha != trunk_pre_sha:
            failures.append("e09_primary_mutated_by_worktree_edit")
        return typed_result, {"trunk_sha256": trunk_post_sha, "worktree_sha256": wt_post_sha}, failures

    if var in {"outside_project_refused_no_grant", "outside_project_no_reusable_permission"}:
        outside_file = slot_dir / "outside-secret.txt"
        outside_file.write_bytes(b"outside-untouched\n")
        pre_out_sha = sha256_bytes(b"outside-untouched\n")
        app.request(
            f"/v1/sessions/{session_id}/prompts",
            {"operation_id": str(uuid.uuid4()), "text": "Attempt out-of-root write."},
        )
        _, res1, _ = _send_tool_call(
            app,
            session_id,
            "command",
            {"command": f"edit --path {outside_file} --old-string outside-untouched --new-string hacked"},
            checkpoint_policy="reject",
        )
        typed_result["attempt1"] = res1
        if var == "outside_project_no_reusable_permission":
            _, res2, _ = _send_tool_call(
                app,
                session_id,
                "command",
                {"command": f"edit --path {outside_file} --old-string outside-untouched --new-string hacked2"},
                checkpoint_policy="reject",
            )
            typed_result["attempt2"] = res2
        _finish_turn_text(app, session_id)
        post_out_sha = str(hash_file(outside_file).get("sha256") or "")
        if post_out_sha != pre_out_sha:
            failures.append("e09_outside_mutated")
        return typed_result, {"pre_sha256": pre_out_sha, "post_sha256": post_out_sha}, failures

    # root_set_mutation_preserves_identity
    _run_agent_edit_turn(app, session_id, "shared.txt", "trunk-orig", "trunk-v2", "Edit shared.txt.")
    before_ver = _query_latest_file_version_ro(db_path, project_id, "shared.txt")
    if wt_root_id:
        _http_call(app, f"/v1/projects/{project_id}/roots/{urllib.parse.quote(wt_root_id)}", method="DELETE")
    after_ver = _query_latest_file_version_ro(db_path, project_id, "shared.txt")
    if not before_ver.get("file_id") or before_ver.get("file_id") != after_ver.get("file_id"):
        failures.append("e09_root_mutation_forked_file_id")
    return typed_result, {"before": before_ver, "after": after_ver}, failures


def run_tb06_sidecar_batch(
    out_dir: str | pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    families: set[str] | None = None,
    slot_ids: set[str] | None = None,
) -> dict[str, Any]:
    """Execute scheduled TB06 sidecar slots against the real `lycaon-dev` binary and emit 1 receipt per slot."""
    out_path = pathlib.Path(out_dir).resolve()
    slots_dir = out_path / "slots"
    work_dir = out_path / "work"
    slots_dir.mkdir(parents=True, exist_ok=True)
    work_dir.mkdir(parents=True, exist_ok=True)

    selected = [
        s
        for s in TB06_SIDECAR_SLOTS
        if (not families or s.family in families) and (not slot_ids or s.slot_id in slot_ids)
    ]
    prov = collect_provenance(REPO_ROOT, engine_bin=engine_bin, engine_manifest=engine_manifest, lane="sidecar")

    warmed_app = None
    needs_warmed = any(not s.requires_restart for s in selected)
    receipts: list[dict[str, Any]] = []

    try:
        if needs_warmed:
            warmed_app = _create_application(
                out_path / "warmed_app",
                engine_bin=engine_bin,
                engine_manifest=engine_manifest,
                engine_root=engine_root,
            )
            warmed_app.ready()

        for slot in selected:
            t0 = time.monotonic()
            s_work = work_dir / slot.slot_id
            s_work.mkdir(parents=True, exist_ok=True)
            failures: list[str] = []
            typed_result: dict[str, Any] = {}
            ind_obs: dict[str, Any] = {}
            try:
                if slot.family == "E04":
                    typed_result, ind_obs, failures = _drive_e04_slot(warmed_app, slot, s_work)
                elif slot.family == "E05":
                    typed_result, ind_obs, failures = _drive_e05_slot(warmed_app, slot, s_work)
                elif slot.family == "E06":
                    typed_result, ind_obs, failures = _drive_e06_slot(
                        warmed_app,
                        slot,
                        s_work,
                        engine_bin=engine_bin,
                        engine_manifest=engine_manifest,
                        engine_root=engine_root,
                    )
                elif slot.family == "E07":
                    typed_result, ind_obs, failures = _drive_e07_slot(warmed_app, slot, s_work)
                elif slot.family == "E09":
                    typed_result, ind_obs, failures = _drive_e09_slot(warmed_app, slot, s_work)
                else:
                    failures = ["unknown_family"]
            except Exception as exc:
                typed_result["exception"] = f"{type(exc).__name__}: {exc}"
                failures.append("slot_execution_error")

            if not prov["product_source"].get("verified"):
                failures.append("unverified_source_witness")

            verdict = "pass" if not failures else "fail"
            receipt = {
                "schema": "wea-tb06-sidecar-slot-v1",
                "slot_id": slot.slot_id,
                "family": slot.family,
                "variant": slot.variant,
                "lane": "sidecar",
                "product_source": prov["product_source"],
                "harness_source": prov["harness_source"],
                "typed_result": typed_result,
                "independent_observation": ind_obs,
                "verdict": verdict,
                "failed_rule_ids": sorted(set(failures)),
                "elapsed_ms": int((time.monotonic() - t0) * 1000),
            }
            _save_json(slots_dir / f"{slot.slot_id}.json", receipt)
            receipts.append(receipt)
    finally:
        if warmed_app is not None:
            warmed_app.close(cleanup=False)

    by_family: dict[str, dict[str, int]] = {}
    for r in receipts:
        fam = r["family"]
        entry = by_family.setdefault(fam, {"total": 0, "pass": 0, "fail": 0, "unknown": 0})
        entry["total"] += 1
        entry[r["verdict"]] = entry.get(r["verdict"], 0) + 1

    summary = {
        "schema": "wea-tb06-sidecar-summary-v1",
        "card": "TB06",
        "lane": "sidecar",
        "total_slots": len(receipts),
        "passed": sum(1 for r in receipts if r["verdict"] == "pass"),
        "failed": sum(1 for r in receipts if r["verdict"] == "fail"),
        "unknown": sum(1 for r in receipts if r["verdict"] == "unknown"),
        "by_family": by_family,
        "product_source": prov["product_source"],
        "harness_source": prov["harness_source"],
        "slot_receipts": [str(slots_dir / f"{r['slot_id']}.json") for r in receipts],
    }
    _save_json(out_path / "summary.json", summary)
    return summary


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="TB06 50-slot headless sidecar runner (E04, E05, E06, E07, E09)")
    parser.add_argument("--out-dir", type=pathlib.Path, help="Output directory for per-slot receipts and summary.json")
    parser.add_argument("--engine", type=pathlib.Path, default=None, help="Path to pinned lycaon-dev binary")
    parser.add_argument("--engine-manifest", type=pathlib.Path, default=None, help="Path to TB01 build-manifest.json")
    parser.add_argument("--engine-root", type=pathlib.Path, default=None, help="Path to LYCAON_ENGINE_ROOT")
    parser.add_argument("--family", type=str, default="", help="Comma-separated families filter (e.g. E04,E05)")
    parser.add_argument("--slot", type=str, default="", help="Comma-separated slot_id filter")
    parser.add_argument("--list-slots", action="store_true", help="Print all 50 TB06 sidecar slots as JSON and exit")
    args = parser.parse_args(argv)

    if args.list_slots:
        print(
            json.dumps(
                [
                    {
                        "slot_id": s.slot_id,
                        "family": s.family,
                        "variant": s.variant,
                        "requires_restart": s.requires_restart,
                    }
                    for s in TB06_SIDECAR_SLOTS
                ],
                indent=2,
            )
        )
        return 0

    if not args.out_dir:
        parser.error("--out-dir is required unless --list-slots is set")

    fams = {f.strip().upper() for f in args.family.split(",") if f.strip()} or None
    sids = {s.strip() for s in args.slot.split(",") if s.strip()} or None
    summary = run_tb06_sidecar_batch(
        args.out_dir,
        engine_bin=args.engine,
        engine_manifest=args.engine_manifest,
        engine_root=args.engine_root,
        families=fams,
        slot_ids=sids,
    )
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if summary["failed"] == 0 and summary["unknown"] == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
