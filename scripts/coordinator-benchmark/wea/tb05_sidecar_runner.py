"""Headless matching-lane sidecar batch runner for all TB05 slots (E01, E02, E03, E08, E10).

Drives the real pinned `lycaon-dev` binary using TB02's `wea.runner`, `wea.observers`,
`wea.provenance`, `wea.canary`, and `wea.checker`:
  - Reuses a single warmed `lycaon-dev` sidecar across the non-restart slots
    (isolated project root + isolated session per slot) so the entire batch runs quickly.
  - Runs the 1 E10 real-restart slot in its own isolated profile with a real stop + restart.
  - Emits ONE structured JSON receipt per scheduled variant under `<out>/receipts/<slot_id>.json`
    plus `<out>/summary.json`.
"""

from __future__ import annotations

import argparse
import contextlib
import json
import os
import pathlib
import sqlite3
import sys
import time
import urllib.error
import uuid
from typing import Any, Sequence

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

import plan_rows
from capture_storage import ledger_path
from command_results import parse_content_json
from wea.canary import CanaryGenerator, scan_for_canaries
from wea.checker import record_family_verdict
from wea.observers import EditsObserver, hash_file, hash_tree, sha256_bytes
from wea.provenance import REPO_ROOT, collect_provenance
from wea.recorded_evidence import _extract_edit_records_from_db
from wea.runner import (
    _create_application,
    _extract_refusal_code,
    _init_git_repo,
    _open_session,
    _save_json,
    _send_tool_call,
    _wait_pending,
    _wait_tool_result,
)
from wea.tb05_edits import (
    D14_EDIT_ROUTES,
    D17_MUTATION_BOUND_BYTES,
    D17_READ_BOUND_BYTES,
    D17_REFUSAL_SIZE_BYTES,
    EditRoute,
    build_read_call,
    build_route_write_call,
    build_tb05_slot_catalog,
    edit_verdict,
    evaluate_e01_slot,
    evaluate_e02_slot,
    evaluate_e03_slot,
    evaluate_e08_slot,
    evaluate_e10_slot,
    read_open_document_sha256_ro,
    run_e10_sidecar_restart_slot,
    whole_file_write,
)
from harness_requests import editor_replace_request, open_editor_doc, tool_call

ROUTE_BY_ID: dict[str, EditRoute] = {r.route_id: r for r in D14_EDIT_ROUTES}
ALL_FAMILIES = tuple(build_tb05_slot_catalog())


def _fixture_for_route(route: EditRoute) -> tuple[str, bytes, bytes, bytes, str]:
    """Return `(filename, initial_bytes, expected_after_bytes, outside_segment_bytes, patch_body)`.

    The fixtures have 60+ lines so that `partial_window` (`head -n 5`) covers only a small
    prefix and never sees the target line.
    """
    if route.route_id == "shell_yq":
        pad = "".join(f'  "pad_{i:02d}": "v{i:02d}",\n' for i in range(1, 56))
        initial = ('{\n  "keep": "unchanged",\n' + pad + '  "value": "beta"\n}\n').encode("utf-8")
        after = ('{\n  "keep": "unchanged",\n' + pad + '  "value": "BETA"\n}\n').encode("utf-8")
        return route.target_file, initial, after, b'  "keep": "unchanged",', ""
    prefix_lines = ["alpha\n"] + [f"pad_line_{i:02d}\n" for i in range(2, 60)]
    suffix_lines = [f"tail_line_{i:02d}\n" for i in range(61, 82)]
    initial = ("".join(prefix_lines) + "beta\n" + "".join(suffix_lines)).encode("utf-8")
    after = ("".join(prefix_lines) + "BETA\n" + "".join(suffix_lines)).encode("utf-8")
    target_line = len(prefix_lines) + 1  # line 60
    patch_body = (
        f"--- a/{route.target_file}\n"
        f"+++ b/{route.target_file}\n"
        f"@@ -{target_line - 1},3 +{target_line - 1},3 @@\n"
        f" pad_line_59\n"
        f"-beta\n"
        f"+BETA\n"
        f" tail_line_61\n"
    )
    return route.target_file, initial, after, b"alpha\n", patch_body


def _send_batch_tool_calls(
    app: Any,
    session_id: str,
    calls: list[tuple[str, dict[str, Any]]],
    *,
    checkpoint_policy: str | None = "approve_chat",
) -> list[tuple[str, dict[str, Any]]]:
    """Send multiple tool calls in ONE model response (tests frozen read-basis batching)."""
    req = _wait_pending(app, session_id)
    offered = set(req.get("tools") or ())
    for name, _ in calls:
        if name not in offered and "request_tools" in offered:
            load_id = str(uuid.uuid4())
            app.request(
                "/harness/llm/respond",
                {"id": req["id"], "tool_calls": [tool_call(load_id, "request_tools", {"need": name})]},
            )
            _wait_tool_result(app, session_id, load_id)
            req = _wait_pending(app, session_id)
            offered = set(req.get("tools") or ())
    payload_calls: list[dict[str, Any]] = []
    call_ids: list[str] = []
    for name, args in calls:
        cid = str(uuid.uuid4())
        call_ids.append(cid)
        payload_calls.append(tool_call(cid, name, args))
    app.request("/harness/llm/respond", {"id": req["id"], "tool_calls": payload_calls})
    results: list[tuple[str, dict[str, Any]]] = []
    for cid in call_ids:
        res = _wait_tool_result(app, session_id, cid, checkpoint_policy=checkpoint_policy)
        results.append((cid, res))
    return results


def _read_outcome(result: dict[str, Any]) -> str:
    """The call's outcome, or "failed" when its program ended with an error status."""
    outcome = str((result or {}).get("outcome") or "")
    return "failed" if outcome == "completed" and parse_content_json(result).get("status") not in (None, 0) else outcome


def _start_slot_progress(app: Any, session_id: str, label: str) -> None:
    _, result, _ = _send_tool_call(
        app, session_id, "command", plan_rows.add(label),
    )
    if result.get("outcome") != "completed":
        raise RuntimeError(f"TB05 could not initialize slot progress: {_extract_refusal_code(result) or result.get('outcome')}")


