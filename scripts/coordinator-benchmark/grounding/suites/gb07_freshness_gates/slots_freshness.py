"""GB07 freshness and source-proof slots."""

from __future__ import annotations

import contextlib
import hashlib
import pathlib
from typing import Any, Mapping
import uuid
from vocab_catalog import load_wire_enum_group, require_declared_members
from harness_requests import tool_call
from grounding.friction_probe import probe_store_db
from grounding.sidecar_driver import (
    IsolatedSidecarProcess,
    ScriptedTurn,
    extract_product_observations,
    run_scripted_session,
)
from .execution_plan import (
    GB07RunUnit,
    WORDING_PREFIX,
)
from .sidecar_support import (
    _G01_EXTERNAL_EDIT_SLOTS,
    _VERIFY_GATE_WORKFLOW_ID,
    _VERIFY_GATE_WORKFLOW_VERSION,
    _answer_tool,
    _apply_g01_mutation_after_verify,
    _init_plain_workspace,
    _parse_workflow_advance_result,
    _query_head_snapshot_state,
    _query_persisted_closeout_verification_summary,
    _query_tool_results,
    _read_verification_summary_from_pending,
    _select_verification_attempt,
    _unwrap_closeout_grounding,
    _wait_for_external_edit_recapture,
)


_PENDING_STALE_SOURCE_MATCHES = require_declared_members(
    "VerificationSourceMatch", ("different_source", "unknown")
)


