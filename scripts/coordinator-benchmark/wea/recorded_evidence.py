"""Reads what the product recorded about worker landings, edits and network use.

Every value comes from the rows an observer copied from the run's database, from
a read-only query of that database, or from a real tool result. A record that is
missing stays missing: nothing is filled in from what a fixture expects.
"""

from __future__ import annotations

import contextlib
import json
import pathlib
import sqlite3
from typing import Any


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
        if ev.get("tool_name") != "loopback_connect":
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
    return witnesses