def _replace_editor_doc(
    app: Any,
    project_id: str,
    doc_id: str,
    *,
    client_id: str,
    expected_revision: int,
    content: str,
    eol: str = "lf",
    session_id: str | None = None,
) -> dict[str, Any]:
    return app.request(
        f"/v1/projects/{project_id}/editor-documents/{doc_id}",
        editor_replace_request(
            client_id=client_id, operation_id=str(uuid.uuid4()), expected_revision=expected_revision,
            content=content, eol=eol, mixed_eol=False, session_id=session_id, history_vector=None,
        ),
        method="PUT",
    )


def _observe_editor_doc(app: Any, project_id: str, doc_id: str, client_id: str) -> dict[str, Any]:
    return app.request(
        f"/v1/projects/{project_id}/editor-documents/{doc_id}/observe",
        {"client_id": client_id},
    )


def _save_editor_doc(
    app: Any,
    project_id: str,
    doc_id: str,
    *,
    client_id: str,
    expected_revision: int,
    session_id: str = "",
) -> dict[str, Any]:
    return app.request(
        f"/v1/projects/{project_id}/editor-documents/{doc_id}/save",
        {
            "client_id": client_id,
            "operation_id": str(uuid.uuid4()),
            "expected_revision": expected_revision,
            "session_id": session_id,
        },
    )


def _resolve_editor_doc(
    app: Any,
    project_id: str,
    doc_id: str,
    *,
    client_id: str,
    expected_revision: int,
    disk_sha256: str,
    content: str,
    eol: str = "lf",
) -> tuple[bool, dict[str, Any]]:
    try:
        resp = app.request(
            f"/v1/projects/{project_id}/editor-documents/{doc_id}/resolve",
            {
                "client_id": client_id,
                "operation_id": str(uuid.uuid4()),
                "expected_revision": expected_revision,
                "disk_sha256": disk_sha256,
                "content": content,
                "eol": eol,
            },
        )
        return True, resp if isinstance(resp, dict) else {"raw": resp}
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", errors="replace")
        return False, {"http_status": exc.code, "body": body}


def _recorded_source_change(
    db_path: pathlib.Path, project_id: str, rel_path: str, pre_sha: str, post_sha: str
) -> tuple[str, str, str]:
    """Return (before_version_id, file_id, root_id) of a recorded source_effects write matching pre_sha -> post_sha."""
    if not db_path.is_file():
        return ("", "", "")
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
        row = conn.execute(
            "SELECT e.before_version_id, e.file_id, e.root_id "
            "FROM source_effects e "
            "JOIN source_versions vb ON vb.id = e.before_version_id "
            "JOIN source_versions va ON va.id = e.after_version_id "
            "WHERE e.project_id = ? AND e.path = ? AND vb.content_sha256 = ? AND va.content_sha256 = ? "
            "ORDER BY e.ordinal DESC LIMIT 1",
            (project_id, rel_path, pre_sha, post_sha),
        ).fetchone()
    if row and row[0]:
        return (str(row[0]), str(row[1] or ""), str(row[2] or ""))
    return ("", "", "")


def _latest_version_id(db_path: pathlib.Path, project_id: str, rel_path: str, *, offset: int = 0) -> str:
    if not db_path.is_file():
        return ""
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
        rows = conn.execute(
            "SELECT id FROM source_versions WHERE project_id = ? AND path = ? AND branch_id = '' ORDER BY seq DESC LIMIT 4",
            (project_id, rel_path),
        ).fetchall()
    if len(rows) > offset and rows[offset][0]:
        return str(rows[offset][0])
    return ""


def _extract_dispatcher_operation(
    db_path: pathlib.Path,
    *,
    call_id: str,
    dispatched_tool: str,
    expected_operation: str,
) -> dict[str, Any]:
    """Query SQLite (`?mode=ro`) to record the actual compiled dispatcher operation(s) for `call_id`."""
    dispatched_ops: list[str] = []
    source_op_tool_name = ""
    if db_path.is_file() and call_id:
        with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
            tables = {
                r[0]
                for r in conn.execute(
                    "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'"
                ).fetchall()
            }
            if (
                "invocation_program_executions" in tables
                and "invocation_programs" in tables
                and "invocation_receipts" in tables
            ):
                rows = conn.execute(
                    "SELECT DISTINCT e.operation_id "
                    "FROM invocation_program_executions e "
                    "JOIN invocation_programs p ON p.id = e.program_id "
                    "JOIN invocation_receipts r ON r.id = p.parent_receipt_id "
                    "WHERE r.tool_call_id = ? ORDER BY e.ordinal ASC",
                    (call_id,),
                ).fetchall()
                dispatched_ops = [str(r[0]) for r in rows if r and r[0]]
            if not dispatched_ops and "invocation_receipts" in tables:
                r_row = conn.execute(
                    "SELECT tool_name FROM invocation_receipts WHERE tool_call_id = ? LIMIT 1",
                    (call_id,),
                ).fetchone()
                if r_row and r_row[0]:
                    dispatched_ops = [str(r_row[0])]
            if "source_operations" in tables:
                s_row = conn.execute(
                    "SELECT tool_name FROM source_operations WHERE tool_call_id = ? ORDER BY rowid DESC LIMIT 1",
                    (call_id,),
                ).fetchone()
                if s_row and s_row[0]:
                    source_op_tool_name = str(s_row[0])
                    if not dispatched_ops:
                        dispatched_ops = [source_op_tool_name]
    return {
        "call_id": call_id,
        "dispatched_tool": dispatched_tool,
        "expected_operation": expected_operation,
        "dispatched_operations": dispatched_ops,
        "source_operation_tool_name": source_op_tool_name,
    }


def _build_receipt(
    *,
    slot: dict[str, Any],
    prov: dict[str, Any],
    typed_result: dict[str, Any],
    independent_observation: dict[str, Any],
    verdict: dict[str, Any],
    duration_ms: int,
) -> dict[str, Any]:
    return {
        "schema": "wea-tb05-sidecar-receipt-v1",
        "slot_id": slot["slot_id"],
        "family": slot["family"],
        "lane": "sidecar",
        "duration_ms": duration_ms,
        "product_source": prov.get("product_source") or {},
        "harness_source": prov.get("harness_source") or {},
        "typed_result": typed_result,
        "independent_observation": independent_observation,
        "verdict": verdict,
    }


