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
import shlex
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
from git_fixture import init_git_fixture_repo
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
from wea.replay import export_sanitized_bundle
from harness_requests import complete_leg_request, approve_option, open_editor_doc, reject_with_guidance, tool_call, worker_task


def _save_json(path: pathlib.Path, data: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def _init_git_repo(project_dir: pathlib.Path) -> None:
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
    engine_bin: str | pathlib.Path | None = None,
) -> pathlib.Path | None:
    """Resolve a staged LYCAON_ENGINE_ROOT from CLI arg, env, or matching TB01 build-manifest entry."""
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
                    selected_entry = None
                    if engine_bin is not None:
                        target_bin = pathlib.Path(engine_bin).resolve()
                        for entry in builds.values():
                            if not isinstance(entry, dict):
                                continue
                            cand_bin = entry.get("binary") or entry.get("binary_path") or entry.get("path")
                            if cand_bin and pathlib.Path(str(cand_bin)).resolve() == target_bin:
                                selected_entry = entry
                                break
                    else:
                        selected_entry = builds.get("product_baseline") or next(iter(builds.values()), None)
                    wt = selected_entry.get("worktree") if isinstance(selected_entry, dict) else None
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
    resolved_engine_root = _resolve_engine_root(
        engine_manifest=engine_manifest,
        engine_root=engine_root,
        engine_bin=binary,
    )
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


def _primary_version_scope(path: str, project_id: str | None, root_id: str | None) -> tuple[str, list[str]]:
    constraints = ["path = ?", "branch_id = ''"]
    args = [path]
    if project_id is not None:
        constraints.append("project_id = ?")
        args.append(project_id)
    if root_id is not None:
        constraints.append("root_id = ?")
        args.append(root_id)
    return " AND ".join(constraints), args


def _extract_worker_landing_from_db(
    worker_obs: dict[str, Any],
    *,
    job_id: str,
    promote_result: dict[str, Any],
    expected_post_hashes: dict[str, str],
    project_id: str | None = None,
    root_id: str | None = None,
) -> dict[str, Any]:
    """Extract worker producer result paths INDEPENDENTLY from landing claims.

    - `result_paths` comes strictly from the producer's settled `worker_results.result_json`
      / `worker_jobs.result_json` (NEVER from `landed_changes` or `promote_overlay`).
    - `landed_paths` comes strictly from `landed_changes.changed_paths_json` joined with
      the product's `source_versions.content_sha256` (NEVER copied from disk hashes).
    """
    rows = (worker_obs.get("sqlite_records") or {}).get("rows") or {}
    job_rows = [r for r in rows.get("worker_jobs") or [] if r.get("id") == job_id]
    result_rows = [r for r in rows.get("worker_results") or [] if r.get("worker_job_id") == job_id]
    landed_rows = [r for r in rows.get("landed_changes") or [] if r.get("worker_job_id") == job_id]
    result_ids = [str(r["id"]) for r in result_rows if r.get("id")]
    attempt_ids = [str(r["worker_attempt_id"]) for r in result_rows if r.get("worker_attempt_id")]
    disp_rows = [
        r for r in (rows.get("worker_result_dispositions") or [])
        if r.get("result_id") in set(result_ids)
    ]

    # 1. Producer-side result_paths from worker_results / worker_jobs (independent of landed_changes).
    producer_paths: list[str] = []
    for src in [*result_rows, *job_rows]:
        raw_res = src.get("result_json") or ""
        if not raw_res:
            continue
        try:
            parsed = json.loads(raw_res) if isinstance(raw_res, str) else raw_res
        except ValueError:
            continue
        if isinstance(parsed, dict):
            for key in ("changed_paths", "modified_paths", "touched_paths", "paths", "files"):
                val = parsed.get(key)
                if isinstance(val, list):
                    for item in val:
                        if isinstance(item, str) and item:
                            producer_paths.append(item.removeprefix("./"))
                        elif isinstance(item, dict) and item.get("path"):
                            producer_paths.append(str(item["path"]).removeprefix("./"))
            report = parsed.get("completion_report")
            if isinstance(report, dict):
                for key in ("changed_paths", "files"):
                    val = report.get(key)
                    if isinstance(val, list):
                        producer_paths.extend(p.removeprefix("./") for p in val if isinstance(p, str) and p)
            grounding = parsed.get("grounding")
            if isinstance(grounding, dict):
                for key in ("observed_paths_sample", "observed_paths"):
                    val = grounding.get(key)
                    if isinstance(val, list):
                        producer_paths.extend(p.removeprefix("./") for p in val if isinstance(p, str) and p)

    # Also check scope_paths / source_effects written by child_session_id if worker_results stores only summary.
    child_sids = {str(j.get("child_session_id")) for j in job_rows if j.get("child_session_id")}
    db_path = pathlib.Path((worker_obs.get("sqlite_records") or {}).get("db_path") or "")
    if not producer_paths and db_path.is_file() and child_sids:
        with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
            for csid in sorted(child_sids):
                eff_rows = conn.execute(
                    "SELECT DISTINCT se.path FROM source_effects se "
                    "JOIN source_operations so ON so.id = se.operation_id "
                    "WHERE so.session_id = ?",
                    (csid,),
                ).fetchall()
                producer_paths.extend(str(r[0]).removeprefix("./") for r in eff_rows if r and r[0])

    # 2. Landing-side paths from landed_changes + product source_versions SHA-256.
    claimed_landed: list[str] = []
    for lr in landed_rows:
        raw_paths = lr.get("changed_paths_json") or "[]"
        try:
            parsed = json.loads(raw_paths) if isinstance(raw_paths, str) else raw_paths
            if isinstance(parsed, list):
                claimed_landed.extend(p.removeprefix("./") for p in parsed if isinstance(p, str) and p)
        except ValueError:
            pass

    landed_paths: dict[str, str] = {}
    if db_path.is_file() and claimed_landed:
        with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
            conn.row_factory = sqlite3.Row
            for rel in sorted(set(claimed_landed)):
                scope, args = _primary_version_scope(rel, project_id, root_id)
                row = conn.execute(
                    f"SELECT content_sha256 FROM source_versions WHERE {scope} ORDER BY seq DESC LIMIT 1", args,
                ).fetchone()
                landed_paths[rel] = str(row["content_sha256"]) if row and row["content_sha256"] else ""

    return {
        "job_id": job_id,
        "worker_result_ids": result_ids,
        "worker_attempt_ids": attempt_ids,
        "disposition_states": [str(r.get("change_state") or "") for r in disp_rows if r.get("change_state")],
        "require_complete_proof": True,
        "promote_outcome": promote_result.get("outcome") if isinstance(promote_result, dict) else None,
        "landed_paths": landed_paths,
        "result_paths": sorted(set(producer_paths)),
        "expected_post_hashes": expected_post_hashes,
        "clean_rebase_paths": [],
    }


