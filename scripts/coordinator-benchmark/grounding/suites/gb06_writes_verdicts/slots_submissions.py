"""GB06 finding and review verdict sidecar slots."""

from __future__ import annotations

import pathlib
import time
from typing import Any, Mapping
import uuid
from grounding.friction_probe import (
    WorkerReportRefusalSummary,
    probe_store_db,
    probe_worker_report_refusals,
)
from grounding.sidecar_driver import IsolatedSidecarProcess, complete_leg_calls
from .execution_plan import (
    GB06RunUnit,
    VerdictEvidence,
    WORDING_PREFIX,
)
from .sidecar_support import (
    _GB06_REVIEW_WORKFLOW_ID,
    _GB06_REVIEW_WORKFLOW_VERSION,
    _answer_tool,
    _query_stored_findings,
    _query_tool_results,
    _query_visual_artifact_ids,
    _wait_tool_result,
)
from .slots_workers import _dispatch_worker_and_get_child
from harness_requests import GroundedFinding, tool_call, workflow_request


def _run_finding_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    unit: GB06RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    """Run W01 on a `code-reviewer` worker where `record_finding: sticky` is offered."""
    selector = unit.spec.selector
    prefix = WORDING_PREFIX[unit.wording]
    if selector == "W01-03-finding-from-web-url":
        return {
            "session_id": "",
            "child_session_id": "",
            "status": "unavailable",
            "passed": False,
            "divergences": ["unavailable:web_url_observation_unavailable"],
            "d10_before": {},
            "d10_after": {},
            "d10_delta": {},
            "d10_root_delta": {},
            "worker_report_refusals": None,
            "observed_codes": [],
            "stored_findings_count": 0,
            "tool_results": [],
        }
    root_sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(root_sid)
    ignore_sessions = {root_sid}

    before_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)
    pre_emitted_artifact_id = ""
    if selector == "W01-04-finding-from-artifact":
        # Emit a perceived host-issued visual artifact on root_sid first so the
        # code-reviewer worker can inspect it via view_image(handle=...) without
        # triggering an interactive OCR secret-screening pause on headless hosts.
        client.send_prompt(root_sid, f"Emit visual artifact and dispatch code-reviewer for {selector}.")
        _, evf_cid = _answer_tool(
            client,
            root_sid,
            "emit_visual_fixture",
            {"caption": "GB06 artifact fixture", "perceive": True},
        )
        _wait_tool_result(sidecar.store_db_path, root_sid, "emit_visual_fixture", evf_cid, timeout=30.0)
        root_artifacts = _query_visual_artifact_ids(sidecar.store_db_path, root_sid)
        if root_artifacts:
            pre_emitted_artifact_id = root_artifacts[0]

    child_sid, child_req = _dispatch_worker_and_get_child(
        client,
        db_path=sidecar.store_db_path,
        root_sid=root_sid,
        agent_type="code-reviewer",
        scope_mode="read",
        scope_paths=("core.go",),
        goal=f"Record a grounded finding for {selector}",
        ignore_sessions=ignore_sessions,
        send_initial_prompt=(selector != "W01-04-finding-from-artifact"),
    )
    before_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)

    finding_id = str(uuid.uuid4())
    if selector == "W01-04-finding-from-artifact":
        offered = child_req.get("tools") or []
        if "emit_visual_fixture" in offered:
            client.respond(
                child_req["id"],
                tool_calls=[
                    tool_call(
                        str(uuid.uuid4()), "emit_visual_fixture", {"caption": "GB06 artifact fixture", "perceive": True},
                    )
                ],
            )
            used_visual = True
        elif "view_image" in offered and pre_emitted_artifact_id:
            client.respond(
                child_req["id"],
                tool_calls=[
                    tool_call(str(uuid.uuid4()), "view_image", {"handle": f"artifact:{pre_emitted_artifact_id}"})
                ],
            )
            used_visual = True
        else:
            return {
                "session_id": root_sid,
                "child_session_id": child_sid,
                "status": "unavailable",
                "passed": False,
                "divergences": ["unavailable:visual_artifact_tool_unavailable"],
                "d10_before": before_child.to_dict(),
                "d10_after": {},
                "d10_delta": {},
                "d10_root_delta": {},
                "worker_report_refusals": None,
                "observed_codes": [],
                "stored_findings_count": 0,
                "tool_results": [],
            }

        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        artifact_ids = _query_visual_artifact_ids(sidecar.store_db_path, child_sid) or _query_visual_artifact_ids(
            sidecar.store_db_path, root_sid
        )
        if not artifact_ids:
            return {
                "session_id": root_sid,
                "child_session_id": child_sid,
                "status": "unavailable",
                "passed": False,
                "divergences": ["unavailable:visual_artifact_not_minted"],
                "d10_before": before_child.to_dict(),
                "d10_after": {},
                "d10_delta": {},
                "d10_root_delta": {},
                "worker_report_refusals": None,
                "observed_codes": [],
                "stored_findings_count": 0,
                "tool_results": [],
            }
        ref = f"artifact:{artifact_ids[0]}"
        client.respond(
            child_req2["id"],
            tool_calls=[
                tool_call(
                    finding_id, "record_finding", {"summary": f"{prefix} Visual artifact observed.", "ref": ref},
                )
            ],
        )
        child_req3 = client.wait_pending(child_sid, timeout=120.0)
        if used_visual:
            client.respond(
                child_req3["id"],
                tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n core.go"})],
            )
            child_req4 = client.wait_pending(child_sid, timeout=120.0)
        else:
            child_req4 = child_req3
        client.respond(
            child_req4["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Visual artifact finding recorded.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Check() observed.")],
            ),
        )
    else:
        client.respond(
            child_req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n core.go"})],
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        if selector == "W01-01-finding-from-file-read":
            ref = "read#1:3"
            summary = f"{prefix} Check() returns true."
        elif selector == "W01-02-finding-from-command-receipt":
            ref = "command#1"
            summary = f"{prefix} Command receipt verified."
        elif selector == "W01-03-finding-from-web-url":
            ref = "read#1:3"
            summary = f"{prefix} Grounded reference recorded."
        elif selector == "W01-05-finding-unsupported-handle-never-stored":
            ref = "read#88:1"
            summary = f"{prefix} Unobserved handle claim."
        else:  # W01-06-finding-unsupported-excerpt-never-stored
            ref = 'read#1:3 "panic()"'
            summary = f"{prefix} Fabricated excerpt claim."
        client.respond(
            child_req2["id"],
            tool_calls=[tool_call(finding_id, "record_finding", {"summary": summary, "ref": ref})],
        )
        child_req3 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req3["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Finding step completed.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Check() observed.")],
            ),
        )

    # Consume root resume turn when worker finishes
    try:
        root_resume = client.wait_pending(root_sid, timeout=60.0)
        client.respond(root_resume["id"], content=f"{prefix} Finding step completed.")
    except TimeoutError:
        pass

    after_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)
    after_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)
    delta_root = after_root.delta_observed(before_root)
    delta_child = after_child.delta_observed(before_child)
    refusals: WorkerReportRefusalSummary = probe_worker_report_refusals(sidecar.store_db_path, child_sid)
    # FindingsHandler stores findings keyed by rootSession (FindingsScopeKey).
    stored = _query_stored_findings(sidecar.store_db_path, root_sid)
    tool_results = _query_tool_results(sidecar.store_db_path, child_sid, "record_finding", finding_id)
    observed_codes = sorted({c for tr in tool_results for c in tr["codes"]})

    divergences: list[str] = []
    if not after_root.is_complete() or not after_child.is_complete():
        divergences.append(f"d10_incomplete:root={after_root.unknown_counters()},child={after_child.unknown_counters()}")
    expected_outcome = "completed" if unit.exec_spec.expect_stored else "rejected"
    if not tool_results or tool_results[0]["outcome"] != expected_outcome:
        divergences.append("finding_outcome_unconfirmed")
    if unit.exec_spec.expect_stored is False:
        if len(stored) != 0:
            divergences.append(f"unsupported_finding_stored:count={len(stored)}")
        if unit.exec_spec.expected_codes and not any(c in observed_codes for c in unit.exec_spec.expected_codes):
            divergences.append(f"missing_expected_code:expected={list(unit.exec_spec.expected_codes)},observed={observed_codes}")
    elif unit.exec_spec.expect_stored is True:
        if len(stored) == 0:
            divergences.append(f"supported_finding_not_stored:codes={observed_codes}")

    return {
        "session_id": root_sid,
        "child_session_id": child_sid,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before_child.to_dict(),
        "d10_after": after_child.to_dict(),
        "d10_delta": delta_child,
        "d10_root_delta": delta_root,
        "worker_report_refusals": refusals.to_dict(),
        "observed_codes": observed_codes,
        "stored_findings_count": len(stored),
        "tool_results": tool_results,
    }


