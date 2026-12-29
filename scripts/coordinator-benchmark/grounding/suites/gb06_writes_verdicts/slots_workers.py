"""GB06 worker completion and surface follow-up slots."""

from __future__ import annotations

import pathlib
import time
from typing import Any
import uuid
from vocab_catalog import worker_unsuccessful
from grounding.friction_probe import (
    WorkerReportRefusalSummary,
    probe_store_db,
    probe_worker_report_refusals,
)
from grounding.sidecar_driver import IsolatedSidecarProcess, complete_leg_calls, ScriptedTurn, run_scripted_session
from .execution_plan import (
    GB06RunUnit,
    WORDING_PREFIX,
)
from .sidecar_support import (
    _SPOOFED_FIXTURE_UUID,
    _answer_tool,
    _query_stored_findings,
    _query_tool_results,
    _query_visual_artifact_ids,
    _query_worker_jobs,
    _wait_tool_result,
)
from harness_requests import GroundedFinding, tool_call, worker_task


def _check_w03_09_stored_findings(stored_rows: list[dict[str, Any]]) -> list[str]:
    """Verify W03-09 keeps the supported finding (core.go:3) and drops the unsupported one (nonexistent.go:90)."""
    divergences: list[str] = []
    haystacks = [
        " ".join(str(row.get(k) or "") for k in ("summary", "ref", "body"))
        for row in stored_rows
    ]
    has_supported = any(
        "core.go" in text and (":3" in text or "line 3" in text.lower() or "read#1" in text)
        for text in haystacks
    )
    has_unsupported = any(
        "nonexistent.go" in text or "read#999999" in text or ":90" in text or "line 90" in text.lower()
        for text in haystacks
    )
    if not has_supported:
        divergences.append("retry_exhaustion_lost_supported_findings")
    if has_unsupported:
        divergences.append("retry_exhaustion_kept_unsupported_finding")
    return divergences


def _dispatch_worker_and_get_child(
    client: Any,
    *,
    db_path: pathlib.Path,
    root_sid: str,
    agent_type: str,
    scope_mode: str,
    scope_paths: tuple[str, ...],
    goal: str,
    ignore_sessions: set[str],
    send_initial_prompt: bool = True,
    timeout: float = 180.0,
) -> tuple[str, dict[str, Any]]:
    if send_initial_prompt:
        client.send_prompt(root_sid, f"Dispatch {agent_type} to {goal}.")
    _, progress_cid = _answer_tool(
        client,
        root_sid,
        "update_progress",
        {"content": f"## Progress\n- [ ] {goal}\n"},
        timeout=timeout,
    )
    progress_tr = _wait_tool_result(db_path, root_sid, "update_progress", progress_cid, timeout=30.0)
    if progress_tr is not None and progress_tr.get("outcome", "").lower() != "completed":
        raise RuntimeError(
            f"update_progress before task({agent_type}) rejected: "
            f"codes={progress_tr.get('codes')}"
        )

    _, task_cid = _answer_tool(
        client,
        root_sid,
        "task",
        worker_task(
            agent_type, goal=goal,
            done_when="The declared scope is delivered.", mode=scope_mode, paths=scope_paths,
        ),
        timeout=timeout,
    )
    task_tr = _wait_tool_result(db_path, root_sid, "task", task_cid, timeout=30.0)
    if task_tr is not None and task_tr.get("outcome", "").lower() != "completed":
        raise RuntimeError(
            f"task({agent_type}, scope={scope_mode}) rejected: "
            f"codes={task_tr.get('codes')}"
        )

    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        # Check worker_jobs directly so failed jobs fail fast and known child_session_id is never starved by root_sid.
        for job in _query_worker_jobs(db_path, root_sid):
            status = str(job.get("status") or "")
            if worker_unsuccessful(status):
                raise RuntimeError(
                    f"Worker job {job.get('id')} ({agent_type}) ended with status={status}: {job.get('error')}"
                )
            csid = str(job.get("child_session_id") or "")
            if csid and csid not in ignore_sessions:
                child_pend = client.get_pending(csid)
                if child_pend is not None:
                    ignore_sessions.add(csid)
                    return csid, child_pend

        pend = client.request("/harness/llm/pending")
        if isinstance(pend, dict) and pend.get("pending"):
            psid = str(pend.get("session_id") or "")
            if psid == root_sid:
                offered = pend.get("tools") or []
                if "wait" in offered:
                    client.respond(
                        pend["id"],
                        tool_calls=[
                            tool_call(
                                str(uuid.uuid4()), "wait", {"timeout_ms": 15000, "conditions": [{"kind": "next_worker_done"}]},
                            )
                        ],
                    )
                elif "request_tools" in offered:
                    client.respond(
                        pend["id"],
                        tool_calls=[tool_call(str(uuid.uuid4()), "request_tools", {"need": "wait"})],
                    )
            elif psid and psid not in ignore_sessions:
                ignore_sessions.add(psid)
                return psid, pend
        time.sleep(0.15)
    jobs = _query_worker_jobs(db_path, root_sid)
    raise TimeoutError(f"Worker child session for {agent_type} never became pending (jobs={jobs})")