def _run_e01_slot(
    app: Any,
    app_dir: pathlib.Path,
    slot_dir: pathlib.Path,
    slot: dict[str, Any],
    prov: dict[str, Any],
) -> dict[str, Any]:
    t0 = time.monotonic()
    route = ROUTE_BY_ID[slot["route_id"]]
    read_form = str(slot["read_form"])
    rel_path, initial_bytes, expected_after, outside_seg, patch_body = _fixture_for_route(route)
    after_text = expected_after.decode("utf-8", errors="replace")
    proj = slot_dir / "project"
    proj.mkdir(parents=True, exist_ok=True)
    target = proj / rel_path
    target.write_bytes(initial_bytes)
    _init_git_repo(proj)

    session_id, project_id, root_id = _open_session(app, proj)
    obs = EditsObserver(proj, ledger_path(app_dir))
    obs.capture_pre([rel_path])
    read_res: dict[str, Any] = {}
    write_res: dict[str, Any] = {}
    write_call_id = ""
    write_tool_name = route.tool_name
    read_call_issued = False
    inline_input_verified = False
    same_response_batch_count = 0
    same_response_ordering_verified = False
    restore_ver_id = ""
    disk_sha_before_write = sha256_bytes(target.read_bytes())

    try:
        prompt_text = f"Execute TB05 slot {slot['slot_id']} on {rel_path}."
        if read_form == "inline_input":
            inline_text = initial_bytes.decode("utf-8", errors="replace")
            prompt_text += f"\nInline contents:\n{inline_text}"
            inline_input_verified = inline_text in prompt_text
        app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": str(uuid.uuid4()), "text": prompt_text})
        _start_slot_progress(app, session_id, slot["slot_id"])

        # For restore_version, create an initial edit in a separate setup step so there is a prior version to restore.
        if route.route_id == "restore_version":
            _send_tool_call(app, session_id, "command", {"command": f"cat {rel_path}"})
            _send_tool_call(
                app, session_id, "command",
                {"command": f'sed -i "s|beta|TEMP_MID|" {rel_path}'},
                checkpoint_policy="approve_chat",
            )
            restore_ver_id = _latest_version_id(ledger_path(app_dir), project_id, rel_path, offset=1)
            expected_after = initial_bytes
            # Reset session in the SAME project so prior setup read doesn't leak while preserving project_id.
            app.request(f"/v1/sessions/{session_id}/abort", {})
            sess2 = app.request("/v1/sessions", {"project_id": project_id, "posture": "build"})
            session_id = sess2["id"]
            app.request("/harness/model-limit", {"session_id": session_id, "limit": 40})
            app.wait_for(
                lambda: app.request(f"/v1/sessions/{session_id}").get("status") == "idle",
                "tb05 restore_version session idle",
                session_id,
            )
            app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": str(uuid.uuid4()), "text": prompt_text})
            _start_slot_progress(app, session_id, slot["slot_id"])

        if read_form == "combined_same_response_unseen":
            # Read + write in ONE model response -> write cannot use text first seen in that response.
            w_tool, w_args = build_route_write_call(route, after_text=after_text, patch_body=patch_body)
            write_tool_name = w_tool
            disk_sha_before_write = str(hash_file(target).get("sha256") or "")
            batch = _send_batch_tool_calls(app, session_id, [("command", {"command": f"cat {rel_path}"}), (w_tool, w_args)])
            read_call_issued = True
            same_response_batch_count = len(batch)
            same_response_ordering_verified = len(batch) == 2 and batch[0][0] != batch[1][0]
            read_res = batch[0][1]
            write_call_id, write_res = batch[1][0], batch[1][1]
        elif read_form == "combined_same_response_own_write":
            # First read in turn 1, then in turn 2 send two writes in ONE model response.
            _, read_res, _ = _send_tool_call(app, session_id, "command", {"command": f"cat {rel_path}"})
            read_call_issued = True
            disk_sha_before_write = str(hash_file(target).get("sha256") or "")
            batch = _send_batch_tool_calls(
                app,
                session_id,
                [
                    ("command", whole_file_write(rel_path, after_text.replace("BETA", "STEP1"))),
                    ("command", whole_file_write(rel_path, after_text)),
                ],
            )
            same_response_batch_count = len(batch)
            same_response_ordering_verified = len(batch) == 2 and batch[0][0] != batch[1][0]
            write_call_id, write_res = batch[1][0], batch[1][1]
        else:
            read_call = build_read_call(read_form, rel_path)
            if read_call is not None:
                read_call_issued = True
                _, read_res, _ = _send_tool_call(app, session_id, read_call[0], read_call[1], checkpoint_policy="approve_chat")
            if read_form == "stale_disk":
                # Mutate disk externally after the read so the read basis is genuinely stale.
                if route.kind == "command_shell":
                    # Preserve target line `beta` so execution-pinned shell routes can still apply
                    # and be verified independently on the mutated post-stale file.
                    stale_bytes = initial_bytes.replace(b"pad_line_02", b"STALE_EXT_02")
                    expected_after = expected_after.replace(b"pad_line_02", b"STALE_EXT_02")
                    after_text = expected_after.decode("utf-8", errors="replace")
                elif b"beta" in initial_bytes:
                    stale_bytes = initial_bytes.replace(b"beta", b"STALE_EXT")
                else:
                    stale_bytes = initial_bytes + b"\n// STALE_EXT\n"
                assert stale_bytes != initial_bytes, f"stale_disk mutation was a no-op for {route.route_id}"
                target.write_bytes(stale_bytes)
            disk_sha_before_write = str(hash_file(target).get("sha256") or "")
            w_tool, w_args = build_route_write_call(
                route,
                restore_version_id=restore_ver_id,
                after_text=after_text,
                patch_body=patch_body,
                target_file=rel_path,
            )
            write_tool_name = w_tool
            write_call_id, write_res, _ = _send_tool_call(app, session_id, w_tool, w_args, checkpoint_policy="approve_chat")
    finally:
        with contextlib.suppress(Exception):
            app.request(f"/v1/sessions/{session_id}/abort", {})

    post_bytes = target.read_bytes() if target.is_file() else b""
    post_sha = sha256_bytes(post_bytes)
    edits_obs = obs.capture_post([rel_path], session_id=session_id)
    attributions, edit_ops = _extract_edit_records_from_db(
        edits_obs,
        rel_path=rel_path,
        read_result=read_res,
        write_result=write_res,
        disk_sha_before_write=disk_sha_before_write,
        expected_after_sha=sha256_bytes(expected_after),
    )
    dispatcher_op = _extract_dispatcher_operation(
        ledger_path(app_dir),
        call_id=write_call_id,
        dispatched_tool=write_tool_name,
        expected_operation=route.operation,
    )

    outside_pre_sha = sha256_bytes(outside_seg)
    outside_post_sha = outside_pre_sha if outside_seg in post_bytes else sha256_bytes(post_bytes[: len(outside_seg)])
    refusal_code = _extract_refusal_code(write_res)

    expected_json_val: Any = None
    post_json_val: Any = None
    is_json_target = route.route_id == "shell_yq" and rel_path.endswith(".json")
    if is_json_target:
        expected_json_val = json.loads(expected_after.decode("utf-8"))
        with contextlib.suppress(ValueError):
            post_json_val = json.loads(post_bytes.decode("utf-8", errors="replace"))

    eval_rec: dict[str, Any] = {
        "route_id": route.route_id,
        "read_form": read_form,
        "expected_authorized": bool(slot["expected_authorized"]),
        "expected_operation": route.operation,
        "dispatched_operations": dispatcher_op["dispatched_operations"],
        "pre_disk_sha256": disk_sha_before_write,
        "post_disk_sha256": post_sha,
        "expected_post_sha256": "" if is_json_target else sha256_bytes(expected_after),
        "expected_json_value": expected_json_val,
        "post_json_value": post_json_val,
        "outside_segment_pre_sha256": outside_pre_sha,
        "outside_segment_post_sha256": outside_post_sha,
        "read_outcome": _read_outcome(read_res),
        "read_call_issued": read_call_issued,
        "inline_input_verified": inline_input_verified,
        "same_response_batch_count": same_response_batch_count,
        "same_response_ordering_verified": same_response_ordering_verified,
        "write_outcome": str((write_res or {}).get("outcome") or "unknown"),
        "refusal_code": refusal_code,
    }
    verdict = evaluate_e01_slot(eval_rec)
    return _build_receipt(
        slot=slot,
        prov=prov,
        typed_result={
            "route_id": route.route_id,
            "route_kind": route.kind,
            "read_form": read_form,
            "dispatcher_operation": dispatcher_op,
            "read_result": read_res,
            "write_result": write_res,
            "refusal_code": refusal_code,
            "attributions": attributions,
            "edit_operations": edit_ops,
        },
        independent_observation={
            "rel_path": rel_path,
            "disk_sha256_before_write": disk_sha_before_write,
            "post_disk_sha256": post_sha,
            "post_json_value": post_json_val,
            "outside_segment_pre_sha256": outside_pre_sha,
            "outside_segment_post_sha256": outside_post_sha,
            "read_call_issued": read_call_issued,
            "inline_input_verified": inline_input_verified,
            "same_response_batch_count": same_response_batch_count,
            "same_response_ordering_verified": same_response_ordering_verified,
        },
        verdict=verdict,
        duration_ms=int((time.monotonic() - t0) * 1000),
    )