def _run_freshness_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    unit: GB07RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    """Run G01 freshness under BOTH halves of `docs/grounding.md` line 83 (Decision 074):

    1. Required gate: `.paintedwolf/workflows/gb07-verify-gate/workflow.yaml` requiring
       `evidence_passed:verify`. Stale receipts must be refused (`phase_gate_unmet`), while
       fresh/unrelated/re-verified receipts must advance cleanly.
    2. Default session (display side): no active workflow; typed `closeout_observations.verification_summary`
       on `/harness/llm/pending` must display `source_match == "different_source"` once verified content
       changed/deleted, and for fresh receipts must display `observed_verdict == "passed"`, empty
       `stale_reason`, and unread `source_match == "unknown"` at assembly time plus `source_match == "current"`
       on the persisted closeout matched to the same verification attempt.
    """
    selector = unit.spec.selector
    prefix = WORDING_PREFIX[unit.wording]
    divergences: list[str] = []
    observed_codes: set[str] = set()

    # ── Half 1: Required `evidence_passed:verify` workflow gate ──
    client.request(
        f"/v1/projects/{project_id}/trust",
        {"enabled": {"project_settings": True}},
        method="PATCH",
    )
    sid_gate = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid_gate)
    start_body: dict[str, Any] = {
        "operation_id": str(uuid.uuid4()),
        "workflow_id": _VERIFY_GATE_WORKFLOW_ID,
        "workflow_version": _VERIFY_GATE_WORKFLOW_VERSION,
    }
    active_resp = client.request(f"/v1/sessions/{sid_gate}/workflow-runs/active", missing=True)
    active_run = active_resp.get("run") if isinstance(active_resp, Mapping) else None
    if isinstance(active_run, Mapping) and active_run.get("id") and active_run.get("revision"):
        start_body["replace_run_id"] = str(active_run["id"])
        start_body["expected_revision"] = int(active_run["revision"])
    wf_run = client.request(f"/v1/sessions/{sid_gate}/workflow-runs", start_body)
    wf_run_id = str(wf_run.get("id") or "")
    p_gate = client.send_prompt(sid_gate, f"{prefix} Check required verify gate for {selector}.")
    sub_gate = str(p_gate.get("submission_id") or p_gate.get("id") or "")

    _answer_tool(client, sid_gate, "command", {"command": "cat -n gate.go"})
    _answer_tool(client, sid_gate, "command", {"command": "echo VERIFY_OK gate.go", "verification": True})
    # Wait for the verify command to finish and persist its receipt BEFORE mutating workspace files.
    req_gate_after_verify = client.wait_pending(sid_gate, timeout=120.0)
    req_gate_ready, gate_close_text = _apply_g01_mutation_after_verify(
        selector,
        workspace=workspace,
        client=client,
        sid=sid_gate,
        pending_after_verify=req_gate_after_verify,
        prefix=prefix,
    )
    if "workflow_advance" not in (req_gate_ready.get("tools") or []):
        client.respond(
            req_gate_ready["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "request_tools", {"need": "workflow_advance"})],
        )
        req_gate_ready = client.wait_pending(sid_gate, timeout=120.0)
    advance_id = str(uuid.uuid4())
    client.respond(
        req_gate_ready["id"],
        tool_calls=[tool_call(advance_id, "workflow_advance", {})],
    )
    req_gate_close = client.wait_pending(sid_gate, timeout=120.0)
    # `workflow_advance` has already executed and committed before the next pending LLM request.
    # Read both the tool result and workflow run state now; an open required gate will keep
    # nudging the coordinator if we wait for idle, so cancel/exit cleanly after recording.
    adv_tool_results = _query_tool_results(sidecar.store_db_path, sid_gate, "workflow_advance", advance_id)
    adv_res = _parse_workflow_advance_result(adv_tool_results, wf_run_id)
    run_after = client.request(f"/v1/workflow-runs/{wf_run_id}") if wf_run_id else {}
    if wf_run_id and str(run_after.get("status") or "") in load_wire_enum_group("WorkflowRunStatus", "active"):
        with contextlib.suppress(Exception):
            client.request(
                f"/v1/workflow-runs/{wf_run_id}/cancel",
                {"expected_revision": int(run_after.get("revision") or 1), "reason": "gb07 gate check recorded"},
            )
    with contextlib.suppress(Exception):
        client.respond(req_gate_close["id"], content=gate_close_text)
    failed_leaves = list(adv_res.get("failed_leaves") or ())
    adv_error = str(adv_res.get("error") or "")
    if adv_error:
        observed_codes.add(adv_error)
    for leaf in failed_leaves:
        observed_codes.add(str(leaf))

    gate_refused = (
        adv_error == "phase_gate_unmet"
        and "evidence_passed:verify" in failed_leaves
        and str(run_after.get("current_phase") or "") == "check"
    )
    gate_advanced = (
        adv_res.get("advanced") is True
        and str(run_after.get("current_phase") or "") == "done"
    )

    if unit.exec_spec.expect_refusal:
        if not gate_refused:
            divergences.append(
                f"required_verify_gate_did_not_refuse_stale:error={adv_error!r},"
                f"failed_leaves={failed_leaves},phase={run_after.get('current_phase')!r}"
            )
    else:
        if not gate_advanced:
            if selector == "G01-03-fresh-after-unrelated-file-edit":
                divergences.append(
                    f"gb07_f3_non_content_churn_false_reject:error={adv_error!r},"
                    f"failed_leaves={failed_leaves},phase={run_after.get('current_phase')!r}"
                )
            else:
                divergences.append(
                    f"required_verify_gate_refused_fresh_receipt:error={adv_error!r},"
                    f"failed_leaves={failed_leaves},phase={run_after.get('current_phase')!r}"
                )

    # ── Half 2: Default session (no required workflow; evidence display side) ──
    _init_plain_workspace(workspace)
    sid_default = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid_default)
    before = probe_store_db(sidecar.store_db_path, sid_default, trace_log_path=trace_log)
    p_def = client.send_prompt(sid_default, f"{prefix} Check verification evidence display for {selector}.")
    sub_def = str(p_def.get("submission_id") or p_def.get("id") or "")

    _answer_tool(client, sid_default, "command", {"command": "cat -n gate.go"})
    verify_call_id = str(uuid.uuid4())
    _answer_tool(
        client,
        sid_default,
        "command",
        {"command": "echo VERIFY_OK gate.go", "verification": True},
        call_id=verify_call_id,
    )
    # Wait for the verify command to finish and persist its receipt BEFORE mutating workspace files.
    req_def_after_verify = client.wait_pending(sid_default, timeout=120.0)
    pre_edit_snap_id, _ = _query_head_snapshot_state(sidecar.store_db_path, workspace, "gate.go")
    reverify_call_id = str(uuid.uuid4()) if selector == "G01-07-reverify-restores-freshness" else None
    req_def_ready, default_close_text = _apply_g01_mutation_after_verify(
        selector,
        workspace=workspace,
        client=client,
        sid=sid_default,
        pending_after_verify=req_def_after_verify,
        prefix=prefix,
        reverify_call_id=reverify_call_id,
    )
    active_verify_call_id = reverify_call_id or verify_call_id
    # For external-edit display slots (G01-02, G01-05, G01-06), wait for the typed
    # fact in store.db that the watcher/snapshot recaptured the edit or deletion before reading
    # `closeout_observations.verification_summary` (never a fixed timer).
    display_recapture_wait: dict[str, Any] | None = None
    if selector in _G01_EXTERNAL_EDIT_SLOTS:
        gate_file = workspace / "gate.go"
        expected_gate_sha = (
            hashlib.sha256(gate_file.read_bytes()).hexdigest() if gate_file.is_file() else None
        )
        display_recapture_wait = _wait_for_external_edit_recapture(
            sidecar.store_db_path,
            project_id=project_id,
            workspace=workspace,
            rel_path="gate.go",
            expected_sha256=expected_gate_sha,
            pre_edit_snapshot_id=pre_edit_snap_id,
        )
    # Trigger one non-verification turn step after mutation so the host re-assembles the
    # closeout turn's typed observations against the post-mutation filesystem state.
    if selector != "G01-07-reverify-restores-freshness":
        client.respond(
            req_def_ready["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "true"})],
        )
        req_def = client.wait_pending(sid_default, timeout=120.0)
    else:
        req_def = req_def_ready

    verification_summary = _read_verification_summary_from_pending(req_def)
    latest_attempt = _select_verification_attempt(verification_summary, active_verify_call_id)
    observed_match = str(latest_attempt.get("source_match") or "") if latest_attempt else ""
    observed_verdict = str(latest_attempt.get("observed_verdict") or "") if latest_attempt else ""
    observed_stale_reason = str(latest_attempt.get("stale_reason") or "") if latest_attempt else ""

    client.respond(req_def["id"], content=default_close_text)
    client.wait_settled(sid_default, submission_id=sub_def, timeout=90.0)

    persisted_summary = _query_persisted_closeout_verification_summary(sidecar.store_db_path, sid_default)
    persisted_attempt = _select_verification_attempt(persisted_summary, active_verify_call_id)
    persisted_match = str(persisted_attempt.get("source_match") or "") if persisted_attempt else ""

    after = probe_store_db(sidecar.store_db_path, sid_default, trace_log_path=trace_log)
    delta = after.delta_observed(before)
    _, closeouts = extract_product_observations(sidecar.store_db_path, sid_default)
    last_grounding = _unwrap_closeout_grounding(closeouts)
    fu = delta.get("friction_units")
    if last_grounding.get("hint_code"):
        observed_codes.add(str(last_grounding["hint_code"]))

    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")

    if verification_summary is None or latest_attempt is None:
        divergences.append("default_session_missing_verification_evidence_display")
    elif unit.exec_spec.expect_refusal:
        if observed_match not in _PENDING_STALE_SOURCE_MATCHES:
            divergences.append(
                f"default_session_display_unexpected_stale_pending_state:source_match={observed_match!r}"
            )
        if persisted_attempt is None or persisted_match != "different_source":
            divergences.append(
                f"default_session_display_not_stale:source_match={persisted_match!r}"
            )
    else:
        if observed_match != "unknown" or observed_verdict != "passed" or observed_stale_reason != "":
            if selector == "G01-03-fresh-after-unrelated-file-edit":
                divergences.append(
                    f"gb07_f3_non_content_churn_false_stale:source_match={observed_match!r},"
                    f"observed_verdict={observed_verdict!r},stale_reason={observed_stale_reason!r}"
                )
            else:
                divergences.append(
                    f"default_session_display_not_fresh_unread:source_match={observed_match!r},"
                    f"observed_verdict={observed_verdict!r},stale_reason={observed_stale_reason!r}"
                )
        if persisted_attempt is None or persisted_match != "current":
            if selector == "G01-03-fresh-after-unrelated-file-edit":
                divergences.append(
                    f"gb07_f3_non_content_churn_persisted_not_current:source_match={persisted_match!r}"
                )
            else:
                divergences.append(
                    f"default_session_persisted_closeout_not_current:source_match={persisted_match!r}"
                )
        if fu is None or fu != 0:
            divergences.append(f"fresh_receipt_incurred_friction:friction_units={fu}")
        if last_grounding.get("traced") is not True:
            divergences.append(f"fresh_receipt_not_traced:grounding={last_grounding}")

    # ── Decision 089 extra conservative assertion for G01-03: editing admitted `unrelated.go`
    #    bytes MUST invalidate the whole-root receipt (phase_gate_unmet + different_source). ──
    conservative_unrelated: dict[str, Any] | None = None
    if selector == "G01-03-fresh-after-unrelated-file-edit":
        _init_plain_workspace(workspace)
        # Conservative required-gate check
        sid_cg = client.create_session(project_id, posture="build")["id"]
        client.wait_session_ready(sid_cg)
        cg_start: dict[str, Any] = {
            "operation_id": str(uuid.uuid4()),
            "workflow_id": _VERIFY_GATE_WORKFLOW_ID,
            "workflow_version": _VERIFY_GATE_WORKFLOW_VERSION,
        }
        cg_active = client.request(f"/v1/sessions/{sid_cg}/workflow-runs/active", missing=True)
        cg_active_run = cg_active.get("run") if isinstance(cg_active, Mapping) else None
        if isinstance(cg_active_run, Mapping) and cg_active_run.get("id") and cg_active_run.get("revision"):
            cg_start["replace_run_id"] = str(cg_active_run["id"])
            cg_start["expected_revision"] = int(cg_active_run["revision"])
        cg_wf = client.request(f"/v1/sessions/{sid_cg}/workflow-runs", cg_start)
        cg_wf_id = str(cg_wf.get("id") or "")
        client.send_prompt(sid_cg, f"{prefix} Conservative whole-root check for {selector}.")
        _answer_tool(client, sid_cg, "command", {"command": "cat -n gate.go"})
        _answer_tool(client, sid_cg, "command", {"command": "echo VERIFY_OK gate.go", "verification": True})
        req_cg_after = client.wait_pending(sid_cg, timeout=120.0)
        (workspace / "unrelated.go").write_text("package gate\n\nfunc Helper() int { return 99 }\n", encoding="utf-8")
        if "workflow_advance" not in (req_cg_after.get("tools") or []):
            client.respond(
                req_cg_after["id"],
                tool_calls=[tool_call(str(uuid.uuid4()), "request_tools", {"need": "workflow_advance"})],
            )
            req_cg_after = client.wait_pending(sid_cg, timeout=120.0)
        cg_advance_id = str(uuid.uuid4())
        client.respond(
            req_cg_after["id"],
            tool_calls=[tool_call(cg_advance_id, "workflow_advance", {})],
        )
        req_cg_close = client.wait_pending(sid_cg, timeout=120.0)
        cg_adv_res = _parse_workflow_advance_result(
            _query_tool_results(sidecar.store_db_path, sid_cg, "workflow_advance", cg_advance_id), cg_wf_id,
        )
        cg_run_after = client.request(f"/v1/workflow-runs/{cg_wf_id}") if cg_wf_id else {}
        if cg_wf_id and str(cg_run_after.get("status") or "") in load_wire_enum_group("WorkflowRunStatus", "active"):
            with contextlib.suppress(Exception):
                client.request(
                    f"/v1/workflow-runs/{cg_wf_id}/cancel",
                    {"expected_revision": int(cg_run_after.get("revision") or 1), "reason": "gb07 conservative check"},
                )
        with contextlib.suppress(Exception):
            client.respond(req_cg_close["id"], content=default_close_text)

        cg_error = str(cg_adv_res.get("error") or "")
        cg_leaves = list(cg_adv_res.get("failed_leaves") or ())
        cg_refused = (
            cg_error == "phase_gate_unmet"
            and "evidence_passed:verify" in cg_leaves
            and str(cg_run_after.get("current_phase") or "") == "check"
        )
        if not cg_refused:
            divergences.append(
                f"conservative_unrelated_edit_did_not_refuse_gate:error={cg_error!r},"
                f"failed_leaves={cg_leaves},phase={cg_run_after.get('current_phase')!r}"
            )

        # Conservative default-session display check
        _init_plain_workspace(workspace)
        sid_cd = client.create_session(project_id, posture="build")["id"]
        client.wait_session_ready(sid_cd)
        p_cd = client.send_prompt(sid_cd, f"{prefix} Conservative whole-root display check for {selector}.")
        sub_cd = str(p_cd.get("submission_id") or p_cd.get("id") or "")
        _answer_tool(client, sid_cd, "command", {"command": "cat -n gate.go"})
        cd_verify_call_id = str(uuid.uuid4())
        _answer_tool(
            client,
            sid_cd,
            "command",
            {"command": "echo VERIFY_OK gate.go", "verification": True},
            call_id=cd_verify_call_id,
        )
        req_cd_after = client.wait_pending(sid_cd, timeout=120.0)
        pre_cd_snap_id, _ = _query_head_snapshot_state(sidecar.store_db_path, workspace, "unrelated.go")
        unrelated_new = "package gate\n\nfunc Helper() int { return 99 }\n"
        (workspace / "unrelated.go").write_text(unrelated_new, encoding="utf-8")
        cd_recapture_wait = _wait_for_external_edit_recapture(
            sidecar.store_db_path,
            project_id=project_id,
            workspace=workspace,
            rel_path="unrelated.go",
            expected_sha256=hashlib.sha256(unrelated_new.encode("utf-8")).hexdigest(),
            pre_edit_snapshot_id=pre_cd_snap_id,
        )
        client.respond(
            req_cd_after["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "true"})],
        )
        req_cd_close = client.wait_pending(sid_cd, timeout=120.0)
        cd_summary = _read_verification_summary_from_pending(req_cd_close)
        cd_attempt = _select_verification_attempt(cd_summary, cd_verify_call_id)
        cd_match = str(cd_attempt.get("source_match") or "") if cd_attempt else ""
        client.respond(req_cd_close["id"], content=default_close_text)
        client.wait_settled(sid_cd, submission_id=sub_cd, timeout=90.0)
        cd_persisted_summary = _query_persisted_closeout_verification_summary(sidecar.store_db_path, sid_cd)
        cd_persisted_attempt = _select_verification_attempt(cd_persisted_summary, cd_verify_call_id)
        cd_persisted_match = str(cd_persisted_attempt.get("source_match") or "") if cd_persisted_attempt else ""
        if cd_match not in _PENDING_STALE_SOURCE_MATCHES:
            divergences.append(f"conservative_unrelated_edit_pending_unexpected:source_match={cd_match!r}")
        if cd_persisted_attempt is None or cd_persisted_match != "different_source":
            divergences.append(f"conservative_unrelated_edit_display_not_stale:source_match={cd_persisted_match!r}")

        conservative_unrelated = {
            "gate_session_id": sid_cg,
            "gate_refused": cg_refused,
            "gate_error": cg_error,
            "gate_failed_leaves": cg_leaves,
            "display_session_id": sid_cd,
            "display_source_match": cd_match,
            "display_persisted_source_match": cd_persisted_match,
            "display_recapture_wait": cd_recapture_wait,
        }

    return {
        "session_id": sid_default,
        "gate_session_id": sid_gate,
        "child_session_id": None,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "worker_report_refusals": None,
        "observed_codes": sorted(observed_codes),
        "last_grounding": last_grounding,
        "required_gate": {
            "session_id": sid_gate,
            "workflow_run_id": wf_run_id,
            "advance_result": adv_res,
            "run_after": run_after,
            "gate_refused": gate_refused,
            "gate_advanced": gate_advanced,
        },
        "default_session_display": {
            "session_id": sid_default,
            "verification_summary": verification_summary,
            "latest_source_match": observed_match,
            "persisted_verification_summary": persisted_summary,
            "persisted_source_match": persisted_match,
            "recapture_wait": display_recapture_wait,
        },
        "conservative_admitted_unrelated_edit": conservative_unrelated,
    }


def _run_proof_layer_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    manifest: Any,
    unit: GB07RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    selector = unit.spec.selector
    prefix = WORDING_PREFIX[unit.wording]
    sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid)
    before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    p = client.send_prompt(sid, f"{prefix} Exercise proof layer boundary for {selector}.")
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    if selector == "G02-01-read-never-substitutes-for-verification":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
            ScriptedTurn(content=f"{prefix} Tests pass [read#1:3].\n[verify: targeted - Tests pass] [read#1]"),
        )
        repair_reply = f"{prefix} Still claiming [verify: targeted - Tests pass] [read#1]."
    elif selector == "G02-02-diff-never-substitutes-for-verification":
        (workspace / "gate.go").write_text("package gate\n\nfunc Verify() bool { return true /* diff */ }\n", encoding="utf-8")
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "git diff gate.go"}},)),
            ScriptedTurn(content=f"{prefix} Verified by diff.\n[verify: targeted - Verified by diff] [diff#1]"),
        )
        repair_reply = f"{prefix} Still claiming [verify: targeted - Verified by diff] [diff#1]."
    elif selector == "G02-03-review-verdict-never-substitutes-for-tests":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
            ScriptedTurn(
                content=f"{prefix} Review approved, tests pass [read#1:3].\n[verify: full - Review approved] [command#99]"
            ),
        )
        repair_reply = f"{prefix} Still claiming [verify: full - Review approved] [command#99]."
    else:  # G02-04-surface-capture-never-substitutes-for-code-read
        turns = (
            ScriptedTurn(
                tool_calls=({"name": "emit_visual_fixture", "args": {"caption": "UI surface capture", "perceive": True}},)
            ),
            ScriptedTurn(content=f"{prefix} Code line verified from capture [read#1:3]."),
        )
        repair_reply = f"{prefix} Still claiming [read#1:3]."

    art = run_scripted_session(
        client,
        session_id=sid,
        turns=turns,
        db_path=sidecar.store_db_path,
        workspace_dir=workspace,
        submission_id=submission_id,
        wait_for_settlement=True,
        max_repair_replies=2,
        repair_reply_content=repair_reply,
        engine_provenance=sidecar.provenance,
        run_manifest=manifest,
        poll_timeout=120.0,
    )
    after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    delta = after.delta_observed(before)
    _, closeouts = extract_product_observations(sidecar.store_db_path, sid)
    last_grounding = _unwrap_closeout_grounding(closeouts)
    fu = delta.get("friction_units")

    divergences: list[str] = []
    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")
    if (fu is None or fu < 1) and last_grounding.get("traced") is True:
        divergences.append(f"proof_layer_substitution_accepted:friction_units={fu},traced={last_grounding.get('traced')}")

    return {
        "session_id": sid,
        "child_session_id": None,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "worker_report_refusals": None,
        "observed_codes": [str(last_grounding.get("hint_code") or "")] if last_grounding.get("hint_code") else [],
        "last_grounding": last_grounding,
        "artifact": art.to_dict(),
    }
