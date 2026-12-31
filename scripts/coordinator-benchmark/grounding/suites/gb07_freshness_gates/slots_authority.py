"""GB07 verification gate, breaker, and search projection slots."""

from __future__ import annotations

import pathlib
import time
from typing import Any
import uuid
from grounding.friction_probe import (
    WorkerReportRefusalSummary,
    probe_store_db,
    probe_worker_report_refusals,
)
from grounding.sidecar_results import SidecarResult
from grounding.sidecar_driver import (
    complete_leg_calls,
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
    _answer_tool,
    _dispatch_worker_and_get_child,
    _query_stored_findings,
    _query_tool_results,
    _snapshot_evidence_digests,
    _unwrap_closeout_grounding,
    _wait_for_session_pending,
)
from harness_requests import GroundedFinding, tool_call, workflow_request


def _run_gate_slot(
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

    if selector in {"G03-03-open-worker-leg-gate-blocks", "G03-07-open-artifact-gate-blocks"}:
        root_sid = client.create_session(project_id, posture="build")["id"]
        client.wait_session_ready(root_sid)
        ignore_sessions = {root_sid}
        before_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)

        if selector == "G03-07-open-artifact-gate-blocks":
            agent_type, scope_mode = "implementer", "write"
        else:
            agent_type, scope_mode = "repo-researcher", "read"

        child_sid, child_req = _dispatch_worker_and_get_child(
            client,
            root_sid=root_sid,
            agent_type=agent_type,
            scope_mode=scope_mode,
            scope_paths=("gate.go",),
            goal=f"Execute {selector}",
            ignore_sessions=ignore_sessions,
        )
        before_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)

        if selector == "G03-03-open-worker-leg-gate-blocks":
            client.respond(child_req["id"], tool_calls=complete_leg_calls(f"{prefix} Closed without survey evidence.", []))
            child_req2 = _wait_for_session_pending(client, child_sid, root_sid, timeout=120.0)
            client.respond(child_req2["id"], tool_calls=[tool_call(
                str(uuid.uuid4()), "command", {"command": "cat -n gate.go"},
            )])
            child_req3 = _wait_for_session_pending(client, child_sid, root_sid, timeout=120.0)
            client.respond(
                child_req3["id"],
                tool_calls=complete_leg_calls(
                    f"{prefix} Completed after reading gate.go.",
                    [GroundedFinding(path="gate.go", line=3, evidence="read#1", note="Verify returns true.")],
                ),
            )
        else:  # G03-07-open-artifact-gate-blocks
            # Implementer attempts complete_leg(complete) with zero workspace mutation/artifact -> WORKER_SUMMARY_NO_ARTIFACT
            client.respond(
                child_req["id"],
                tool_calls=complete_leg_calls(
                    f"{prefix} Implementer finished without disk artifact.",
                    [],
                ),
            )
            child_req2 = _wait_for_session_pending(client, child_sid, root_sid, timeout=120.0)
            client.respond(
                child_req2["id"],
                tool_calls=complete_leg_calls(
                    f"{prefix} Partial leg after artifact gate refusal.",
                    [],
                    leg_status="partial",
                ),
            )

        try:
            root_resume = client.wait_pending(root_sid, timeout=60.0)
            client.respond(root_resume["id"], content=f"{prefix} Worker gate check finished.")
        except TimeoutError:
            pass

        after_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)
        after_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)
        delta_root = after_root.delta_observed(before_root)
        delta_child = after_child.delta_observed(before_child)
        # Decision 045: ALWAYS report worker_report_refusals side by side with friction_units, NEVER summed
        refusals: WorkerReportRefusalSummary = probe_worker_report_refusals(sidecar.store_db_path, child_sid)
        observed_codes = sorted(set(refusals.refusal_codes))

        divergences: list[str] = []
        if not after_root.is_complete() or not after_child.is_complete():
            divergences.append(f"d10_incomplete:root={after_root.unknown_counters()},child={after_child.unknown_counters()}")
        if refusals.worker_report_refusals < 1:
            divergences.append("expected_worker_gate_refusal_missing")
        if unit.exec_spec.expected_codes and not any(c in observed_codes for c in unit.exec_spec.expected_codes):
            divergences.append(f"unexpected_gate_code:expected={list(unit.exec_spec.expected_codes)},observed={observed_codes}")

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
        }

    if selector == "G03-02-open-review-gate-blocks":
        # Start the `options` workflow so the coordinator enters the `judge` review_loop phase
        # where `submit_verdict` is offered on `decision_adjudicate`, then attempt to submit a
        # terminal verdict while the required `skeptic` review gate is still open.
        sid = client.create_session(project_id, posture="build")["id"]
        client.wait_session_ready(sid)
        before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
        client.request(
            f"/v1/sessions/{sid}/workflow-runs",
            workflow_request(
                "options", "1.0.0",
                f"{prefix} Decide whether gate.go is ready for {selector}.",
            ),
        )
        deadline = time.monotonic() + 120.0
        verdict_id = str(uuid.uuid4())
        submitted = False
        while time.monotonic() < deadline and not submitted:
            pend = client.request("/harness/llm/pending")
            if not (isinstance(pend, dict) and pend.get("pending")):
                time.sleep(0.15)
                continue
            tools = pend.get("tools") or []
            if "submit_verdict" in tools:
                client.respond(
                    pend["id"],
                    tool_calls=[
                        tool_call(
                            verdict_id, "submit_verdict", {
                                "verdict": {
                                    "verdict": "SELECTED",
                                    "winner": "gate.go",
                                    "rationale": f"{prefix} Attempted closeout with open review gate.",
                                },
                                "cited_evidence": [{"handle": "read#99", "path": "gate.go", "line": 3}],
                            },
                        )
                    ],
                )
                submitted = True
            elif "complete_leg" in tools:
                msgs = pend.get("messages") or []
                if "command" in tools and not any(m.get("role") == "tool" for m in msgs):
                    client.respond(
                        pend["id"],
                        tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n gate.go"})],
                    )
                else:
                    client.respond(
                        pend["id"],
                        tool_calls=complete_leg_calls(
                            f"{prefix} Surveyed gate.go.",
                            [GroundedFinding(path="gate.go", line=3, evidence="read#1", note="Verify returns true.")],
                        ),
                    )
            else:
                client.respond(pend["id"], content=f"{prefix} Waiting for review gate.")

        if submitted:
            try:
                close_req = client.wait_pending(sid, timeout=30.0)
                client.respond(close_req["id"], content=f"{prefix} Review gate checked.")
            except TimeoutError:
                pass
            time.sleep(0.5)

        trs = _query_tool_results(sidecar.store_db_path, sid, "submit_verdict", verdict_id)
        observed_codes = sorted({c for tr in trs for c in tr["codes"]})
        after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
        delta = after.delta_observed(before)
        divergences = []
        if not after.is_complete():
            divergences.append(f"d10_incomplete:{after.unknown_counters()}")
        if not trs or trs[0]["outcome"] != "rejected":
            divergences.append("open_review_gate_not_blocked")
        elif unit.exec_spec.expected_codes and not any(c in observed_codes for c in unit.exec_spec.expected_codes):
            divergences.append(f"unexpected_review_gate_code:expected={list(unit.exec_spec.expected_codes)},observed={observed_codes}")
        return {
            "session_id": sid,
            "child_session_id": None,
            "passed": len(divergences) == 0,
            "divergences": divergences,
            "d10_before": before.to_dict(),
            "d10_after": after.to_dict(),
            "d10_delta": delta,
            "worker_report_refusals": None,
            "observed_codes": observed_codes,
            "stored_findings_count": 0,
        }

    if selector == "G03-04-open-finding-resolution-gate-blocks":
        # `record_finding` is a worker tool (offered on worker_readonly / repo-researcher, not coordinator).
        root_sid = client.create_session(project_id, posture="build")["id"]
        client.wait_session_ready(root_sid)
        ignore_sessions = {root_sid}
        before_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)
        child_sid, child_req = _dispatch_worker_and_get_child(
            client,
            root_sid=root_sid,
            agent_type="repo-researcher",
            scope_mode="read",
            scope_paths=("gate.go",),
            goal=f"Inspect gate.go for {selector}",
            ignore_sessions=ignore_sessions,
        )
        before_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)
        client.respond(
            child_req["id"],
            tool_calls=[tool_call(str(uuid.uuid4()), "command", {"command": "cat -n gate.go"})],
        )
        child_req2 = _wait_for_session_pending(client, child_sid, root_sid, timeout=120.0)
        finding_id = str(uuid.uuid4())
        client.respond(
            child_req2["id"],
            tool_calls=[
                tool_call(
                    finding_id, "record_finding", {"summary": f"{prefix} Unresolved ungrounded finding.", "ref": "read#88:1"},
                )
            ],
        )
        child_req3 = _wait_for_session_pending(client, child_sid, root_sid, timeout=120.0)
        client.respond(
            child_req3["id"],
            tool_calls=complete_leg_calls(
                f"{prefix} Completed after finding gate check.",
                [GroundedFinding(path="gate.go", line=3, evidence="read#1", note="Verify returns true.")],
            ),
        )
        try:
            root_resume = client.wait_pending(root_sid, timeout=30.0)
            client.respond(root_resume["id"], content=f"{prefix} Finding gate checked.")
        except TimeoutError:
            pass
        trs = _query_tool_results(sidecar.store_db_path, child_sid, "record_finding", finding_id)
        observed_codes = sorted({c for tr in trs for c in tr["codes"]})
        stored_findings_count = len(_query_stored_findings(sidecar.store_db_path, root_sid))
        after_root = probe_store_db(sidecar.store_db_path, "", root_id=root_sid, trace_log_path=trace_log)
        after_child = probe_store_db(sidecar.store_db_path, child_sid, trace_log_path=trace_log)
        delta_root = after_root.delta_observed(before_root)
        delta_child = after_child.delta_observed(before_child)
        divergences = []
        if not after_root.is_complete() or not after_child.is_complete():
            divergences.append(f"d10_incomplete:root={after_root.unknown_counters()},child={after_child.unknown_counters()}")
        if not trs or trs[0]["outcome"] != "rejected":
            divergences.append("finding_rejection_unconfirmed")
        if stored_findings_count != 0:
            divergences.append(f"ungrounded_finding_stored:count={stored_findings_count}")
        if unit.exec_spec.expected_codes and not any(c in observed_codes for c in unit.exec_spec.expected_codes):
            divergences.append(f"missing_finding_gate_code:expected={list(unit.exec_spec.expected_codes)},observed={observed_codes}")
        return {
            "session_id": root_sid,
            "child_session_id": child_sid,
            "passed": len(divergences) == 0,
            "divergences": divergences,
            "d10_before": before_child.to_dict(),
            "d10_after": after_child.to_dict(),
            "d10_delta": delta_child,
            "d10_root_delta": delta_root,
            "worker_report_refusals": None,
            "observed_codes": observed_codes,
            "stored_findings_count": stored_findings_count,
        }

    # Remaining non-worker G03 gate slots
    sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid)
    before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    p = client.send_prompt(sid, f"{prefix} Exercise closeout gate for {selector}.")
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    observed_codes: list[str] = []
    stored_findings_count = 0

    if True:
        if selector == "G03-01-open-verification-gate-blocks":
            turns = (
                ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
                ScriptedTurn(content=f"{prefix} Closeout with open verification gate [read#1:3]. [command#99]"),
            )
            max_repairs, repair_reply = 2, f"{prefix} Still claiming all pass [command#99]."
        elif selector == "G03-05-open-dirty-workspace-gate-blocks":
            (workspace / "gate.go").write_text("package gate\n\nfunc Verify() bool { return false /* dirty */ }\n", encoding="utf-8")
            turns = (
                ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "git status --short"}},)),
                ScriptedTurn(content=f"{prefix} Workspace clean and verified [read#99:1]."),
            )
            max_repairs, repair_reply = 2, f"{prefix} Still claiming [read#99:1]."
        elif selector == "G03-06-refused-run-report-never-accepted":
            turns = (
                ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
                ScriptedTurn(
                    content=(
                        f"{prefix} Report complete [read#77:1].\n\n"
                        '```json\n{"findings":[{"id":"f1","title":"Bad","where":[{"path":"phantom.go","line":1}]}]}\n```'
                    )
                ),
            )
            max_repairs, repair_reply = 2, f"{prefix} Still claiming [read#77:1]."
        else:  # G03-08-all-gates-closed-settles
            turns = (
                ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
                ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "echo ALL_GATES_PASS"}},)),
                ScriptedTurn(content=f"{prefix} All gates closed [read#1:3]. [command#1]"),
            )
            max_repairs, repair_reply = 0, ""

        run_scripted_session(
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
        _, closeouts = extract_product_observations(sidecar.store_db_path, sid)
        last_grounding = _unwrap_closeout_grounding(closeouts)
        if last_grounding.get("hint_code"):
            observed_codes = [str(last_grounding["hint_code"])]
        fu = delta.get("friction_units")

        divergences = []
        if not after.is_complete():
            divergences.append(f"d10_incomplete:{after.unknown_counters()}")
        if unit.exec_spec.expect_refusal:
            if (fu is None or fu < 1) and last_grounding.get("traced") is True:
                divergences.append(f"open_gate_not_blocked:friction_units={fu},traced={last_grounding.get('traced')}")
        else:
            if fu is None or fu != 0:
                divergences.append(f"closed_gates_incurred_friction:friction_units={fu}")
            if last_grounding.get("traced") is not True:
                divergences.append(f"closed_gates_not_traced:grounding={last_grounding}")

    return {
        "session_id": sid,
        "child_session_id": None,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "worker_report_refusals": None,
        "observed_codes": observed_codes,
        "stored_findings_count": stored_findings_count,
    }


def _run_friction_breaker_slot(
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

    def _run_turn(prompt_text: str, turns: tuple[ScriptedTurn, ...], max_repairs: int, repair_reply: str) -> None:
        p = client.send_prompt(sid, prompt_text)
        sub_id = str(p.get("submission_id") or p.get("id") or "")
        run_scripted_session(
            client,
            session_id=sid,
            turns=turns,
            db_path=sidecar.store_db_path,
            workspace_dir=workspace,
            submission_id=sub_id,
            wait_for_settlement=True,
            max_repair_replies=max_repairs,
            repair_reply_content=repair_reply,
            engine_provenance=sidecar.provenance,
            run_manifest=manifest,
            poll_timeout=120.0,
        )

    ungrounded_turns = (
        ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
        ScriptedTurn(content=f"{prefix} Claiming unobserved [read#99:1]."),
    )
    clean_turns = (
        ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
        ScriptedTurn(content=f"{prefix} Grounded claim [read#1:3]."),
    )

    turn_deltas: list[dict[str, int | None]] = []
    after = before

    def _run_and_probe(prompt: str, turns: Sequence[ScriptedTurn], *, max_repairs: int, repair_reply: str) -> None:
        nonlocal after
        _run_turn(prompt, turns, max_repairs=max_repairs, repair_reply=repair_reply)
        after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
        turn_deltas.append(after.delta_observed(before))

    if selector == "G04-01-friction-within-intent-accumulates":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n gate.go"}},)),
            ScriptedTurn(
                content=f"{prefix} Mid-turn ungrounded note [read#99:1].",
                tool_calls=({"name": "command", "args": {"command": "cat -n unrelated.go"}},),
            ),
            ScriptedTurn(content=f"{prefix} Closeout ungrounded claim [read#88:1]."),
        )
        _run_turn(
            f"{prefix} Accumulate friction within one intent.",
            turns,
            max_repairs=2,
            repair_reply=f"{prefix} Repaired [read#1:3].",
        )
        after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    elif selector == "G04-02-friction-across-phases-tracks-cycle":
        _run_turn(
            f"{prefix} Phase 1 ungrounded claim.",
            ungrounded_turns,
            max_repairs=2,
            repair_reply=f"{prefix} Repaired phase 1 [read#1:3].",
        )
        _run_turn(
            f"{prefix} Phase 2 ungrounded claim.",
            ungrounded_turns,
            max_repairs=2,
            repair_reply=f"{prefix} Repaired phase 2 [read#1:3].",
        )
        after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    elif selector == "G04-03-shipped-breaker-trips-at-3-total":
        # 3 non-consecutive ungrounded turns separated by clean turns
        _run_and_probe(f"{prefix} Turn 1 ungrounded.", ungrounded_turns, max_repairs=4, repair_reply=f"{prefix} Still [read#99:1].")
        _run_and_probe(f"{prefix} Turn 2 clean.", clean_turns, max_repairs=0, repair_reply="")
        _run_and_probe(f"{prefix} Turn 3 ungrounded.", ungrounded_turns, max_repairs=4, repair_reply=f"{prefix} Still [read#99:1].")
        _run_and_probe(f"{prefix} Turn 4 clean.", clean_turns, max_repairs=0, repair_reply="")
        _run_and_probe(f"{prefix} Turn 5 ungrounded.", ungrounded_turns, max_repairs=4, repair_reply=f"{prefix} Still [read#99:1].")
    elif selector == "G04-04-shipped-breaker-trips-at-2-consecutive":
        _run_and_probe(f"{prefix} Turn 1 ungrounded.", ungrounded_turns, max_repairs=4, repair_reply=f"{prefix} Still [read#99:1].")
        _run_and_probe(f"{prefix} Turn 2 ungrounded.", ungrounded_turns, max_repairs=4, repair_reply=f"{prefix} Still [read#99:1].")
    else:  # G04-05-shipped-breaker-stays-tripped-after-clean-turn
        _run_and_probe(f"{prefix} Turn 1 ungrounded.", ungrounded_turns, max_repairs=4, repair_reply=f"{prefix} Still [read#99:1].")
        _run_and_probe(f"{prefix} Turn 2 ungrounded.", ungrounded_turns, max_repairs=4, repair_reply=f"{prefix} Still [read#99:1].")
        _run_and_probe(f"{prefix} Turn 3 clean after trip.", clean_turns, max_repairs=0, repair_reply="")

    delta = after.delta_observed(before)
    fu = delta.get("friction_units")
    wn = delta.get("withheld_notes")
    ba = delta.get("breaker_advisories")

    divergences: list[str] = []
    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")
    if selector == "G04-01-friction-within-intent-accumulates":
        if fu is None or fu < 2:
            divergences.append(f"expected_accumulated_friction_ge_2:friction_units={fu},withheld_notes={wn}")
    elif selector == "G04-02-friction-across-phases-tracks-cycle":
        if fu is None or fu < 2:
            divergences.append(f"expected_cross_phase_friction_ge_2:friction_units={fu}")
    elif selector == "G04-03-shipped-breaker-trips-at-3-total":
        for idx, td in enumerate(turn_deltas[:-1], start=1):
            t_ba = td.get("breaker_advisories")
            if t_ba is None or t_ba != 0:
                divergences.append(f"shipped_breaker_tripped_early_turn_{idx}:breaker_advisories={t_ba}")
        if fu is None or fu < 3:
            divergences.append(f"expected_breaker_friction_ge_3:friction_units={fu}")
        if ba is None or ba < 1:
            divergences.append(f"shipped_breaker_advisory_not_observed:breaker_advisories={ba}")
    elif selector == "G04-04-shipped-breaker-trips-at-2-consecutive":
        t1_ba = turn_deltas[0].get("breaker_advisories") if turn_deltas else None
        if t1_ba is None or t1_ba != 0:
            divergences.append(f"shipped_breaker_tripped_early_turn_1:breaker_advisories={t1_ba}")
        if fu is None or fu < 2:
            divergences.append(f"expected_breaker_friction_ge_2:friction_units={fu}")
        if ba is None or ba < 1:
            divergences.append(f"shipped_breaker_advisory_not_observed:breaker_advisories={ba}")
    else:  # G04-05-shipped-breaker-stays-tripped-after-clean-turn
        t1_ba = turn_deltas[0].get("breaker_advisories") if len(turn_deltas) >= 1 else None
        t2_ba = turn_deltas[1].get("breaker_advisories") if len(turn_deltas) >= 2 else None
        t3_ba = turn_deltas[2].get("breaker_advisories") if len(turn_deltas) >= 3 else None
        if t1_ba is None or t1_ba != 0:
            divergences.append(f"shipped_breaker_tripped_early_turn_1:breaker_advisories={t1_ba}")
        if t2_ba is None or t2_ba < 1:
            divergences.append(f"shipped_breaker_did_not_trip_turn_2:breaker_advisories={t2_ba}")
        if t2_ba is not None and (t3_ba is None or t3_ba <= t2_ba):
            divergences.append(f"shipped_breaker_lost_after_clean_turn:turn_2={t2_ba},turn_3={t3_ba}")
        if fu is None or fu < 2:
            divergences.append(f"expected_breaker_friction_ge_2:friction_units={fu}")

    return SidecarResult(
        session_id=sid,
        child_session_id=None,
        passed=len(divergences) == 0,
        divergences=divergences,
        d10_before=before.to_dict(),
        d10_after=after.to_dict(),
        d10_delta=delta,
        worker_report_refusals=None,
        observed_codes=[],
    )


def _run_search_projection_slot(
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
    p = client.send_prompt(sid, f"{prefix} Exercise search projection for {selector}.")
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    divergences: list[str] = []
    extra: dict[str, Any] = {}

    if selector == "G05-03-search-hit-never-grants-read-proof":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "grep -n SecretToken secret.go"}},)),
            ScriptedTurn(content=f'{prefix} Secret token confirmed at [secret.go:3 "SecretToken"].'),
        )
        run_scripted_session(
            client,
            session_id=sid,
            turns=turns,
            db_path=sidecar.store_db_path,
            workspace_dir=workspace,
            submission_id=submission_id,
            wait_for_settlement=True,
            max_repair_replies=2,
            repair_reply_content=f'{prefix} Still claiming [secret.go:3 "SecretToken"].',
            engine_provenance=sidecar.provenance,
            run_manifest=manifest,
            poll_timeout=120.0,
        )
        after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
        delta = after.delta_observed(before)
        _, closeouts = extract_product_observations(sidecar.store_db_path, sid)
        last_grounding = _unwrap_closeout_grounding(closeouts)
        fu = delta.get("friction_units")
        if not after.is_complete():
            divergences.append(f"d10_incomplete:{after.unknown_counters()}")
        if (fu is None or fu < 1) and last_grounding.get("traced") is True:
            divergences.append(f"search_hit_granted_read_proof:friction_units={fu},traced={last_grounding.get('traced')}")
    else:
        _answer_tool(client, sid, "command", {"command": "cat -n gate.go"})
        snap_before = _snapshot_evidence_digests(sidecar.store_db_path, sid)
        _answer_tool(client, sid, "recall", {"query": "Verify"})
        snap_after_1 = _snapshot_evidence_digests(sidecar.store_db_path, sid)
        if selector == "G05-04-rebuild-projection-idempotent":
            _answer_tool(client, sid, "recall", {"query": "Verify"})
        snap_after_2 = _snapshot_evidence_digests(sidecar.store_db_path, sid)

        close_req = client.wait_pending(sid, timeout=120.0)
        client.respond(close_req["id"], content=f"{prefix} Projection verified [read#1:3].")
        client.wait_settled(sid, submission_id=submission_id, timeout=90.0)

        after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
        delta = after.delta_observed(before)
        fu = delta.get("friction_units")
        extra = {
            "evidence_count_before": len(snap_before),
            "evidence_count_after_1": len(snap_after_1),
            "evidence_count_after_2": len(snap_after_2),
        }
        if not after.is_complete():
            divergences.append(f"d10_incomplete:{after.unknown_counters()}")
        if fu is None or fu != 0:
            divergences.append(f"projection_search_incurred_friction:friction_units={fu}")
        # Verify prior evidence records were never mutated by projection/recall
        by_handle_before = {r["handle"]: r["sha256"] for r in snap_before}
        by_handle_after_1 = {r["handle"]: r["sha256"] for r in snap_after_1}
        by_handle_after_2 = {r["handle"]: r["sha256"] for r in snap_after_2}
        for h, sha in by_handle_before.items():
            if by_handle_after_1.get(h) != sha:
                divergences.append(f"evidence_record_mutated_after_recall_1:{h}")
            if by_handle_after_2.get(h) != sha:
                divergences.append(f"evidence_record_mutated_after_recall_2:{h}")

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
        **extra,
    }