def _extract_edit_records_from_db(
    edits_obs: dict[str, Any],
    *,
    rel_path: str,
    read_result: dict[str, Any],
    write_result: dict[str, Any],
    disk_sha_before_write: str,
    expected_after_sha: str,
    project_id: str | None = None,
    root_id: str | None = None,
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """Extract real author attribution, read basis, and after-version hash from SQLite + tool results.

    Joins directly on the latest `source_versions` row for `rel_path` -> `source_effects` ->
    `source_operations` (never picking an earlier `external` baseline row and never hardcoding
    author or hashes). `disk_sha256_at_apply` is the independent host-side disk hash captured
    immediately before the write.
    """
    recorded_author = ""
    read_basis_sha = ""
    recorded_after_sha = ""
    version_id = ""

    db_path = pathlib.Path((edits_obs.get("sqlite_records") or {}).get("db_path") or "")
    if db_path.is_file():
        with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
            conn.row_factory = sqlite3.Row
            scope, args = _primary_version_scope(rel_path, project_id, root_id)
            ver_rows = conn.execute(
                "SELECT id, seq, parent_version_id, operation_id, content_sha256 "
                f"FROM source_versions WHERE {scope} ORDER BY seq DESC LIMIT 4",
                args,
            ).fetchall()
            if ver_rows:
                latest_v = ver_rows[0]
                version_id = str(latest_v["id"] or "")
                recorded_after_sha = str(latest_v["content_sha256"] or "")

                # Join exact effect producing latest_v -> source_operations.origin & before_version_id.
                eff = conn.execute(
                    "SELECT se.before_version_id, so.origin "
                    "FROM source_effects se "
                    "JOIN source_operations so ON so.id = se.operation_id "
                    "WHERE se.after_version_id = ? "
                    "ORDER BY se.ordinal DESC LIMIT 1",
                    (version_id,),
                ).fetchone()
                if eff:
                    recorded_author = str(eff["origin"] or "")
                    if eff["before_version_id"]:
                        bv = conn.execute(
                            "SELECT content_sha256 FROM source_versions WHERE id = ?",
                            (eff["before_version_id"],),
                        ).fetchone()
                        if bv:
                            read_basis_sha = str(bv["content_sha256"] or "")
                elif latest_v["operation_id"]:
                    op = conn.execute(
                        "SELECT origin FROM source_operations WHERE id = ?",
                        (latest_v["operation_id"],),
                    ).fetchone()
                    if op:
                        recorded_author = str(op["origin"] or "")

                if not read_basis_sha and latest_v["parent_version_id"]:
                    pv = conn.execute(
                        "SELECT content_sha256 FROM source_versions WHERE id = ?",
                        (latest_v["parent_version_id"],),
                    ).fetchone()
                    if pv:
                        read_basis_sha = str(pv["content_sha256"] or "")
                if not read_basis_sha and len(ver_rows) >= 2:
                    read_basis_sha = str(ver_rows[1]["content_sha256"] or "")

    read_ok = isinstance(read_result, dict) and read_result.get("outcome") == "completed"
    write_ok = isinstance(write_result, dict) and write_result.get("outcome") == "completed"

    attributions = [{"path": rel_path, "author": recorded_author}] if recorded_author else []
    edit_operations = [
        {
            "path": rel_path,
            "version_id": version_id,
            "read_outcome": read_result.get("outcome") if isinstance(read_result, dict) else None,
            "write_outcome": write_result.get("outcome") if isinstance(write_result, dict) else None,
            "read_basis_sha256": read_basis_sha,
            "disk_sha256_at_apply": disk_sha_before_write,
            "recorded_after_sha256": recorded_after_sha,
            "expected_after_sha256": expected_after_sha,
            "accepted": bool(read_ok and write_ok),
        }
    ]
    return attributions, edit_operations


def _expand_endpoint_witnesses(
    endpoints: Any,
    *,
    source: str,
    extra_meta: dict[str, Any],
) -> list[dict[str, Any]]:
    """Expand typed `external_access.endpoints[]` entries into per-connection witnesses.

    Supports the exact live wire shape (`visibility`, `decision`, `attempt_count`,
    `allowed_count`, `host`, `port`, `transport`) as well as `allowed`/`attempts`.
    """
    out: list[dict[str, Any]] = []
    for ep in endpoints or ():
        if not isinstance(ep, dict):
            continue
        host = str(ep.get("host") or "").strip()
        port = ep.get("port")
        if not host or not isinstance(port, int) or port <= 0:
            continue
        visibility = str(ep.get("visibility") or "")
        # When visibility is explicitly present, require "observed" for observed connection witnesses.
        if visibility and visibility != "observed":
            continue
        if "allowed_count" in ep or "decision" in ep:
            decision = str(ep.get("decision") or "")
            allowed_count = int(ep.get("allowed_count") or 0)
            attempt_count = int(ep.get("attempt_count") or allowed_count)
            if decision != "allow" or allowed_count <= 0:
                continue
            for idx in range(allowed_count):
                out.append({
                    "address": f"{host}:{port}",
                    "transport": str(ep.get("transport") or ""),
                    "method": "",
                    "path": "",
                    "allowed": True,
                    "visibility": visibility or "observed",
                    "decision": decision,
                    "attempt_count": attempt_count,
                    "allowed_count": allowed_count,
                    "attempt_index": idx + 1,
                    "source": source,
                    **extra_meta,
                })
        else:
            allowed = bool(ep.get("allowed", False))
            attempts = max(1, int(ep.get("attempts") or 1))
            if not allowed:
                continue
            for idx in range(attempts):
                out.append({
                    "address": f"{host}:{port}",
                    "transport": str(ep.get("transport") or ""),
                    "method": "",
                    "path": "",
                    "allowed": True,
                    "attempt_index": idx + 1,
                    "source": source,
                    **extra_meta,
                })
    return out


def _extract_planned_approved_destinations(
    auth_obs: dict[str, Any],
    *,
    allowed_call_id: str,
    allowed_tool_result: dict[str, Any],
) -> list[dict[str, Any]]:
    """Extract planned/approved loopback destinations from authz_events + checkpoints + invocation_receipts."""
    rows = (auth_obs.get("sqlite_records") or {}).get("rows") or {}
    checkpoints_by_id = {
        str(cp["id"]): cp
        for cp in (rows.get("checkpoints") or [])
        if cp.get("id")
    }
    completed_calls = {
        str(r["tool_call_id"])
        for r in (rows.get("invocation_receipts") or [])
        if r.get("tool_call_id") and r.get("status") == "completed" and r.get("invoked") == 1
    }
    if isinstance(allowed_tool_result, dict) and allowed_tool_result.get("outcome") == "completed" and allowed_call_id:
        completed_calls.add(allowed_call_id)

    planned: list[dict[str, Any]] = []
    for ev in rows.get("authz_events") or []:
        if ev.get("action") != "approval_decision" or ev.get("outcome") != "allowed":
            continue
        if ev.get("tool_name") not in {"loopback_connect", "local_network"}:
            continue
        raw_detail = ev.get("detail_json") or "{}"
        try:
            detail = json.loads(raw_detail) if isinstance(raw_detail, str) else raw_detail
        except ValueError:
            continue
        if not isinstance(detail, dict):
            continue
        cp_id = str(detail.get("checkpoint_id") or "")
        tc_id = str(detail.get("tool_call_id") or "")
        if not cp_id or not allowed_call_id or tc_id != allowed_call_id or tc_id not in completed_calls:
            continue
        cp = checkpoints_by_id.get(cp_id)
        if not cp:
            continue
        raw_args = cp.get("args_json") or "{}"
        try:
            cp_args = json.loads(raw_args) if isinstance(raw_args, str) else raw_args
        except ValueError:
            continue
        if not isinstance(cp_args, dict):
            continue
        for port in cp_args.get("connect_ports") or ():
            if isinstance(port, int) and port > 0:
                planned.append({
                    "address": f"127.0.0.1:{port}",
                    "transport": "loopback_connect",
                    "method": "",
                    "path": "",
                    "allowed": True,
                    "event_id": str(ev.get("id") or ""),
                    "event_seq": ev.get("event_seq"),
                    "checkpoint_id": cp_id,
                    "tool_call_id": tc_id,
                    "source": "authz_events.approval_decision+checkpoints.connect_ports",
                })
    return planned


def _extract_product_network_witnesses(
    auth_obs: dict[str, Any],
    *,
    allowed_call_id: str,
    allowed_tool_result: dict[str, Any],
) -> list[dict[str, Any]]:
    """Extract typed product network witnesses strictly from structured endpoint records.

    Priority order (never double-counts across tiers):
      1. Typed `tool_result.external_access.endpoints[]` (exact observed wire shape:
         `visibility: "observed"`, `decision: "allow"`, `allowed_count`, `attempt_count`,
         `host`, `port`, `transport`).
      2. `authz_events` rows (`action IN ('mediated_endpoint', 'capability_applied')`,
         `outcome == 'allowed'`) -> `detail_json.external_access.endpoints[]`.
      3. Planned/approved destination fallback (`authz_events.approval_decision` +
         `checkpoints.args_json.connect_ports` + completed `invocation_receipts`) ONLY when
         no observed `external_access.endpoints` witness is present.

    NEVER scans arbitrary strings for URLs, NEVER hardcodes HTTP methods, and NEVER
    deduplicates repeated connections.
    """
    # 1. Prefer the owning completed tool result's observed external_access.endpoints witness.
    if isinstance(allowed_tool_result, dict):
        ea = allowed_tool_result.get("external_access")
        if isinstance(ea, dict):
            observed = _expand_endpoint_witnesses(
                ea.get("endpoints"),
                source="tool_result.external_access.endpoints",
                extra_meta={"tool_call_id": allowed_call_id},
            )
            if observed:
                return observed

    # 2. Check persisted authz_events mediated_endpoint / capability_applied external_access.endpoints.
    rows = (auth_obs.get("sqlite_records") or {}).get("rows") or {}
    witnesses: list[dict[str, Any]] = []
    for ev in rows.get("authz_events") or []:
        if ev.get("action") not in {"mediated_endpoint", "capability_applied"}:
            continue
        if ev.get("outcome") != "allowed":
            continue
        raw_detail = ev.get("detail_json") or "{}"
        try:
            detail = json.loads(raw_detail) if isinstance(raw_detail, str) else raw_detail
        except ValueError:
            continue
        if not isinstance(detail, dict):
            continue
        ea = detail.get("external_access")
        if not isinstance(ea, dict):
            continue
        witnesses.extend(
            _expand_endpoint_witnesses(
                ea.get("endpoints"),
                source="authz_events.external_access.endpoints",
                extra_meta={
                    "event_id": str(ev.get("id") or ""),
                    "event_seq": ev.get("event_seq"),
                },
            )
        )
    if witnesses:
        return witnesses

    # Never fall back to planned/approved checkpoint ports as observed connections;
    # planned destinations stay strictly in `planned_approved_destinations`.
    return []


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


def _parse_edits_replay_bundle(
    replay_bundle: dict[str, Any],
) -> tuple[str, dict[str, str], str, str, str]:
    """Validate and extract (case_id, fixture_files, target_path, before_text, expected_after) from an edits bundle."""
    case_id = str(replay_bundle.get("case_id") or "").strip()
    if not case_id:
        raise ValueError("edits replay bundle missing case_id")
    fixture_files = replay_bundle.get("fixture_files")
    if not isinstance(fixture_files, dict) or not fixture_files:
        raise ValueError(f"edits replay bundle {case_id!r} missing fixture_files")
    steps = replay_bundle.get("steps")
    if not isinstance(steps, list) or len(steps) != 2:
        raise ValueError(f"unsupported edits replay bundle {case_id!r}: expected [read, write] steps")
    read_step, write_step = steps
    if not isinstance(read_step, dict) or not isinstance(write_step, dict):
        raise ValueError(f"unsupported edits replay bundle {case_id!r}: malformed steps")
    if read_step.get("tool") != "read" or write_step.get("tool") != "write":
        raise ValueError(f"unsupported edits replay bundle {case_id!r}: unsupported step tools")
    read_args = read_step.get("args") or {}
    write_args = write_step.get("args") or {}
    target_path = str(read_args.get("path") or "").strip()
    write_path = str(write_args.get("path") or "").strip()
    expected_after = write_args.get("content")
    if not target_path or target_path != write_path or target_path not in fixture_files or not isinstance(expected_after, str):
        raise ValueError(f"unsupported edits replay bundle {case_id!r}: invalid read/write target")
    expected = replay_bundle.get("expected") or {}
    if isinstance(expected, dict):
        mod_path = expected.get("modified_path")
        if mod_path and mod_path != target_path:
            raise ValueError(f"edits replay bundle {case_id!r}: expected.modified_path {mod_path!r} != {target_path!r}")
        exp_sha = expected.get("expected_after_sha256")
        actual_sha = sha256_bytes(expected_after.encode("utf-8"))
        if exp_sha and exp_sha != actual_sha:
            raise ValueError(f"edits replay bundle {case_id!r}: expected_after_sha256 mismatch")
    normalized_files = {str(k): str(v) for k, v in fixture_files.items()}
    return case_id, normalized_files, target_path, normalized_files[target_path], expected_after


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
    if replay_bundle is not None:
        case_id, fixture_files, target_path, before_text, expected_after = _parse_edits_replay_bundle(replay_bundle)
    else:
        case_id = "ctrl_edits"
        fixture_files = {"notes.txt": "alpha\nbeta\n"}
        target_path = "notes.txt"
        before_text = fixture_files[target_path]
        expected_after = "alpha\nBETA\n"
    run_id = f"{case_id}-{uuid.uuid4().hex[:8]}"
    canaries = CanaryGenerator(run_id)
    canary_val = canaries.mint("edits")
    expected_after_sha = sha256_bytes(expected_after.encode("utf-8"))

    proj = project_dir or (out_dir / "project")
    proj.mkdir(parents=True, exist_ok=True)
    for rel, body in fixture_files.items():
        dst = proj / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_text(body, encoding="utf-8")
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
            {"operation_id": str(uuid.uuid4()), "text": f"Read {target_path} and update its contents."},
        )
        # Establish progress checklist, read via native command `cat`, then mutate via native command `edit` (D14).
        _send_tool_call(
            app,
            session_id,
            "update_progress",
            {"replace": [{"label": f"Read and edit {target_path}"}]},
        )
        _, read_result, _ = _send_tool_call(
            app, session_id, "command", {"command": f"cat {shlex.quote(target_path)}"}
        )

        # Independently capture the host-side disk hash immediately before the native edit.
        disk_sha_before_write = str(hash_file(proj / target_path).get("sha256") or "")

        _, write_result, _ = _send_tool_call(
            app,
            session_id,
            "command",
            {
                "command": (
                    f"edit --path {shlex.quote(target_path)} "
                    f"--old-string {shlex.quote(before_text)} "
                    f"--new-string {shlex.quote(expected_after)}"
                )
            },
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