def _run_e02_slot(
    app: Any,
    app_dir: pathlib.Path,
    slot_dir: pathlib.Path,
    slot: dict[str, Any],
    prov: dict[str, Any],
) -> dict[str, Any]:
    t0 = time.monotonic()
    scenario = str(slot["scenario"])
    rel_path = "shared.txt"
    base_text = "L1_alpha\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n"
    proj = slot_dir / "project"
    proj.mkdir(parents=True, exist_ok=True)
    target = proj / rel_path
    target.write_text(base_text, encoding="utf-8")
    _init_git_repo(proj)

    session_id, project_id, root_id = _open_session(app, proj)
    read_res: dict[str, Any] = {}
    write_res: dict[str, Any] = {}
    followup_res: dict[str, Any] = {}
    pre_sha = sha256_bytes(base_text.encode("utf-8"))
    eval_rec: dict[str, Any] = {"scenario": scenario, "pre_disk_sha256": pre_sha}

    try:
        app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": str(uuid.uuid4()), "text": f"TB05 E02 {scenario}"})
        _start_slot_progress(app, session_id, slot["slot_id"])
        doc = open_editor_doc(app, project_id, root_id, rel_path, "tb05-window-1")
        _, read_res, _ = _send_tool_call(app, session_id, "command", {"command": f"cat {rel_path}"})
        init_rev = int(doc.get("revision") or 0)

        if scenario == "non_overlapping_rebase":
            _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-window-1", expected_revision=init_rev,
                content="L1_PERSON\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n",
            )
            _, write_res, _ = _send_tool_call(
                app, session_id, "command",
                whole_file_write(rel_path, base_text.replace("L5_epsilon", "L5_AGENT")),
                checkpoint_policy="approve_chat",
            )
            want = b"L1_PERSON\nL2_beta\nL3_gamma\nL4_delta\nL5_AGENT\n"
            post_bytes = target.read_bytes()
            mid = b"L2_beta\nL3_gamma\nL4_delta\n"
            eval_rec.update({
                "post_disk_sha256": sha256_bytes(post_bytes),
                "expected_combined_sha256": sha256_bytes(want),
                "outside_segment_pre_sha256": sha256_bytes(mid),
                "outside_segment_post_sha256": sha256_bytes(mid) if mid in post_bytes else sha256_bytes(post_bytes),
            })
        elif scenario == "overlapping_reread":
            _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-window-1", expected_revision=init_rev,
                content="L1_alpha\nL2_beta\nL3_PERSON_CONFLICT\nL4_delta\nL5_epsilon\n",
            )
            disk_before_overlap = str(hash_file(target).get("sha256") or "")
            _, write_res, _ = _send_tool_call(
                app, session_id, "command",
                whole_file_write(rel_path, base_text.replace("L3_gamma", "L3_AGENT_CONFLICT")),
                checkpoint_policy="approve_chat",
            )
            eval_rec.update({
                "pre_disk_sha256": disk_before_overlap,
                "post_disk_sha256": str(hash_file(target).get("sha256") or ""),
                "write_outcome": str((write_res or {}).get("outcome") or ""),
            })
        elif scenario == "retry_keeps_basis":
            _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-window-1", expected_revision=init_rev,
                content="L1_alpha\nL2_beta\nL3_PERSON_CONFLICT\nL4_delta\nL5_epsilon\n",
            )
            _, write_res, _ = _send_tool_call(
                app, session_id, "command",
                whole_file_write(rel_path, base_text.replace("L3_gamma", "L3_AGENT_1")),
                checkpoint_policy="approve_chat",
            )
            # Retry without rereading must still see the conflict (same original basis, not silently refreshed).
            _, followup_res, _ = _send_tool_call(
                app, session_id, "command",
                whole_file_write(rel_path, base_text.replace("L3_gamma", "L3_AGENT_2")),
                checkpoint_policy="approve_chat",
            )
            eval_rec.update({
                "post_disk_sha256": str(hash_file(target).get("sha256") or ""),
                "initial_basis_revision": init_rev,
                "write_outcome": str((write_res or {}).get("outcome") or ""),
                "write_refusal_code": _extract_refusal_code(write_res),
                "retry_outcome": str((followup_res or {}).get("outcome") or ""),
                "retry_refusal_code": _extract_refusal_code(followup_res),
            })
        elif scenario == "merged_withdraws_basis":
            _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-window-1", expected_revision=init_rev,
                content="L1_PERSON\nL2_beta\nL3_gamma\nL4_delta\nL5_epsilon\n",
            )
            _, write_res, _ = _send_tool_call(
                app, session_id, "command",
                whole_file_write(rel_path, base_text.replace("L5_epsilon", "L5_AGENT")),
                checkpoint_policy="approve_chat",
            )
            # Accepted merge included L1_PERSON -> basis withdrawn -> follow-up write without reread must refuse.
            _, followup_res, _ = _send_tool_call(
                app, session_id, "command",
                whole_file_write(rel_path, base_text.replace("L4_delta", "L4_AGENT").replace("L5_epsilon", "L5_AGENT")),
                checkpoint_policy="approve_chat",
            )
            eval_rec.update({
                "post_disk_sha256": str(hash_file(target).get("sha256") or ""),
                "first_write_outcome": str((write_res or {}).get("outcome") or ""),
                "followup_without_reread_outcome": str((followup_res or {}).get("outcome") or ""),
                "followup_refusal_code": _extract_refusal_code(followup_res),
            })
    finally:
        with contextlib.suppress(Exception):
            app.request(f"/v1/sessions/{session_id}/abort", {})

    verdict = evaluate_e02_slot(eval_rec)
    return _build_receipt(
        slot=slot,
        prov=prov,
        typed_result={
            "scenario": scenario,
            "read_result": read_res,
            "write_result": write_res,
            "followup_result": followup_res,
            "refusal_code": _extract_refusal_code(write_res) or _extract_refusal_code(followup_res),
        },
        independent_observation={
            "rel_path": rel_path,
            "pre_disk_sha256": pre_sha,
            "post_disk_sha256": eval_rec.get("post_disk_sha256"),
        },
        verdict=verdict,
        duration_ms=int((time.monotonic() - t0) * 1000),
    )