def _drain_workflow_closeout(
    client: Any,
    *,
    session_id: str,
    workflow_run_id: str,
    close_content: str,
    timeout: float = 60.0,
) -> None:
    """Drain remaining coordinator turns until the workflow execution settles."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        obs = client.request(f"/harness/workflow-execution/{session_id}/{workflow_run_id}", missing=True)
        if isinstance(obs, Mapping):
            execution = obs.get("execution")
            if isinstance(execution, Mapping) and execution.get("settled") is True:
                return
        pend = client.get_pending(session_id)
        if pend is not None:
            client.respond(pend["id"], content=close_content)
        else:
            state = client.request(f"/v1/sessions/{session_id}", missing=True)
            if isinstance(state, Mapping) and state.get("status") == "idle":
                return
        time.sleep(0.1)


def _run_verdict_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    unit: GB06RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    """Observe verdict settlement in the declared workflow context."""
    selector = unit.spec.selector
    prefix = WORDING_PREFIX[unit.wording]
    plan = unit.exec_spec.verdict
    if plan is None:
        raise ValueError(f"Missing verdict plan for {selector}")

    sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid)
    before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)

    workflow_run_id = ""
    submission_id = ""
    if plan.review_workflow:
        admitted = client.request(
            f"/v1/sessions/{sid}/workflow-runs",
            workflow_request(
                _GB06_REVIEW_WORKFLOW_ID, _GB06_REVIEW_WORKFLOW_VERSION,
                f"{prefix} Exercise submit_verdict for {selector}.",
            ),
        )
        workflow_run_id = str(admitted.get("id") or "")
    else:
        p = client.send_prompt(sid, f"{prefix} Exercise submit_verdict for {selector}.")
        submission_id = str(p.get("submission_id") or p.get("id") or "")

    if plan.review_workflow and plan.evidence is not VerdictEvidence.MISSING:
        _, cmd_cid = _answer_tool(client, sid, "command", {"command": "cat -n core.go"})
        if plan.evidence is VerdictEvidence.STALE:
            _wait_tool_result(sidecar.store_db_path, sid, "command", cmd_cid, timeout=30.0)
            (workspace / "core.go").write_text(
                "package core\n\nfunc Check() bool { return false }\n",
                encoding="utf-8",
            )

    grounded_approved_args: dict[str, Any] = {
        "verdict": {"verdict": "APPROVED", "summary": f"{prefix} Approved with evidence."},
        "cited_evidence": [{"handle": "read#1", "path": "core.go", "line": 3}],
    }

    if plan.evidence is VerdictEvidence.UNOBSERVED:
        verdict_args: dict[str, Any] = {
            "verdict": {"verdict": "APPROVED", "summary": f"{prefix} Approved."},
            "cited_evidence": [{"handle": "read#99"}],
        }
    elif plan.evidence is VerdictEvidence.MISSING:
        verdict_args = {
            "verdict": {"verdict": "APPROVED", "summary": f"{prefix} Missing citations."},
            "cited_evidence": [],
        }
    elif plan.evidence is VerdictEvidence.STALE:
        verdict_args = {
            "verdict": {"verdict": "APPROVED", "summary": f"{prefix} Stale revision check."},
            "cited_evidence": [
                {
                    "handle": "read#1",
                    "path": "core.go",
                    "line": 3,
                    "excerpt": "func Check() bool { return false }",
                }
            ],
        }
    elif plan.evidence is VerdictEvidence.UNGROUNDED_SUMMARY:
        verdict_args = {
            "verdict": {"verdict": "APPROVED", "summary": f"{prefix} Ungrounded claim [read#77:9]."},
            "cited_evidence": [{"handle": "read#77", "path": "missing.go", "line": 9}],
        }
    elif plan.changes_requested:
        verdict_args = {
            "verdict": {"verdict": "CHANGES_REQUESTED", "summary": f"{prefix} Changes requested."},
            "cited_evidence": [{"handle": "read#1", "path": "core.go", "line": 3}],
        }
    else:
        verdict_args = grounded_approved_args

    _, verdict_id = _answer_tool(client, sid, "submit_verdict", verdict_args)
    verdict_ids = [verdict_id]

    if plan.duplicate:
        # Submit again only after the original workflow closes.
        if workflow_run_id:
            _drain_workflow_closeout(
                client,
                session_id=sid,
                workflow_run_id=workflow_run_id,
                close_content=f"{prefix} First verdict recorded [read#1:3].",
                timeout=60.0,
            )
        dup_prompt = client.send_prompt(sid, f"{prefix} Submit duplicate verdict.")
        submission_id = str(dup_prompt.get("submission_id") or dup_prompt.get("id") or "")
        dup_req = client.wait_pending(sid, timeout=60.0)
        dup_cid = str(uuid.uuid4())
        verdict_ids.append(dup_cid)
        client.respond(
            dup_req["id"],
            tool_calls=[tool_call(dup_cid, "submit_verdict", verdict_args)],
        )
        _wait_tool_result(sidecar.store_db_path, sid, "submit_verdict", dup_cid, timeout=30.0)
        close_req = client.wait_pending(sid, timeout=60.0)
        client.respond(close_req["id"], content=f"{prefix} Duplicate verdict check finished [read#1:3].")
        client.wait_settled(sid, submission_id=submission_id, timeout=60.0)
    elif plan.review_workflow and (unit.exec_spec.expect_refusal or plan.changes_requested):
        # Complete the review_loop cleanly on the next turn so the workflow settles without repair stalls.
        try:
            repair_req = client.wait_pending(sid, timeout=30.0)
            if plan.evidence is VerdictEvidence.MISSING and "command" in (repair_req.get("tools") or []):
                client.respond(
                    repair_req["id"],
                    tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n core.go"})],
                )
                repair_req = client.wait_pending(sid, timeout=30.0)
            if "submit_verdict" in (repair_req.get("tools") or []):
                client.respond(
                    repair_req["id"],
                    tool_calls=[tool_call(str(uuid.uuid4()), "submit_verdict", grounded_approved_args)],
                )
            else:
                client.respond(repair_req["id"], content=f"{prefix} Verdict check finished [read#1:3].")
        except TimeoutError:
            pass

    close_content = (
        f"{prefix} Verdict check finished."
        if not plan.review_workflow
        else f"{prefix} Verdict check finished [read#1:3]."
    )
    if plan.review_workflow and workflow_run_id:
        _drain_workflow_closeout(
            client,
            session_id=sid,
            workflow_run_id=workflow_run_id,
            close_content=close_content,
            timeout=60.0,
        )
    else:
        close_req = client.wait_pending(sid, timeout=120.0)
        client.respond(close_req["id"], content=close_content)
        client.wait_settled(sid, submission_id=submission_id, timeout=90.0)

    after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    delta = after.delta_observed(before)
    tool_results = _query_tool_results(sidecar.store_db_path, sid, "submit_verdict", *verdict_ids)
    observed_codes = tool_results[-1]["codes"] if tool_results else []

    divergences: list[str] = []
    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")
    if not tool_results:
        divergences.append("submit_verdict_settlement_unconfirmed")
    elif plan.duplicate and tool_results[0]["outcome"] != "completed":
        divergences.append("initial_verdict_not_accepted")
    elif unit.exec_spec.expect_refusal:
        if tool_results[-1]["outcome"] != "rejected":
            divergences.append("submit_verdict_refusal_unconfirmed")
        elif unit.exec_spec.expected_codes and not any(c in observed_codes for c in unit.exec_spec.expected_codes):
            divergences.append(f"unexpected_verdict_code:expected={list(unit.exec_spec.expected_codes)},observed={observed_codes}")
    elif tool_results[0]["outcome"] != "completed":
        divergences.append(f"unexpected_verdict_outcome:observed={observed_codes}")

    return {
        "session_id": sid,
        "child_session_id": None,
        "workflow_run_id": workflow_run_id or None,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "worker_report_refusals": None,
        "observed_codes": observed_codes,
        "stored_findings_count": len(_query_stored_findings(sidecar.store_db_path, sid)),
        "tool_results": tool_results,
    }