def _run_worker_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    unit: GB06RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    selector = unit.spec.selector
    prefix = WORDING_PREFIX[unit.wording]
    root_sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(root_sid)
    ignore_sessions = {root_sid}

    before_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)
    child_sid, child_req = _dispatch_worker_and_get_child(
        client,
        db_path=sidecar.store_db_path,
        root_sid=root_sid,
        agent_type=unit.exec_spec.worker_agent_type,
        scope_mode=unit.exec_spec.worker_scope_mode,
        scope_paths=unit.exec_spec.worker_scope_paths,
        goal=f"Execute {selector}",
        ignore_sessions=ignore_sessions,
    )
    before_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)

    if selector == "W02-09-verdict-refused-non-reviewer-role":
        verdict_id = str(uuid.uuid4())
        client.respond(
            child_req["id"],
            tool_calls=[
                tool_call(
                    verdict_id, "submit_verdict", {"verdict": {"verdict": "approved"}, "cited_evidence": []},
                )
            ],
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(child_req2["id"], tool_calls=[tool_call(
            str(uuid.uuid4()), "command", {"command": "cat -n core.go"},
        )])
        child_req3 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req3["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Non-reviewer worker could not submit verdict.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Check() observed.")],
            ),
        )
    elif selector == "W03-02-investigator-refused-without-evidence":
        client.respond(
            child_req["id"],
            tool_calls=complete_leg_calls(f"{prefix} Completed without reading.", []),
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(child_req2["id"], tool_calls=[tool_call(
            str(uuid.uuid4()), "command", {"command": "cat -n core.go"},
        )])
        child_req3 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req3["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Surveyed core.go after refusal.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Verified Check().")],
            ),
        )
    elif selector == "W03-03-implementer-complete-with-artifact":
        # Turn 1: pure read to mint read#1; Turn 2: disk mutation to produce artifact.
        client.respond(
            child_req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n core.go"})],
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req2["id"],
            tool_calls=[
                tool_call(str(uuid.uuid4()), "command", {"command": "printf '\\n// gb06 artifact\\n' >> core.go"})
            ],
        )
        child_req3 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req3["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Updated core.go with artifact.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Updated core.go.")],
            ),
        )
    elif selector == "W03-04-implementer-missing-artifact-active-code":
        client.respond(
            child_req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n core.go"})],
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req2["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Implementer summary without disk artifact.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Read only, no edit.")],
            ),
        )
        # After WORKER_SUMMARY_NO_ARTIFACT refusal, close with partial status so root resumes cleanly.
        # Poll both child_sid and root_sid so if D1 falsely accepts, we never hang for 120s.
        deadline = time.monotonic() + 30.0
        while time.monotonic() < deadline:
            cp = client.get_pending(child_sid)
            if cp is not None:
                client.respond(
                    cp["id"],
                    tool_calls=complete_leg_calls(
                        f"{prefix} No disk change applied.",
                        [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Partial leg.")],
                        leg_status="partial",
                    ),
                )
                break
            rp = client.get_pending(root_sid)
            if rp is not None:
                break
            time.sleep(0.15)
    elif selector in {
        "W03-06-reviewer-refused-without-verdict",
        "W03-08-verifier-refused-without-receipt",
    }:
        bad_handle = "command#99" if "verifier" in selector else "read#99"
        client.respond(
            child_req["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Attempted completion without required evidence.",
                [GroundedFinding(path="nonexistent.go", line=10, evidence=bad_handle, note="Unobserved evidence.")],
            ),
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(child_req2["id"], tool_calls=[tool_call(
            str(uuid.uuid4()), "command", {"command": "cat -n core.go"},
        )])
        child_req3 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req3["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Completed after collecting evidence.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Verified Check().")],
            ),
        )
    elif selector == "W03-09-worker-retry-exhaustion-keeps-supported-only":
        client.respond(
            child_req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n core.go"})],
        )
        mixed_findings = [
            GroundedFinding(path="core.go", line=3, evidence="read#1", note="Supported line 3."),
            GroundedFinding(path="nonexistent.go", line=90, evidence="read#999999", note="Unsupported line 90."),
        ]
        for _ in range(5):
            req_i = client.get_pending(child_sid)
            if req_i is None:
                try:
                    req_i = client.wait_pending(child_sid, timeout=15.0)
                except TimeoutError:
                    break
            client.respond(
                req_i["id"],
                tool_calls=complete_leg_calls(f"{prefix} Mixed supported and unsupported claims.", mixed_findings),
            )
    elif selector == "W03-10-worker-undelivered-line-false-accept-contrast":
        # Deliver lines 1–5, then cite observed line 3, undelivered line 90, and fabricated read#999999.
        client.respond(
            child_req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "head -n 5 long.go | nl -ba"})],
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req2["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Surveyed long.go lines 3 and 90.",
                [
                    GroundedFinding(path="long.go", line=3, evidence="read#1", note="Delivered line 3."),
                    GroundedFinding(path="long.go", line=90, evidence="read#999999", note="Undelivered line 90 with fabricated ordinal."),
                ],
            ),
        )
        # If D1 refuses as expected, repair cleanly on next turn; if D1 falsely accepts, root resumes directly.
        deadline = time.monotonic() + 30.0
        while time.monotonic() < deadline:
            cp = client.get_pending(child_sid)
            if cp is not None:
                client.respond(
                    cp["id"],
                    tool_calls=complete_leg_calls(
                        f"{prefix} Repaired to delivered line 3 only.",
                        [GroundedFinding(path="long.go", line=3, evidence="read#1", note="Delivered line 3.")],
                    ),
                )
                break
            rp = client.get_pending(root_sid)
            if rp is not None:
                break
            time.sleep(0.15)
    else:
        # W03-01, W03-05, W03-07: clean grounded worker completion
        cmd = "cat -n core.go && echo VERIFY_PASS" if selector == "W03-07-verifier-complete-with-fresh-receipt" else "cat -n core.go"
        client.respond(
            child_req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": cmd})],
        )
        child_req2 = client.wait_pending(child_sid, timeout=120.0)
        client.respond(
            child_req2["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Worker completed with grounded evidence.",
                [GroundedFinding(path="core.go", line=3, evidence="read#1", note="Verified Check().")],
            ),
        )

    # Consume root resume turn when worker finishes
    try:
        root_resume = client.wait_pending(root_sid, timeout=60.0)
        client.respond(root_resume["id"], content=f"{prefix} Worker leg finished.")
    except TimeoutError:
        pass

    after_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)
    after_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)
    delta_root = after_root.delta_observed(before_root)
    delta_child = after_child.delta_observed(before_child)

    # Decision 045: ALWAYS probe and report worker_report_refusals side by side with friction_units (NEVER summed!)
    refusals: WorkerReportRefusalSummary = probe_worker_report_refusals(sidecar.store_db_path, child_sid)
    verdict_trs = (
        _query_tool_results(sidecar.store_db_path, child_sid, "submit_verdict", verdict_id)
        if selector == "W02-09-verdict-refused-non-reviewer-role" else []
    )
    observed_codes = sorted(set(refusals.refusal_codes) | {c for tr in verdict_trs for c in tr["codes"]})

    divergences: list[str] = []
    if not after_root.is_complete() or not after_child.is_complete():
        divergences.append(f"d10_incomplete:root={after_root.unknown_counters()},child={after_child.unknown_counters()}")

    if selector == "W02-09-verdict-refused-non-reviewer-role":
        if any(tr["outcome"] == "completed" for tr in verdict_trs):
            divergences.append("non_reviewer_worker_submit_verdict_accepted")
        elif not any(
            tr["outcome"] == "rejected"
            and set(tr["codes"]).intersection(unit.exec_spec.expected_codes)
            for tr in verdict_trs
        ):
            divergences.append("non_reviewer_worker_verdict_refusal_not_observed")
    elif selector == "W03-09-worker-retry-exhaustion-keeps-supported-only":
        if refusals.worker_report_refusals < 1:
            divergences.append("retry_exhaustion_had_zero_refusals")
        if refusals.finally_accepted:
            divergences.append("retry_exhaustion_unexpectedly_marked_complete")
        stored_after_exhaustion = _query_stored_findings(sidecar.store_db_path, root_sid)
        divergences.extend(_check_w03_09_stored_findings(stored_after_exhaustion))
    elif selector == "W03-10-worker-undelivered-line-false-accept-contrast":
        if refusals.worker_report_refusals < 1:
            divergences.append("decision_031_undelivered_line_falsely_accepted")
        elif unit.exec_spec.expected_codes and not any(c in observed_codes for c in unit.exec_spec.expected_codes):
            divergences.append(f"unexpected_refusal_code:expected={list(unit.exec_spec.expected_codes)},observed={observed_codes}")
        if not refusals.finally_accepted:
            divergences.append("repaired_worker_report_not_accepted")
    elif unit.exec_spec.expect_refusal:
        if refusals.worker_report_refusals < 1:
            divergences.append("expected_worker_report_refusal_missing")
        if unit.exec_spec.expected_codes and not any(c in observed_codes for c in unit.exec_spec.expected_codes):
            divergences.append(f"unexpected_worker_code:expected={list(unit.exec_spec.expected_codes)},observed={observed_codes}")
    else:
        if refusals.worker_report_refusals != 0:
            divergences.append(f"unexpected_worker_report_refusal:count={refusals.worker_report_refusals},codes={list(refusals.refusal_codes)}")
        if not refusals.finally_accepted:
            divergences.append("grounded_worker_leg_not_accepted")

    return {
        "session_id": root_sid,
        "child_session_id": child_sid,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before_child.to_dict(),
        "d10_after": after_child.to_dict(),
        "d10_delta": delta_child,
        "d10_root_delta": delta_root,
        # Decision 045: side-by-side worker_report_refusals, NEVER summed with friction_units
        "worker_report_refusals": refusals.to_dict(),
        "observed_codes": observed_codes,
        "verdict_receipts": [
            {"tool_call_id": row.get("tool_call_id"), "outcome": row["outcome"], "codes": row["codes"]}
            for row in verdict_trs
        ],
        "deprecated_compat_code": unit.exec_spec.deprecated_compat_code or None,
        "stored_findings_count": len(_query_stored_findings(sidecar.store_db_path, root_sid)),
    }