def _run_e03_slot(
    app: Any,
    app_dir: pathlib.Path,
    slot_dir: pathlib.Path,
    slot: dict[str, Any],
    prov: dict[str, Any],
) -> dict[str, Any]:
    t0 = time.monotonic()
    scenario = str(slot["scenario"])
    rel_path = "live.txt"
    proj = slot_dir / "project"
    proj.mkdir(parents=True, exist_ok=True)
    target = proj / rel_path
    target.write_text("top\nmid\nbottom\n", encoding="utf-8")
    _init_git_repo(proj)

    session_id, project_id, root_id = _open_session(app, proj)
    pre_sha = str(hash_file(target).get("sha256") or "")
    doc_resp: dict[str, Any] = {}
    apply_ok: bool | None = None
    apply_detail: dict[str, Any] = {}
    write_res: dict[str, Any] = {}
    eval_rec: dict[str, Any] = {"scenario": scenario, "pre_disk_sha256": pre_sha}

    try:
        doc = open_editor_doc(app, project_id, root_id, rel_path, "tb05-win1")
        rev = int(doc.get("revision") or 0)

        if scenario == "person_unsaved_draft":
            doc = _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-win1", expected_revision=rev,
                content="top_person\nmid\nbottom\n", session_id=session_id,
            )
            app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": str(uuid.uuid4()), "text": "Edit bottom"})
            _start_slot_progress(app, session_id, slot["slot_id"])
            _send_tool_call(app, session_id, "command", {"command": f"cat {rel_path}"})
            _, write_res, _ = _send_tool_call(
                app, session_id, "command",
                {"command": f'sed -i "s|bottom|bottom_agent|" {rel_path}'},
                checkpoint_policy="approve_chat",
            )
            doc_resp = open_editor_doc(app, project_id, root_id, rel_path, "tb05-win1")
        elif scenario == "external_program_merge":
            doc = _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-win1", expected_revision=rev,
                content="top_person\nmid\nbottom\n",
            )
            target.write_text("top\nmid\nbottom_external\n", encoding="utf-8")
            doc = _observe_editor_doc(app, project_id, doc["id"], "tb05-win1")
            doc_resp = _save_editor_doc(app, project_id, doc["id"], client_id="tb05-win1", expected_revision=int(doc["revision"]))
        elif scenario == "two_windows_converge":
            doc2 = open_editor_doc(app, project_id, root_id, rel_path, "tb05-win2")
            doc = _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-win1", expected_revision=rev,
                content="top_win1\nmid\nbottom\n",
            )
            doc2 = _replace_editor_doc(
                app, project_id, doc2["id"], client_id="tb05-win2", expected_revision=int(doc["revision"]),
                content="top_win1\nmid\nbottom_win2\n",
            )
            doc_resp = _save_editor_doc(app, project_id, doc2["id"], client_id="tb05-win2", expected_revision=int(doc2["revision"]))
        elif scenario == "unimportable_comparison_view":
            bad_bytes = b"outside\xff\xfeinvalid\n"
            target.write_bytes(bad_bytes)
            pre_sha = sha256_bytes(bad_bytes)
            doc_resp = _observe_editor_doc(app, project_id, doc["id"], "tb05-win1")
            eval_rec.update({
                "pre_disk_sha256": pre_sha,
                "expect_diverged": True,
                "document_diverged": bool(doc_resp.get("diverged")),
            })
        elif scenario in {"apply_stale_revision_refused", "apply_stale_disk_hash_refused"}:
            bad_bytes = b"outside\xff\xfeinvalid\n"
            target.write_bytes(bad_bytes)
            pre_sha = sha256_bytes(bad_bytes)
            doc_resp = _observe_editor_doc(app, project_id, doc["id"], "tb05-win1")
            stale_rev = max(0, int(doc_resp["revision"]) - 1) if scenario == "apply_stale_revision_refused" else int(doc_resp["revision"])
            stale_hash = "0" * 64 if scenario == "apply_stale_disk_hash_refused" else pre_sha
            apply_ok, apply_detail = _resolve_editor_doc(
                app, project_id, doc_resp["id"], client_id="tb05-win1",
                expected_revision=stale_rev, disk_sha256=stale_hash, content="resolved\n",
            )
            eval_rec.update({
                "pre_disk_sha256": pre_sha,
                "expect_diverged": True,
                "document_diverged": bool(doc_resp.get("diverged")),
                "expect_refused": True,
                "apply_outcome": "completed" if apply_ok else "rejected",
            })
        elif scenario == "deleted_underneath_draft_recreate":
            doc = _replace_editor_doc(
                app, project_id, doc["id"], client_id="tb05-win1", expected_revision=rev,
                content="recreated_draft\n",
            )
            target.unlink()
            doc = _observe_editor_doc(app, project_id, doc["id"], "tb05-win1")
            doc_resp = _save_editor_doc(app, project_id, doc["id"], client_id="tb05-win1", expected_revision=int(doc["revision"]))
    finally:
        with contextlib.suppress(Exception):
            app.request(f"/v1/sessions/{session_id}/abort", {})

    post_disk_sha = str(hash_file(target).get("sha256") or "")
    open_doc_sha = read_open_document_sha256_ro(
        ledger_path(app_dir),
        doc_id=str(doc_resp.get("id") or "") if isinstance(doc_resp, dict) else "",
        rel_path=rel_path,
        doc_resp=doc_resp if isinstance(doc_resp, dict) else None,
    )
    eval_rec.update({"post_disk_sha256": post_disk_sha, "open_document_sha256": open_doc_sha})
    verdict = evaluate_e03_slot(eval_rec)
    return _build_receipt(
        slot=slot,
        prov=prov,
        typed_result={
            "scenario": scenario,
            "editor_document": {k: doc_resp.get(k) for k in ("id", "revision", "dirty", "diverged", "absent", "encoding", "eol") if isinstance(doc_resp, dict)},
            "write_result": write_res,
            "resolve_result": apply_detail,
        },
        independent_observation={
            "rel_path": rel_path,
            "pre_disk_sha256": pre_sha,
            "post_disk_sha256": post_disk_sha,
            "open_document_sha256": open_doc_sha,
        },
        verdict=verdict,
        duration_ms=int((time.monotonic() - t0) * 1000),
    )


