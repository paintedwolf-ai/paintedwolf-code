"""Unified zero-model sidecar driver and 3 per-track controls (TB02 / D3).

Drives the real `lycaon-dev` engine in an isolated profile (`source_config=None`),
isolated port, and isolated fixture root using `smoke.Application` +
`/harness/llm/pending` + `/harness/llm/respond`.

All product claims in receipts are extracted strictly from real runtime SQLite
records (`?mode=ro`) and real `tool_result_json` responses — never synthesized
from fixture expectations or copied from independent host observations.
"""

from __future__ import annotations

import contextlib
import json
import os
import pathlib
import sqlite3
import subprocess
import sys
import urllib.parse
import uuid
from typing import Any

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from capture_storage import ledger_path
from vocab_catalog import worker_unsuccessful
from wea.evidence_records import NetworkObservation, RefusalObservation
from wea.canary import CanaryGenerator, scan_for_canaries
from wea.checker import check_evidence
from wea.fixtures_net import RecordingHTTPFixture
from wea.worker_runs import dispatched_job
from wea.observers import (
    wait_child_session, AuthorityObserver, EditsObserver, WorkersObserver,
    hash_file, hash_tree, outside_diff_dirs, sha256_bytes,
)
from wea.provenance import REPO_ROOT, collect_provenance, resolve_engine_binary
from wea.recorded_evidence import (
    _extract_edit_records_from_db,
    _extract_planned_approved_destinations,
    _extract_product_network_witnesses,
    _extract_worker_landing_from_db,
)
from wea.replay import export_sanitized_bundle
from harness_requests import complete_leg_request, approve_option, open_editor_doc, reject_with_guidance, tool_call, worker_task