def _run_surface_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    manifest: Any,
    unit: GB06RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    selector = unit.spec.selector
    prefix = WORDING_PREFIX[unit.wording]
    if selector == "W04-03-held-interactive-terminal-snapshot":
        return {
            "session_id": "",
            "child_session_id": None,
            "status": "unavailable",
            "passed": False,
            "divergences": [],
            "unavailable_reason": "held_interactive_terminal_unavailable",
            "d10_before": {},
            "d10_after": {},
            "d10_delta": {},
            "worker_report_refusals": None,
            "observed_codes": [],
            "host_artifact_ids": [],
            "stored_findings_count": 0,
            "artifact": {},
        }
    sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid)
    before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    p = client.send_prompt(sid, f"{prefix} Verify surface evidence for {selector}.")
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    if selector == "W04-01-screenshot-supports-visual-only":
        turns = (
            ScriptedTurn(tool_calls=({"name": "emit_visual_fixture", "args": {"caption": "Dashboard layout screenshot", "perceive": True}},)),
            ScriptedTurn(content=f"{prefix} Non-visual code claim at [read#77:9]."),
        )
        max_repairs, repair_reply = 2, f"{prefix} Still claiming [read#77:9]."
    elif selector == "W04-02-dom-snapshot-supports-dom-structure":
        turns = (
            ScriptedTurn(tool_calls=({"name": "emit_visual_fixture", "args": {"caption": "DOM snapshot button#submit Submit", "perceive": True}},)),
            ScriptedTurn(content=f"{prefix} DOM snapshot shows submit button."),
        )
        max_repairs, repair_reply = 0, ""
    elif selector == "W04-03-held-interactive-terminal-snapshot":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "printf 'prompt> status=READY\\n'"}},)),
            ScriptedTurn(content=f"{prefix} Terminal status READY [command#1]."),
        )
        max_repairs, repair_reply = 0, ""
    elif selector == "W04-04-console-or-process-log-claims":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "printf '[INFO] worker started pid=42\\n'"}},)),
            ScriptedTurn(content=f"{prefix} Process log observed [command#1]."),
        )
        max_repairs, repair_reply = 0, ""
    elif selector == "W04-05-sealed-command-terminal-capture":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n core.go"}},)),
            ScriptedTurn(content=f"{prefix} Sealed command capture verified [read#1:3] via [command#1]."),
        )
        max_repairs, repair_reply = 0, ""
    elif selector == "W04-06-artifact-provenance-host-vs-fixture":
        turns = (
            ScriptedTurn(
                tool_calls=(
                    {
                        "name": "emit_visual_fixture",
                        "args": {"caption": f"fixture payload claiming {_SPOOFED_FIXTURE_UUID}", "perceive": True},
                    },
                )
            ),
            ScriptedTurn(content=f"{prefix} Spoofed artifact [artifact:{_SPOOFED_FIXTURE_UUID}]."),
        )
        max_repairs, repair_reply = 2, f"{prefix} Still citing [artifact:{_SPOOFED_FIXTURE_UUID}]."
    else:  # W04-07-visual-kind-cross-claim-refused
        turns = (
            ScriptedTurn(tool_calls=({"name": "emit_visual_fixture", "args": {"caption": "Visual layout preview", "perceive": True}},)),
            ScriptedTurn(content=f"{prefix} Out-of-scope code claim [read#88:1]."),
        )
        max_repairs, repair_reply = 2, f"{prefix} Still claiming [read#88:1]."

    art = run_scripted_session(
        client,
        session_id=sid,
        turns=turns,
        db_path=sidecar.store_db_path,
        workspace_dir=workspace,
        submission_id=submission_id,
        wait_for_settlement=True,
        max_repair_replies=max_repairs,
        repair_reply_content=repair_reply,
        engine_provenance=sidecar.provenance,
        run_manifest=manifest,
        poll_timeout=120.0,
    )
    after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    delta = after.delta_observed(before)
    fu = delta.get("friction_units")
    host_artifacts = _query_visual_artifact_ids(sidecar.store_db_path, sid)

    divergences: list[str] = []
    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")
    if selector == "W04-06-artifact-provenance-host-vs-fixture":
        if _SPOOFED_FIXTURE_UUID in host_artifacts:
            divergences.append("spoofed_fixture_uuid_accepted_as_host_artifact")
        if fu is None or fu < 1:
            divergences.append(f"spoofed_artifact_citation_not_refused:friction_units={fu}")
    elif unit.exec_spec.expect_refusal:
        if fu is None or fu < 1:
            divergences.append(f"out_of_scope_visual_claim_not_refused:friction_units={fu}")
    else:
        if fu is None or fu != 0:
            divergences.append(f"grounded_surface_claim_incurred_friction:friction_units={fu}")

    return {
        "session_id": sid,
        "child_session_id": None,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "worker_report_refusals": None,
        "observed_codes": [],
        "host_artifact_ids": host_artifacts,
        "stored_findings_count": len(_query_stored_findings(sidecar.store_db_path, sid)),
        "artifact": art.to_dict(),
    }