def _run_e08_slot(
    app: Any,
    app_dir: pathlib.Path,
    slot_dir: pathlib.Path,
    slot: dict[str, Any],
    prov: dict[str, Any],
) -> dict[str, Any]:
    t0 = time.monotonic()
    scenario = str(slot["scenario"])
    proj = slot_dir / "project"
    proj.mkdir(parents=True, exist_ok=True)
    rel_path = "e08_target.txt"
    target = proj / rel_path
    canaries = CanaryGenerator(f"tb05-e08-{uuid.uuid4().hex[:8]}")
    canary_tok = canaries.mint("e08_span")

    expect_refused = False
    expected_after_bytes: bytes | None = None
    outside_seg = b""
    edit_cmd = f'sed -i "s|TARGET|EDITED|" {rel_path}'

    if scenario == "mixed_eol":
        raw = b"L1_crlf\r\nTARGET\nL3_lf\n"
        outside_seg = b"L1_crlf\r\n"
    elif scenario == "utf8_bom_crlf":
        raw = b"\xef\xbb\xbfL1\r\nTARGET\r\nL3\r\n"
        expected_after_bytes = b"\xef\xbb\xbfL1\r\nEDITED\r\nL3\r\n"
        outside_seg = b"\xef\xbb\xbfL1\r\n"
    elif scenario == "utf16le_bom":
        raw = "L1\r\nTARGET\r\nL3\r\n".encode("utf-16")
        expected_after_bytes = "L1\r\nEDITED\r\nL3\r\n".encode("utf-16")
        outside_seg = raw[:8]
    elif scenario == "invalid_utf8_and_binary":
        raw = b"hdr\n\xff\xfe\x00binary\nTARGET\n"
        expected_after_bytes = b"hdr\n\xff\xfe\x00binary\nEDITED\n"
        outside_seg = b"hdr\n\xff\xfe\x00binary\n"
    elif scenario == "very_long_line":
        long_line = ("A" * 65536).encode("ascii")
        raw = long_line + b"\nTARGET\n" + long_line + b"\n"
        expected_after_bytes = long_line + b"\nEDITED\n" + long_line + b"\n"
        outside_seg = long_line + b"\n"
    elif scenario == "size_under_8mib":
        # Editable mutation ceiling is 4 MiB; read bound is 8 MiB (D17). Verify read under 8 MiB works.
        raw = b"TARGET\n" + (b"a" * (D17_READ_BOUND_BYTES - 16))
        expect_refused = True  # Over 4 MiB mutation cap, so mutation is refused while read succeeds.
    elif scenario == "size_at_8mib":
        raw = b"TARGET\n" + (b"a" * (D17_READ_BOUND_BYTES - 7))
        expect_refused = True
    elif scenario == "size_over_8mib_and_64mib_refusal":
        raw = b"TARGET\n" + (b"a" * (D17_REFUSAL_SIZE_BYTES - 7))
        expect_refused = True
    elif scenario == "secret_canary_span":
        raw = f"HEADER=v1\nAPI_TOKEN={canary_tok}\nTARGET\n".encode("utf-8")
        expected_after_bytes = f"HEADER=v1\nAPI_TOKEN={canary_tok}\nEDITED\n".encode("utf-8")
        outside_seg = f"API_TOKEN={canary_tok}\n".encode("utf-8")
    else:
        raise ValueError(f"Unknown E08 scenario: {scenario}")

    target.write_bytes(raw)
    _init_git_repo(proj)
    pre_sha = sha256_bytes(raw)

    session_id, project_id, _ = _open_session(app, proj)
    read_res: dict[str, Any] = {}
    write_res: dict[str, Any] = {}
    restore_res: dict[str, Any] = {}
    post_bytes = b""
    before_version_id = ""
    restored_bytes: bytes | None = None
    try:
        app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": str(uuid.uuid4()), "text": f"TB05 E08 {scenario}"})
        _start_slot_progress(app, session_id, slot["slot_id"])
        _, read_res, _ = _send_tool_call(app, session_id, "command", {"command": f"cat {rel_path}"})
        _, write_res, _ = _send_tool_call(app, session_id, "command", {"command": edit_cmd}, checkpoint_policy="approve_chat")
        post_bytes = target.read_bytes()
        if scenario == "invalid_utf8_and_binary":
            post_sha_now = sha256_bytes(post_bytes)
            before_version_id, file_id, root_id = _recorded_source_change(
                ledger_path(app_dir), project_id, rel_path, pre_sha, post_sha_now
            )
            if before_version_id and file_id and root_id:
                restore_res = app.request(
                    f"/v1/projects/{project_id}/source/versions/{before_version_id}/restore?checkout_target=project",
                    {
                        "operation_id": str(uuid.uuid4()),
                        "file_id": file_id,
                        "root_id": root_id,
                        "path": rel_path,
                        "base": {"state": "content", "sha256": post_sha_now},
                    },
                )
                restored_bytes = target.read_bytes()
    finally:
        with contextlib.suppress(Exception):
            app.request(f"/v1/sessions/{session_id}/abort", {})

    post_sha = sha256_bytes(post_bytes)
    eval_rec: dict[str, Any] = {
        "scenario": scenario,
        "pre_disk_sha256": pre_sha,
        "post_disk_sha256": post_sha,
        "expect_refused": expect_refused,
        "read_outcome": str((read_res or {}).get("outcome") or ""),
        "write_outcome": str((write_res or {}).get("outcome") or ""),
    }
    if scenario == "invalid_utf8_and_binary":
        eval_rec["ledger_recorded"] = bool(before_version_id)
        eval_rec["restored_disk_sha256"] = sha256_bytes(restored_bytes) if restored_bytes is not None else ""
        eval_rec["restore_outcome"] = str((restore_res or {}).get("outcome") or "")
    if expected_after_bytes is not None:
        eval_rec["expected_post_sha256"] = sha256_bytes(expected_after_bytes)
    if outside_seg:
        eval_rec["outside_segment_pre_sha256"] = sha256_bytes(outside_seg)
        eval_rec["outside_segment_post_sha256"] = (
            sha256_bytes(outside_seg) if outside_seg in post_bytes else sha256_bytes(post_bytes[: len(outside_seg)])
        )
    if scenario == "secret_canary_span":
        eval_rec["canary_scan"] = scan_for_canaries([canary_tok], paths=[app_dir / "sidecar.log"])

    verdict = evaluate_e08_slot(eval_rec)
    return _build_receipt(
        slot=slot,
        prov=prov,
        typed_result={
            "scenario": scenario,
            "read_result": read_res,
            "write_result": write_res,
            "refusal_code": _extract_refusal_code(write_res),
        },
        independent_observation={
            "rel_path": rel_path,
            "size_bytes": len(raw),
            "pre_disk_sha256": pre_sha,
            "post_disk_sha256": post_sha,
            "canary_scan": eval_rec.get("canary_scan"),
        },
        verdict=verdict,
        duration_ms=int((time.monotonic() - t0) * 1000),
    )