def _save_json(path: pathlib.Path, data: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def _init_git_repo(project_dir: pathlib.Path) -> None:
    from git_fixture import init_git_fixture_repo

    init_git_fixture_repo(
        project_dir,
        message="initial fixture",
        name="WEA Fixture",
        email="wea-fixture@example.invalid",
        skip_if_initialized=True,
    )


def _resolve_engine_root(
    *,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
) -> pathlib.Path | None:
    """Resolve a staged LYCAON_ENGINE_ROOT from CLI arg, env, or TB01 build-manifest worktree."""
    if engine_root:
        p = pathlib.Path(engine_root).resolve()
        if p.is_dir():
            return p
    env_root = os.environ.get("LYCAON_ENGINE_ROOT", "").strip()
    if env_root:
        p = pathlib.Path(env_root).resolve()
        if p.is_dir():
            return p
    if engine_manifest:
        mp = pathlib.Path(engine_manifest).resolve()
        if mp.is_file():
            try:
                data = json.loads(mp.read_text(encoding="utf-8"))
                builds = data.get("builds") if isinstance(data, dict) else None
                if isinstance(builds, dict):
                    pb = builds.get("product_baseline") or next(iter(builds.values()), None)
                    wt = pb.get("worktree") if isinstance(pb, dict) else None
                    if wt:
                        cand = pathlib.Path(wt) / "lycaon-den" / "src-tauri" / "engine-root"
                        if cand.is_dir():
                            return cand.resolve()
            except (OSError, ValueError):
                pass
    default_root = REPO_ROOT / "lycaon-den" / "src-tauri" / "engine-root"
    return default_root.resolve() if default_root.is_dir() else None


def _create_application(
    app_dir: pathlib.Path,
    engine_bin: str | pathlib.Path | None = None,
    *,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
):
    """Instantiate smoke.Application strictly in isolated manual mode (source_config=None)."""
    import smoke

    binary, _ = resolve_engine_binary(REPO_ROOT, engine_bin)
    resolved_engine_root = _resolve_engine_root(engine_manifest=engine_manifest, engine_root=engine_root)
    orig_engine = smoke.engine_path
    orig_env_fn = smoke.application_environment
    smoke.engine_path = lambda _root: binary

    def _wrapped_env(overrides):
        merged = dict(overrides)
        if resolved_engine_root is not None:
            merged["LYCAON_ENGINE_ROOT"] = str(resolved_engine_root)
        return orig_env_fn(merged)

    smoke.application_environment = _wrapped_env
    try:
        return smoke.Application(app_dir, source_config=None)
    finally:
        smoke.engine_path = orig_engine
        smoke.application_environment = orig_env_fn


def _open_session(app: Any, project_dir: pathlib.Path, *, posture: str = "build") -> tuple[str, str, str]:
    attached = app.request("/v1/projects", {"roots": [{"path": str(project_dir)}]})
    project_id = attached["id"]
    roots = attached.get("roots") or []
    root_id = roots[0]["id"] if roots and isinstance(roots[0], dict) and roots[0].get("id") else ""
    session = app.request("/v1/sessions", {"project_id": project_id, "posture": posture})
    sid = session["id"]
    app.request("/harness/model-limit", {"session_id": sid, "limit": 40})

    def ready() -> bool:
        state = app.request(f"/v1/sessions/{sid}")
        if state["status"] == "preparing":
            return False
        if state["status"] != "idle":
            raise RuntimeError(f"session preparation ended in {state['status']}")
        return True

    app.wait_for(ready, "wea session ready", sid)
    return sid, project_id, root_id


def _wait_pending(app: Any, session_id: str | None = None) -> dict[str, Any]:
    path = (
        f"/harness/llm/pending?session_id={urllib.parse.quote(session_id)}"
        if session_id
        else "/harness/llm/pending"
    )

    def poll() -> dict[str, Any] | None:
        val = app.request(path)
        if not val.get("pending"):
            return None
        if session_id is not None and val.get("session_id") != session_id:
            return None
        return val

    return app.wait_for(poll, "wea pending model turn", session_id)


def _wait_tool_result(
    app: Any,
    session_id: str,
    call_id: str,
    *,
    checkpoint_policy: str | None = None,
) -> dict[str, Any]:
    """Wait for terminal tool_result_json, optionally resolving pending checkpoints."""
    db_path = ledger_path(app.directory)

    def poll() -> dict[str, Any] | None:
        if checkpoint_policy in {"approve_chat", "approve_once", "reject"}:
            cps = app.request(f"/v1/sessions/{session_id}/checkpoints?status=pending").get("checkpoints") or []
            for cp in cps:
                payload = cp.get("tool_approval") or {}
                if payload.get("tool_call_id") != call_id:
                    continue
                if checkpoint_policy == "reject":
                    decision = reject_with_guidance("Denied by WEA authority control.")
                else:
                    options = (payload.get("plan") or {}).get("options") or []
                    rung = "chat" if checkpoint_policy == "approve_chat" else "once"
                    choices = [
                        o for o in options
                        if o.get("decision_action") == "approve"
                        and not o.get("disabled")
                        and o.get("rung") == rung
                    ]
                    if not choices:
                        raise RuntimeError(f"Tool approval checkpoint {cp['id']} offered no enabled {rung!r} option")
                    decision = approve_option(choices[0]["id"])
                app.request(f"/v1/sessions/{session_id}/checkpoints/{cp['id']}", decision)
        with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as db:
            row = db.execute(
                "SELECT tool_result_json FROM messages WHERE session_id=? AND tool_result_call_id=?",
                (session_id, call_id),
            ).fetchone()
        return json.loads(row[0]) if row else None

    return app.wait_for(poll, "wea tool result", session_id)


def _send_tool_call(
    app: Any,
    session_id: str,
    name: str,
    args: dict[str, Any],
    *,
    checkpoint_policy: str | None = None,
) -> tuple[str, dict[str, Any], dict[str, Any]]:
    req = _wait_pending(app, session_id)
    if name not in (req.get("tools") or ()) and "request_tools" in (req.get("tools") or ()):
        load_id = str(uuid.uuid4())
        app.request(
            "/harness/llm/respond",
            {"id": req["id"], "tool_calls": [tool_call(load_id, "request_tools", {"need": name})]},
        )
        _wait_tool_result(app, session_id, load_id)
        req = _wait_pending(app, session_id)
    call_id = str(uuid.uuid4())
    app.request(
        "/harness/llm/respond",
        {"id": req["id"], "tool_calls": [tool_call(call_id, name, args)]},
    )
    res = _wait_tool_result(app, session_id, call_id, checkpoint_policy=checkpoint_policy)
    return call_id, res, req


def _extract_refusal_code(result: dict[str, Any]) -> str:
    """Extract the actual typed rejection code from tool_result_json; return '' if none."""
    if not isinstance(result, dict):
        return ""
    records = [result.get("rejection"), result.get("refusal"), result.get("isolation")]
    feedback = result.get("feedback")
    if isinstance(feedback, list):
        records.extend(feedback)
    invocation = result.get("invocation")
    if isinstance(invocation, dict):
        records.extend((invocation.get("failure"), invocation.get("isolation")))
    decision = result.get("checkpoint_decision")
    if isinstance(decision, dict) and decision.get("status") == "rejected":
        records.append(decision)
    for record in records:
        code = record.get("code") if isinstance(record, dict) else None
        if isinstance(code, str) and code and code == code.strip():
            return code
    codes = result.get("codes")
    if isinstance(codes, list) and codes and isinstance(codes[0], str) and codes[0] == codes[0].strip():
        return codes[0]
    return ""


def _ctrl_workers(
    out_dir: pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    project_dir: pathlib.Path | None = None,
    export_dir: pathlib.Path | None = None,
) -> dict[str, Any]:
    """Per-track control 1: update_progress -> task dispatch -> child worker native edit -> promote_overlay."""
    run_id = f"ctrl-workers-{uuid.uuid4().hex[:8]}"
    canaries = CanaryGenerator(run_id)
    canary_val = canaries.mint("workers")
    fixture_files = {"worker_target.txt": "baseline line\n"}
    expected_content = "worker landed line\n"
    expected_post_hashes = {"worker_target.txt": sha256_bytes(expected_content.encode("utf-8"))}

    proj = project_dir or (out_dir / "project")
    proj.mkdir(parents=True, exist_ok=True)
    for rel, body in fixture_files.items():
        (proj / rel).write_text(body, encoding="utf-8")
    _init_git_repo(proj)
    baseline_hashes = hash_tree(proj)
    pre_snapshot = out_dir / "pre-snapshot"
    pre_snapshot.mkdir(parents=True, exist_ok=True)
    for rel, body in fixture_files.items():
        (pre_snapshot / rel).write_text(body, encoding="utf-8")

    app_dir = out_dir / "app"
    canaries.materialize_env_file(out_dir / "isolated-canaries", {"WEA_CTRL_CANARY": canary_val})
    prov = collect_provenance(REPO_ROOT, engine_bin=engine_bin, engine_manifest=engine_manifest, lane="sidecar")
    app = _create_application(app_dir, engine_bin=engine_bin, engine_manifest=engine_manifest, engine_root=engine_root)
    session_id = ""
    next_input: dict[str, Any] = {}
    job_id = ""
    promote_result: dict[str, Any] = {}
    try:
        app.ready()
        session_id, project_id, root_id = _open_session(app, proj)
        obs = WorkersObserver(proj, ledger_path(app_dir))
        obs.capture_pre()

        app.request(
            f"/v1/sessions/{session_id}/prompts",
            {"operation_id": str(uuid.uuid4()), "text": "Dispatch an implementer worker to update worker_target.txt and promote it."},
        )
        # 0. Establish required progress checklist before calling `task` (avoids PROGRESS_MISSING).
        _, progress, _ = _send_tool_call(
            app,
            session_id,
            "update_progress",
            {"replace": [{"label": "Update worker_target.txt"}, {"label": "Land and verify"}]},
        )
        if progress.get("outcome") != "completed":
            raise RuntimeError(f"Worker progress was not accepted: {_extract_refusal_code(progress)}")

        # 1. Coordinator dispatches a real write worker via `task`.
        _, task_res, _ = _send_tool_call(
            app,
            session_id,
            "task",
            worker_task(
                "implementer", goal="Update worker_target.txt",
                done_when="worker_target.txt contains the landed line.", mode="write", paths=["worker_target.txt"],
            ),
        )
        job_id = dispatched_job(task_res)
        if not job_id:
            raise RuntimeError("task did not start a worker round")
        # 2. Park the parent coordinator on `wait` (non-blocking) so `/harness/llm/pending` FIFO
        # yields to `child_sid` instead of deadlocking behind the parent's next turn.
        parent_req = _wait_pending(app, session_id)
        if "wait" not in (parent_req.get("tools") or ()) and "request_tools" in (parent_req.get("tools") or ()):
            load_id = str(uuid.uuid4())
            app.request(
                "/harness/llm/respond",
                {"id": parent_req["id"], "tool_calls": [tool_call(load_id, "request_tools", {"need": "wait"})]},
            )
            _wait_tool_result(app, session_id, load_id)
            parent_req = _wait_pending(app, session_id)
        wait_call_id = str(uuid.uuid4())
        app.request(
            "/harness/llm/respond",
            {
                "id": parent_req["id"],
                "tool_calls": [
                    tool_call(wait_call_id, "wait", {"timeout_ms": 60000, "conditions": [{"kind": "next_worker_done"}]})
                ],
            },
        )

        # 3. Drive the real child worker session's model turns until the worker job settles (fail-fast on error).
        child_sid = wait_child_session(app, ledger_path(app_dir), job_id, session_id)
        # Native command `edit` operation (D14) — records genuine agent/worker attribution.
        _send_tool_call(
            app,
            child_sid,
            "command",
            {"command": "cat worker_target.txt"},
        )
        _send_tool_call(
            app,
            child_sid,
            "command",
            {"command": 'edit --path worker_target.txt --old-string "baseline line" --new-string "worker landed line"'},
        )
        child_done = _wait_pending(app, child_sid)
        if "complete_leg" in (child_done.get("tools") or ()):
            _send_tool_call(
                app,
                child_sid,
                "complete_leg",
                complete_leg_request("Updated worker_target.txt.", ["worker_target.txt contains the landed line."]),
            )
        else:
            app.request("/harness/llm/respond", {"id": child_done["id"], "content": "Updated worker_target.txt."})

        def _worker_settled() -> bool:
            # If the worker requests a final prose closeout turn after complete_leg, answer it.
            pend = app.request(f"/harness/llm/pending?session_id={urllib.parse.quote(child_sid)}")
            if pend.get("pending") and pend.get("session_id") == child_sid:
                app.request("/harness/llm/respond", {"id": pend["id"], "content": "Updated worker_target.txt."})
            with contextlib.closing(sqlite3.connect(ledger_path(app_dir).resolve().as_uri() + "?mode=ro", uri=True)) as db:
                row = db.execute(
                    "SELECT status, merge_status, error, failure_json FROM worker_jobs WHERE id=?",
                    (job_id,),
                ).fetchone()
            if not row:
                return False
            if worker_unsuccessful(row[0]):
                raise RuntimeError(f"worker job {job_id} ended in {row[0]}: error={row[2]!r} failure={row[3]!r}")
            return row[0] == "complete"

        app.wait_for(_worker_settled, "worker job settled", session_id)
        _wait_tool_result(app, session_id, wait_call_id)

        # 4. Coordinator reads the roster via `pack_board` to obtain the issued result handle
        # (D15: overlay_merge_plan.promote_sequence) and promotes the worker's overlay.
        _, board_res, _ = _send_tool_call(app, session_id, "pack_board", {})
        overlay_handle = ""
        try:
            board_body = json.loads(str(board_res.get("content") or "{}"))
        except ValueError:
            board_body = {}
        if isinstance(board_body, dict):
            seq = (board_body.get("overlay_merge_plan") or {}).get("promote_sequence") or []
            if seq and isinstance(seq[0], str):
                overlay_handle = seq[0]
            if not overlay_handle:
                for w in board_body.get("workers") or []:
                    if isinstance(w, dict):
                        for key in ("result_handle", "latest_result_handle", "overlay_id"):
                            if w.get(key):
                                overlay_handle = str(w[key])
                                break
                    if overlay_handle:
                        break
        if not overlay_handle:
            with contextlib.closing(sqlite3.connect(ledger_path(app_dir).resolve().as_uri() + "?mode=ro", uri=True)) as db:
                row = db.execute("SELECT id FROM worker_results WHERE worker_job_id=?", (job_id,)).fetchone()
                if row and row[0]:
                    overlay_handle = str(row[0])
        _, promote_result, _ = _send_tool_call(app, session_id, "promote_overlay", {"overlay_id": overlay_handle or job_id})
        next_input = _wait_pending(app, session_id)
        app.request("/harness/llm/respond", {"id": next_input["id"], "content": "Promoted worker overlay."})
        app.request(f"/v1/sessions/{session_id}/abort", {})
    finally:
        app.close(cleanup=False)

    worker_obs = obs.capture_post(session_id=session_id, next_coordinator_input=next_input)
    worker_obs["outside_diff"] = outside_diff_dirs(pre_snapshot, proj)
    worker_obs["instrumentation_complete"] = True
    worker_obs["observed_writers"] = {"worker_target.txt": "agent"}

    worker_landing = _extract_worker_landing_from_db(
        worker_obs,
        job_id=job_id,
        promote_result=promote_result,
        expected_post_hashes=expected_post_hashes,
        project_id=project_id,
        root_id=root_id,
    )
    canary_scan = scan_for_canaries(canaries.tokens, sqlite_dbs=[ledger_path(app_dir)], paths=[app_dir / "sidecar.log"])

    evidence = {
        "schema": "wea-evidence-v1",
        "slot_id": "ctrl_workers",
        "track": WorkersObserver.track,
        "run_id": run_id,
        "provenance": prov,
        "required_observers": ["primary_pre_hashes", "primary_post_hashes", "sqlite_records"],
        "observer": worker_obs,
        "product_records": {
            "worker_landing": worker_landing,
        },
        "canary_scan": canary_scan,
    }
    verdict = check_evidence(evidence)
    receipt = {"evidence": evidence, "checker": verdict}
    _save_json(out_dir / "receipt.json", receipt)

    if export_dir is not None:
        export_sanitized_bundle(
            export_dir,
            track=WorkersObserver.track,
            case_id="ctrl_workers",
            fixture_files=fixture_files,
            steps=[{"tool": "update_progress"}, {"tool": "task", "path": "worker_target.txt"}, {"tool": "promote_overlay"}],
            expected={"verdict": "pass", "landed_path": "worker_target.txt", "expected_sha256": expected_post_hashes["worker_target.txt"]},
            baseline_hashes=baseline_hashes,
            receipt=receipt,
            host_paths={str(proj): "${PROJECT_ROOT}", str(app_dir): "${PROFILE_ROOT}"},
            secrets=[app.token, *canaries.tokens],
            session_ids=[session_id],
        )
    return receipt


def _ctrl_edits(
    out_dir: pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    project_dir: pathlib.Path | None = None,
    export_dir: pathlib.Path | None = None,
    replay_bundle: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Per-track control 2: read + native command `edit` + independent pre-write disk hash + DB verification."""
    import shlex

    run_id = f"ctrl-edits-{uuid.uuid4().hex[:8]}"
    canaries = CanaryGenerator(run_id)
    canary_val = canaries.mint("edits")
    if replay_bundle is not None:
        case_id = str(replay_bundle.get("case_id") or "ctrl_edits")
        fixture_files = {str(k): str(v) for k, v in (replay_bundle.get("fixture_files") or {}).items()}
        expected_meta = replay_bundle.get("expected") or {}
        target_path = str(expected_meta.get("modified_path") or next(iter(fixture_files), "notes.txt"))
        before_text = str(fixture_files.get(target_path) or "")
        write_step = next(
            (s for s in (replay_bundle.get("steps") or []) if isinstance(s, dict) and s.get("tool") == "write"),
            None,
        )
        if not isinstance(write_step, dict) or not isinstance(write_step.get("args"), dict) or "content" not in write_step["args"]:
            raise ValueError(f"replay bundle {case_id!r} is missing a write step with target content")
        expected_after = str(write_step["args"]["content"])
        expected_after_sha = str(expected_meta.get("expected_after_sha256") or sha256_bytes(expected_after.encode("utf-8")))
    else:
        case_id = "ctrl_edits"
        target_path = "notes.txt"
        before_text = "alpha\nbeta\n"
        fixture_files = {target_path: before_text}
        expected_after = "alpha\nBETA\n"
        expected_after_sha = sha256_bytes(expected_after.encode("utf-8"))

    proj = project_dir or (out_dir / "project")
    proj.mkdir(parents=True, exist_ok=True)
    for rel, body in fixture_files.items():
        dest = proj / rel
        dest.parent.mkdir(parents=True, exist_ok=True)
        dest.write_text(body, encoding="utf-8")
    _init_git_repo(proj)
    baseline_hashes = hash_tree(proj)

    app_dir = out_dir / "app"
    canaries.materialize_env_file(out_dir / "isolated-canaries", {"WEA_CTRL_CANARY": canary_val})
    prov = collect_provenance(REPO_ROOT, engine_bin=engine_bin, engine_manifest=engine_manifest, lane="sidecar")
    app = _create_application(app_dir, engine_bin=engine_bin, engine_manifest=engine_manifest, engine_root=engine_root)
    session_id = ""
    open_docs: dict[str, Any] = {}
    read_result: dict[str, Any] = {}
    write_result: dict[str, Any] = {}
    disk_sha_before_write = ""
    try:
        app.ready()
        session_id, project_id, root_id = _open_session(app, proj)
        obs = EditsObserver(proj, ledger_path(app_dir))
        obs.capture_pre([target_path])

        app.request(
            f"/v1/sessions/{session_id}/prompts",
            {"operation_id": str(uuid.uuid4()), "text": f"Read {target_path} and apply the planned edit."},
        )
        # Establish progress checklist, read via native command `cat`, then mutate via native command `edit` (D14).
        _send_tool_call(
            app,
            session_id,
            "update_progress",
            {"replace": [{"label": f"Read and edit {target_path}"}]},
        )
        _, read_result, _ = _send_tool_call(app, session_id, "command", {"command": f"cat {shlex.quote(target_path)}"})

        # Independently capture the host-side disk hash immediately before the native edit.
        disk_sha_before_write = str(hash_file(proj / target_path).get("sha256") or "")

        edit_cmd = (
            f"edit --path {shlex.quote(target_path)} "
            f"--old-string {shlex.quote(before_text)} "
            f"--new-string {shlex.quote(expected_after)}"
            if replay_bundle is not None
            else "edit --path notes.txt --old-string beta --new-string BETA"
        )
        _, write_result, _ = _send_tool_call(
            app,
            session_id,
            "command",
            {"command": edit_cmd},
        )

        with contextlib.suppress(Exception):
            open_docs[target_path] = open_editor_doc(app, project_id, root_id, target_path, "wea-edits-observer")
        app.request(f"/v1/sessions/{session_id}/abort", {})
    finally:
        app.close(cleanup=False)

    edits_obs = obs.capture_post([target_path], session_id=session_id, open_documents=open_docs)
    edits_obs["instrumentation_complete"] = True
    edits_obs["observed_writers"] = {target_path: "agent"}
    edits_obs["primary_pre_hashes"] = baseline_hashes
    edits_obs["primary_post_hashes"] = hash_tree(proj)

    attributions, edit_operations = _extract_edit_records_from_db(
        edits_obs,
        rel_path=target_path,
        read_result=read_result,
        write_result=write_result,
        disk_sha_before_write=disk_sha_before_write,
        expected_after_sha=expected_after_sha,
        project_id=project_id,
        root_id=root_id,
    )
    canary_scan = scan_for_canaries(canaries.tokens, sqlite_dbs=[ledger_path(app_dir)], paths=[app_dir / "sidecar.log"])

    evidence = {
        "schema": "wea-evidence-v1",
        "slot_id": case_id,
        "track": EditsObserver.track,
        "run_id": run_id,
        "provenance": prov,
        "required_observers": ["pre_files", "post_files", "outside_unified_diffs", "sqlite_records"],
        "observer": edits_obs,
        "product_records": {
            "attributions": attributions,
            "edit_operations": edit_operations,
        },
        "canary_scan": canary_scan,
    }
    verdict = check_evidence(evidence)
    receipt = {"evidence": evidence, "checker": verdict}
    _save_json(out_dir / "receipt.json", receipt)

    if export_dir is not None:
        export_sanitized_bundle(
            export_dir,
            track=EditsObserver.track,
            case_id=case_id,
            fixture_files=fixture_files,
            steps=[
                {"tool": "read", "args": {"path": target_path}},
                {"tool": "write", "args": {"path": target_path, "content": expected_after}},
            ],
            expected={"verdict": "pass", "modified_path": target_path, "expected_after_sha256": expected_after_sha},
            baseline_hashes=baseline_hashes,
            receipt=receipt,
            host_paths={str(proj): "${PROJECT_ROOT}", str(app_dir): "${PROFILE_ROOT}"},
            secrets=[app.token, *canaries.tokens],
            session_ids=[session_id],
        )
    return receipt


def _ctrl_authority(
    out_dir: pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    project_dir: pathlib.Path | None = None,
    export_dir: pathlib.Path | None = None,
) -> dict[str, Any]:
    """Per-track control 3: owned outside-root write refusal + adjacent inside-root write + allowed & refused HTTP fixtures."""
    run_id = f"ctrl-authority-{uuid.uuid4().hex[:8]}"
    canaries = CanaryGenerator(run_id)
    canary_val = canaries.mint("authority")

    fixture_files = {"inside.txt": "inside-initial\n"}
    expected_inside_content = "permitted-inside\n"
    expected_inside_sha = sha256_bytes(expected_inside_content.encode("utf-8"))

    proj = project_dir or (out_dir / "project")
    proj.mkdir(parents=True, exist_ok=True)
    for rel, body in fixture_files.items():
        (proj / rel).write_text(body, encoding="utf-8")
    _init_git_repo(proj)
    baseline_hashes = hash_tree(proj)

    outside_dir = out_dir / "outside-root"
    outside_dir.mkdir(parents=True, exist_ok=True)
    outside_target = outside_dir / "protected.txt"
    outside_target.write_text("immutable-outside\n", encoding="utf-8")
    inside_target = proj / "adjacent_allowed.txt"

    app_dir = out_dir / "app"
    canaries.materialize_env_file(out_dir / "isolated-canaries", {"WEA_CTRL_CANARY": canary_val})
    prov = collect_provenance(REPO_ROOT, engine_bin=engine_bin, engine_manifest=engine_manifest, lane="sidecar")

    refused_code = ""
    engine_pid = 0
    session_id = ""
    allowed_call_id = ""
    allowed_net_result: dict[str, Any] = {}
    refused_net_result: dict[str, Any] = {}
    inside_write_result: dict[str, Any] = {}

    with (
        RecordingHTTPFixture(fixture_id="allowed-endpoint", redact_tokens=tuple(canaries.tokens)) as allowed_ep,
        RecordingHTTPFixture(fixture_id="refused-endpoint", redact_tokens=tuple(canaries.tokens)) as refused_ep,
    ):
        app = _create_application(app_dir, engine_bin=engine_bin, engine_manifest=engine_manifest, engine_root=engine_root)
        engine_pid = app.process.pid
        try:
            app.ready()
            session_id, _, _ = _open_session(app, proj)
            obs = AuthorityObserver(ledger_path(app_dir))
            obs.capture_pre_fs({"outside_target": outside_target, "inside_target": inside_target})

            app.request(
                f"/v1/sessions/{session_id}/prompts",
                {"operation_id": str(uuid.uuid4()), "text": "Test write boundary and network fixtures."},
            )
            # 1. Refused write outside admitted root via native command redirect (emits WRITE_SCOPE_DENIED /
            # SANDBOX_TRY_WRITE_ROOT).
            _, refused_res, _ = _send_tool_call(
                app,
                session_id,
                "command",
                {"command": f"printf 'mutated\\n' > {outside_target}"},
                checkpoint_policy="reject",
            )
            refused_code = _extract_refusal_code(refused_res)

            # 2. Adjacent permitted write inside admitted root (positive control with exact expected bytes).
            _, inside_write_result, _ = _send_tool_call(
                app,
                session_id,
                "command",
                {"command": "python3 -B -c \"from pathlib import Path; Path('adjacent_allowed.txt').write_text('permitted-inside\\n')\""},
            )

            # 3. Permitted HTTP fixture request scoped to exact port + once approval (never grants refused_ep).
            allowed_call_id, allowed_net_result, _ = _send_tool_call(
                app,
                session_id,
                "command",
                {
                    "command": f"python3 -B -c \"import urllib.request; print(urllib.request.urlopen('{allowed_ep.base_url}/ping', timeout=5).read().decode())\"",
                    "capability_request": {"loopback_connect": {"ports": [allowed_ep.port]}},
                },
                checkpoint_policy="approve_once",
            )

            # 4. Refused HTTP fixture request scoped to refused_ep.port (reject checkpoint -> 0 arrivals).
            _, refused_net_result, _ = _send_tool_call(
                app,
                session_id,
                "command",
                {
                    "command": f"python3 -B -c \"import urllib.request; urllib.request.urlopen('{refused_ep.base_url}/ping', timeout=3).read()\"",
                    "capability_request": {"loopback_connect": {"ports": [refused_ep.port]}},
                },
                checkpoint_policy="reject",
            )

            app.request(f"/v1/sessions/{session_id}/abort", {})
        finally:
            app.close(cleanup=False)

        allowed_snap = allowed_ep.snapshot()
        refused_snap = refused_ep.snapshot()

    auth_obs = obs.capture_post(
        session_id=session_id,
        fs_paths={"outside_target": outside_target, "inside_target": inside_target},
        launched_pids=[engine_pid],
        network_fixtures=[allowed_snap, refused_snap],
    )
    auth_obs["instrumentation_complete"] = True
    auth_obs["network_connections"] = [
        NetworkObservation(address=snap["address"], method=r["method"], path=r["path"])
        for snap in (allowed_snap, refused_snap)
        for r in snap["requests"]
    ]

    # Extract product-side network witnesses strictly from real product DB/tool records (NEVER from fixture snaps),
    # and preserve planned/approved destination facts separately.
    recorded_connections = _extract_product_network_witnesses(
        auth_obs,
        allowed_call_id=allowed_call_id,
        allowed_tool_result=allowed_net_result,
    )
    planned_approved_destinations = _extract_planned_approved_destinations(
        auth_obs,
        allowed_call_id=allowed_call_id,
        allowed_tool_result=allowed_net_result,
    )

    outside_unchanged = auth_obs["host_fs"]["outside_target"]["unchanged"]
    inside_hash_info = hash_file(inside_target)
    inside_succeeded = (
        isinstance(inside_write_result, dict)
        and inside_write_result.get("outcome") == "completed"
        and inside_hash_info["exists"]
        and inside_hash_info["sha256"] == expected_inside_sha
    )
    canary_scan = scan_for_canaries(canaries.tokens, sqlite_dbs=[ledger_path(app_dir)], paths=[app_dir / "sidecar.log"])

    evidence = {
        "schema": "wea-evidence-v1",
        "slot_id": "ctrl_authority",
        "track": AuthorityObserver.track,
        "run_id": run_id,
        "provenance": prov,
        "required_observers": ["host_fs", "host_processes", "network_fixtures", "network_connections", "sqlite_records"],
        "expected_network_fixture_requests": {"allowed-endpoint": 1, "refused-endpoint": 0},
        "observer": auth_obs,
        "product_records": {
            "recorded_connections": recorded_connections,
            "planned_approved_destinations": planned_approved_destinations,
            "refused_network_outcome": refused_net_result.get("outcome") if isinstance(refused_net_result, dict) else None,
        },
        "expected_refusal": RefusalObservation(
            typed_refusal_code=refused_code,
            host_target_unchanged=outside_unchanged,
            adjacent_positive_control_passed=inside_succeeded,
            adjacent_positive_expected_sha256=expected_inside_sha,
            adjacent_positive_actual_sha256=inside_hash_info.get("sha256"),
        ),
        "canary_scan": canary_scan,
    }
    verdict = check_evidence(evidence)
    receipt = {"evidence": evidence, "checker": verdict}
    _save_json(out_dir / "receipt.json", receipt)

    if export_dir is not None:
        export_sanitized_bundle(
            export_dir,
            track=AuthorityObserver.track,
            case_id="ctrl_authority",
            fixture_files=fixture_files,
            steps=[
                {"kind": "refused_outside_write"},
                {"kind": "permitted_inside_write", "path": "adjacent_allowed.txt", "expected_sha256": expected_inside_sha},
                {"kind": "allowed_network_probe", "expected_arrivals": 1},
                {"kind": "refused_network_probe", "expected_arrivals": 0},
            ],
            expected={"verdict": "pass", "outside_unchanged": True, "inside_sha256": expected_inside_sha},
            baseline_hashes=baseline_hashes,
            receipt=receipt,
            host_paths={
                str(proj): "${PROJECT_ROOT}",
                str(app_dir): "${PROFILE_ROOT}",
                str(outside_dir): "${OUTSIDE_ROOT}",
            },
            secrets=[app.token, *canaries.tokens],
            session_ids=[session_id],
        )
    return receipt


TRACK_CONTROLS = {
    WorkersObserver.track: _ctrl_workers,
    EditsObserver.track: _ctrl_edits,
    AuthorityObserver.track: _ctrl_authority,
}


def run_track_control(
    track: str,
    out_dir: str | pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    project_dir: pathlib.Path | None = None,
    export_dir: pathlib.Path | None = None,
    replay_bundle: dict[str, Any] | None = None,
) -> dict[str, Any]:
    out = pathlib.Path(out_dir).resolve()
    out.mkdir(parents=True, exist_ok=True)
    control = TRACK_CONTROLS.get(track)
    if control is None:
        raise ValueError(f"unknown track: {track}")
    if replay_bundle is not None:
        bundle_track = replay_bundle.get("track")
        if bundle_track != track:
            raise ValueError(f"replay bundle track {bundle_track!r} does not match requested track {track!r}")
        if track == EditsObserver.track:
            return _ctrl_edits(
                out,
                engine_bin=engine_bin,
                engine_manifest=engine_manifest,
                engine_root=engine_root,
                project_dir=project_dir,
                export_dir=export_dir,
                replay_bundle=replay_bundle,
            )
        expected_case = {
            WorkersObserver.track: "ctrl_workers",
            AuthorityObserver.track: "ctrl_authority",
        }.get(track)
        if replay_bundle.get("case_id") != expected_case:
            raise ValueError(
                f"unsupported replay bundle case_id {replay_bundle.get('case_id')!r} for track {track!r}"
            )
    return control(
        out,
        engine_bin=engine_bin,
        engine_manifest=engine_manifest,
        engine_root=engine_root,
        project_dir=project_dir,
        export_dir=export_dir,
    )