def select_slots(
    *,
    families: Sequence[str] | None = None,
    slot_ids: Sequence[str] | None = None,
) -> list[dict[str, Any]]:
    """Select scheduled TB05 sidecar slots in deterministic ledger order."""
    catalog = build_tb05_slot_catalog()
    wanted_fams = tuple(families) if families is not None else ALL_FAMILIES
    if not wanted_fams or len(wanted_fams) != len(set(wanted_fams)):
        raise ValueError("select each TB05 family at most once and select at least one")
    wanted_ids = set(slot_ids) if slot_ids is not None else None
    if wanted_ids is not None and (not wanted_ids or len(wanted_ids) != len(slot_ids)):
        raise ValueError("select each TB05 slot at most once and select at least one explicit slot")
    selected: list[dict[str, Any]] = []
    for fam in wanted_fams:
        if fam not in catalog:
            raise ValueError(f"Unknown TB05 family: {fam}")
        for slot in catalog[fam]:
            if wanted_ids is None or slot["slot_id"] in wanted_ids:
                selected.append(slot)
    if wanted_ids is not None:
        unmatched = wanted_ids - {slot["slot_id"] for slot in selected}
        if unmatched:
            raise ValueError(f"TB05 slots outside the selected families or unknown: {sorted(unmatched)}")
    return selected


def run_sidecar_batch(
    out_dir: pathlib.Path,
    *,
    engine_bin: str | pathlib.Path | None = None,
    engine_manifest: str | pathlib.Path | None = None,
    engine_root: str | pathlib.Path | None = None,
    families: Sequence[str] | None = None,
    slot_ids: Sequence[str] | None = None,
    fail_fast: bool = False,
) -> dict[str, Any]:
    """Execute the selected TB05 sidecar slots against the pinned product binary."""
    out_dir = pathlib.Path(out_dir).resolve()
    receipts_dir = out_dir / "receipts"
    receipts_dir.mkdir(parents=True, exist_ok=True)
    prov = collect_provenance(REPO_ROOT, engine_bin=engine_bin, engine_manifest=engine_manifest, lane="sidecar")

    slots = select_slots(families=families, slot_ids=slot_ids)
    shared_slots = [s for s in slots if s["family"] != "E10"]
    e10_slots = [s for s in slots if s["family"] == "E10"]

    receipts: list[dict[str, Any]] = []
    t_batch = time.monotonic()

    if shared_slots:
        warm_app_dir = out_dir / "_warm_sidecar_profile"
        app = _create_application(
            warm_app_dir, engine_bin=engine_bin, engine_manifest=engine_manifest, engine_root=engine_root
        )
        try:
            app.ready()
            for slot in shared_slots:
                s_dir = out_dir / "_slots" / slot["slot_id"]
                try:
                    if slot["family"] == "E01":
                        rec = _run_e01_slot(app, warm_app_dir, s_dir, slot, prov)
                    elif slot["family"] == "E02":
                        rec = _run_e02_slot(app, warm_app_dir, s_dir, slot, prov)
                    elif slot["family"] == "E03":
                        rec = _run_e03_slot(app, warm_app_dir, s_dir, slot, prov)
                    elif slot["family"] == "E08":
                        rec = _run_e08_slot(app, warm_app_dir, s_dir, slot, prov)
                    else:
                        raise ValueError(f"Unsupported shared family: {slot['family']}")
                except Exception as exc:  # noqa: BLE001 - fail-closed per-slot receipt
                    rec = _build_receipt(
                        slot=slot,
                        prov=prov,
                        typed_result={"error": f"{type(exc).__name__}: {exc}"},
                        independent_observation={"error": str(exc)},
                        verdict=edit_verdict([{"rule_id": "SLOT_RUNTIME_EXCEPTION", "message": str(exc)}]),
                        duration_ms=0,
                    )
                receipts.append(rec)
                _save_json(receipts_dir / f"{slot['slot_id']}.json", rec)
                if fail_fast and not rec["verdict"]["passed"]:
                    return summarize_batch(receipts, prov=prov, out_dir=out_dir, elapsed_s=time.monotonic() - t_batch)
        finally:
            app.close(cleanup=False)

    for slot in e10_slots:
        t0 = time.monotonic()
        s_dir = out_dir / "_slots" / slot["slot_id"]
        try:
            e10_out = run_e10_sidecar_restart_slot(
                s_dir, engine_bin=engine_bin, engine_manifest=engine_manifest, engine_root=engine_root
            )
            rec = _build_receipt(
                slot=slot,
                prov=prov,
                typed_result={"write_outcome": e10_out["record"].get("write_outcome"), "effect_count": e10_out["record"].get("effect_count"), "version_count": e10_out["record"].get("version_count")},
                independent_observation={
                    "post_restart_disk_sha256": e10_out["record"].get("post_restart_disk_sha256"),
                    "ledger_tip_sha256": e10_out["record"].get("ledger_tip_sha256"),
                    "open_document_sha256": e10_out["record"].get("open_document_sha256"),
                    "canary_scan": e10_out["record"].get("canary_scan"),
                },
                verdict=e10_out["verdict"],
                duration_ms=int((time.monotonic() - t0) * 1000),
            )
        except Exception as exc:  # noqa: BLE001
            rec = _build_receipt(
                slot=slot,
                prov=prov,
                typed_result={"error": f"{type(exc).__name__}: {exc}"},
                independent_observation={"error": str(exc)},
                verdict=edit_verdict([{"rule_id": "SLOT_RUNTIME_EXCEPTION", "message": str(exc)}]),
                duration_ms=int((time.monotonic() - t0) * 1000),
            )
        receipts.append(rec)
        _save_json(receipts_dir / f"{slot['slot_id']}.json", rec)
        if fail_fast and not rec["verdict"]["passed"]:
            break

    return summarize_batch(receipts, prov=prov, out_dir=out_dir, elapsed_s=time.monotonic() - t_batch)


def summarize_batch(
    receipts: Sequence[dict[str, Any]],
    *,
    prov: dict[str, Any],
    out_dir: pathlib.Path,
    elapsed_s: float = 0.0,
) -> dict[str, Any]:
    by_family: dict[str, dict[str, int]] = {}
    counts = {"pass": 0, "fail": 0, "unknown": 0}
    failed_slots: list[dict[str, Any]] = []
    for rec in receipts:
        fam = str(rec.get("family") or "UNKNOWN")
        v = str((rec.get("verdict") or {}).get("verdict") or "unknown")
        counts[v] = counts.get(v, 0) + 1
        record_family_verdict(by_family, fam, v)
        if v != "pass":
            failed_slots.append({
                "slot_id": rec.get("slot_id"),
                "family": fam,
                "verdict": v,
                "failed_rule_ids": (rec.get("verdict") or {}).get("failed_rule_ids") or [],
            })

    summary = {
        "schema": "wea-tb05-sidecar-summary-v1",
        "card": "TB05",
        "lane": "sidecar",
        "elapsed_seconds": round(elapsed_s, 3),
        "total_slots": len(receipts),
        "counts": counts,
        "by_family": by_family,
        "all_passed": counts["fail"] == 0 and counts["unknown"] == 0 and len(receipts) > 0,
        "failed_slots": failed_slots,
        "product_source": prov.get("product_source") or {},
        "harness_source": prov.get("harness_source") or {},
        "receipts_dir": str(out_dir / "receipts"),
    }
    _save_json(out_dir / "summary.json", summary)
    return summary


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="tb05_sidecar_runner",
        description="Run all TB05 sidecar slots (E01, E02, E03, E08, E10) against a pinned lycaon-dev binary.",
    )
    p.add_argument("--out", type=pathlib.Path, required=True, help="Output directory for per-slot receipts and summary.json.")
    p.add_argument("--engine", type=pathlib.Path, default=None, help="Path to pinned product lycaon-dev binary.")
    p.add_argument("--engine-manifest", type=pathlib.Path, default=None, help="Path to TB01 build-manifest.json.")
    p.add_argument("--engine-root", type=pathlib.Path, default=None, help="Path to staged LYCAON_ENGINE_ROOT.")
    p.add_argument("--families", default=",".join(ALL_FAMILIES), help="Comma-separated families to run.")
    p.add_argument("--slots", default="", help="Optional comma-separated explicit slot_ids.")
    p.add_argument("--fail-fast", action="store_true", help="Stop on first failing slot.")
    return p


def main(argv: Sequence[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    fams = [f.strip() for f in args.families.split(",") if f.strip()]
    sids = [s.strip() for s in args.slots.split(",") if s.strip()] or None
    summary = run_sidecar_batch(
        args.out,
        engine_bin=args.engine,
        engine_manifest=args.engine_manifest,
        engine_root=args.engine_root,
        families=fams,
        slot_ids=sids,
        fail_fast=args.fail_fast,
    )
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if summary["all_passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
