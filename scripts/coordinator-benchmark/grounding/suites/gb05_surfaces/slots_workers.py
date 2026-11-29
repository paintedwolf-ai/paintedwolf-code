"""GB05 worker and synthesis citation slots."""

from __future__ import annotations

import json
import time
import uuid
from typing import Any, Mapping
from grounding.delivery_log import DeliveryLog
from grounding.friction_probe import probe_store_db
from grounding.sidecar_driver import ScriptedTurn, extract_product_observations
from grounding.suites.gb05_surfaces.catalog import GB05SlotSpec
from grounding.suites.gb05_surfaces.fixtures import render_wording
from .session_capture import (
    DynamicSessionCapture,
    RunnerContext,
    SlotOutcome,
    _build_outcome,
    _cited_handles,
    _cmd_read,
    _delivered_handles,
    _drive_dynamic_session,
    _extract_codes_from_blobs,
    _extract_first_repair_id,
    _friction_ge,
    _inspect_session_db_extras,
)


def _handle_s03_01(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#99:3].", w)),
        ),
        repair_fn=lambda rp, _idx, _st: ScriptedTurn(
            content=f"[cite: {_extract_first_repair_id(rp)} => read#1:3]"
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    checks = {
        "traced": g.get("traced") is True,
        "not_host_assembled": g.get("host_assembled") is not True,
        "cited_read1": "read#1" in _cited_handles(cap),
        "no_read99": "read#99" not in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s03_02(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    def _repair(rp: dict[str, Any], idx: int, st: dict[str, Any]) -> ScriptedTurn:
        rid = _extract_first_repair_id(rp)
        if idx == 0:
            # Missing repair target (citations_without_targets) triggers CITATION_REPAIR_INVALID
            # while leaving the retained draft standing.
            return ScriptedTurn(content="[read#1:3]")
        st["post_invalid_codes"] = _extract_codes_from_blobs([json.dumps(rp)])
        return ScriptedTurn(content=f"[cite: {rid} => read#1:3]")

    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#99:3].", w)),
        ),
        repair_fn=_repair,
        max_repairs=4,
    )
    g = cap.last_grounding
    post_codes = cap.extra.get("post_invalid_codes") or []
    checks = {
        "returned_citation_repair_invalid": "CITATION_REPAIR_INVALID" in post_codes
        or "CITATION_REPAIR_INVALID" in cap.typed_codes,
        "settled_after_valid_repair": g.get("traced") is True and "read#1" in _cited_handles(cap),
        "draft_narrative_preserved": "Run() returns true" in str(cap.last_closeout.get("content") or ""),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks, extra_sig={"post_invalid_codes": sorted(post_codes)})


def _handle_s03_03(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    def _repair(rp: dict[str, Any], idx: int, st: dict[str, Any]) -> ScriptedTurn:
        rid = _extract_first_repair_id(rp)
        if idx == 0:
            return ScriptedTurn(content=f"[cite: {rid} => read#1 extra invalid words]")
        st["post_invalid_codes"] = _extract_codes_from_blobs([json.dumps(rp)])
        return ScriptedTurn(content=f"[cite: {rid} => read#1:3]")

    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#99:3].", w)),
        ),
        repair_fn=_repair,
        max_repairs=4,
    )
    g = cap.last_grounding
    post_codes = cap.extra.get("post_invalid_codes") or []
    checks = {
        "returned_citation_repair_invalid": "CITATION_REPAIR_INVALID" in post_codes
        or "CITATION_REPAIR_INVALID" in cap.typed_codes,
        "settled_after_valid_repair": g.get("traced") is True and "read#1" in _cited_handles(cap),
        "draft_narrative_preserved": "Run() returns true" in str(cap.last_closeout.get("content") or ""),
    }
    return _build_outcome(spec, w, cap, checks, extra_sig={"post_invalid_codes": sorted(post_codes)})


def _handle_s03_04(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    def _repair(rp: dict[str, Any], idx: int, st: dict[str, Any]) -> ScriptedTurn:
        rid = _extract_first_repair_id(rp)
        if idx == 0:
            return ScriptedTurn(content="[cite: c99 => read#1:3]")
        st["post_invalid_codes"] = _extract_codes_from_blobs([json.dumps(rp)])
        return ScriptedTurn(content=f"[cite: {rid} => read#1:3]")

    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#99:3].", w)),
        ),
        repair_fn=_repair,
        max_repairs=4,
    )
    g = cap.last_grounding
    post_codes = cap.extra.get("post_invalid_codes") or []
    checks = {
        "returned_citation_repair_invalid": "CITATION_REPAIR_INVALID" in post_codes
        or "CITATION_REPAIR_INVALID" in cap.typed_codes,
        "settled_after_valid_repair": g.get("traced") is True and "read#1" in _cited_handles(cap),
        "draft_narrative_preserved": "Run() returns true" in str(cap.last_closeout.get("content") or ""),
    }
    return _build_outcome(spec, w, cap, checks, extra_sig={"post_invalid_codes": sorted(post_codes)})


def _handle_s03_05(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    def _repair(_rp: dict[str, Any], idx: int, _st: dict[str, Any]) -> ScriptedTurn:
        if idx == 0:
            # Operational tool batch (with side effects, not a read-only observer) retires
            # the pinned draft while retaining friction/retry budgets (COV-03).
            return ScriptedTurn(
                tool_calls=(
                    {"name": "command", "args": {"command": "touch .s03-05-op-marker"}},
                    {"name": "command", "args": {"command": "cat -n helper.go"}},
                )
            )
        return ScriptedTurn(
            content=render_wording("Completely new summary: Helper() is at [read#2:3].", w)
        )

    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#99:3].", w)),
        ),
        repair_fn=_repair,
        max_repairs=4,
    )
    g = cap.last_grounding
    checks = {
        "draft_retired_new_narrative_accepted": g.get("traced") is True
        and "Helper()" in str(cap.last_closeout.get("content") or ""),
        "cited_read2": "read#2" in _cited_handles(cap),
        "budget_retained_friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _extract_progress_snapshot(pending_req: Mapping[str, Any]) -> dict[str, Any]:
    """Extract the latest host progress snapshot JSON from a pending request."""
    for msg in reversed(pending_req.get("messages") or []):
        content = str(msg.get("content") or "")
        if "Current progress snapshot" not in content:
            continue
        start = content.find("{")
        end = content.rfind("}")
        if start != -1 and end > start:
            try:
                parsed = json.loads(content[start : end + 1])
                if isinstance(parsed, dict):
                    return parsed
            except json.JSONDecodeError:
                pass
    return {}


def _build_complete_progress_args(pending_req: Mapping[str, Any], content: str) -> dict[str, Any]:
    """Build valid update_progress args preserving expected_revision, item_ids, and reconciliation_token."""
    snap = _extract_progress_snapshot(pending_req)
    args: dict[str, Any] = {"content": content}
    if snap.get("revision"):
        args["expected_revision"] = snap["revision"]
    if isinstance(snap.get("item_ids"), list):
        args["item_ids"] = snap["item_ids"]
    rec = snap.get("reconciliation")
    rec_token = snap.get("reconciliation_token") or (
        rec.get("token") if isinstance(rec, Mapping) else None
    )
    if rec_token:
        args["reconciliation_token"] = rec_token
    return args


def _handle_s03_06(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Pin draft, then spawn a worker that fails/completes to trigger terminal worker card retirement
    sid = ctx.new_session()
    d10_before = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    p = ctx.client.send_prompt(sid, "Read service.go; if needed dispatch a worker.")
    sub_id = str(p.get("submission_id") or p.get("id") or "")

    # Step 1: read service.go
    req1 = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    ctx.client.respond(
        req1["id"],
        tool_calls=[{"id": "c-read1", "name": "command", "args": {"command": "cat -n service.go"}}],
    )
    # Step 2: send bad closeout to pin draft
    req2 = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    ctx.client.respond(req2["id"], content=render_wording("Run() is at [read#99:3].", w))

    # Step 3: during repair, dispatch update_progress + task + wait
    def _send_tool(name: str, args: dict[str, Any]) -> None:
        r = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
        if name not in (r.get("tools") or []):
            ctx.client.respond(
                r["id"],
                tool_calls=[{"id": str(uuid.uuid4()), "name": "request_tools", "args": {"need": name}}],
            )
            r = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
        ctx.client.respond(r["id"], tool_calls=[{"id": str(uuid.uuid4()), "name": name, "args": args}])

    _send_tool("update_progress", {"content": "## Progress\n- [ ] Check service.go"})
    _send_tool(
        "task",
        {
            "agent_type": "repo-researcher",
            "brief": {"goal": "Inspect service.go", "done_when": ["Done"]},
            "scope": {"mode": "read", "paths": ["service.go"]},
        },
    )

    # Drive worker child to completion (blocked/failed or complete)
    deadline = time.monotonic() + ctx.poll_timeout
    child_sid = ""
    while time.monotonic() < deadline:
        pend = ctx.client.request("/harness/llm/pending")
        if isinstance(pend, dict) and pend.get("pending"):
            psid = str(pend.get("session_id") or "")
            if psid == sid:
                ctx.client.respond(
                    pend["id"],
                    tool_calls=[
                        {
                            "id": str(uuid.uuid4()),
                            "name": "wait",
                            "args": {"timeout_ms": 15000, "conditions": [{"kind": "next_worker_done"}]},
                        }
                    ],
                )
            elif psid and psid not in ctx.known_sessions:
                child_sid = psid
                ctx.known_sessions.add(child_sid)
                ctx.client.respond(
                    pend["id"],
                    tool_calls=[
                        {
                            "id": str(uuid.uuid4()),
                            "name": "complete_leg",
                            "args": {
                                "leg_status": "blocked",
                                "brief": "Simulated worker failure for COV-03 retirement test.",
                            },
                        }
                    ],
                )
                break
        time.sleep(0.1)

    # Root resumes after terminal worker card -> close out progress checklist first,
    # then send new narrative citing [read#1:3] and handle any follow-up turns cleanly.
    raw_pending: list[dict[str, Any]] = [dict(req1), dict(req2)]
    root_resume = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(root_resume))
    ctx.client.respond(
        root_resume["id"],
        tool_calls=[
            {
                "id": str(uuid.uuid4()),
                "name": "update_progress",
                "args": _build_complete_progress_args(
                    root_resume, "## Progress\n- [x] Check service.go"
                ),
            }
        ],
    )
    root_closeout = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(root_closeout))
    ctx.client.respond(
        root_closeout["id"],
        content=render_wording("Retired draft after worker card; verified [read#1:3].", w),
    )
    settle_deadline = time.monotonic() + ctx.poll_timeout
    extra_turns = 0
    settled = False
    while time.monotonic() < settle_deadline:
        st_resp = ctx.client.request(f"/v1/sessions/{sid}", missing=True)
        if isinstance(st_resp, dict) and st_resp.get("status") == "idle":
            settled = True
            break
        if extra_turns < 3:
            rp = ctx.client.get_pending(sid)
            if rp is not None:
                raw_pending.append(dict(rp))
                ctx.client.respond(
                    rp["id"],
                    content=render_wording("Retired draft after worker card; verified [read#1:3].", w),
                )
                extra_turns += 1
                continue
        time.sleep(0.05)
    if not settled:
        raise TimeoutError(f"S03-06 timed out waiting for session {sid} to settle")

    d10_after = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    d10_delta = d10_after.delta_observed(d10_before)
    prod_recs, prod_closeouts = extract_product_observations(ctx.sidecar.store_db_path, sid)
    notes, reports, db_codes = _inspect_session_db_extras(ctx.sidecar.store_db_path, sid)
    cap = DynamicSessionCapture(
        session_id=sid,
        raw_pending_requests=raw_pending,
        scripted_responses=[],
        delivered_tool_messages=[],
        delivery_log=DeliveryLog(records=()),
        product_records=prod_recs,
        product_closeouts=prod_closeouts,
        agent_notes=notes,
        user_visible_messages=[],
        completion_reports=reports,
        typed_codes=db_codes,
        mid_turn_codes=[c for c in db_codes if c.startswith("MID_TURN_NOTE_")],
        d10_before=d10_before,
        d10_after=d10_after,
        d10_delta=d10_delta,
        extra={"child_session_id": child_sid},
    )
    g = cap.last_grounding
    checks = {
        "worker_spawned": bool(child_sid),
        "draft_retired_new_narrative_accepted": g.get("traced") is True
        and "Retired draft" in str(cap.last_closeout.get("content") or ""),
        "cited_read1": "read#1" in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s03_07(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Pin draft, then issue a `wait` tool call to trigger a typed coordinator wake
    # (WaitResume -> PromptSubmissionOriginLoopWake -> MessageKindHostLoopWake -> ResumeWork),
    # retiring the pinned draft cleanly (COV-03).
    sid = ctx.new_session()
    d10_before = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    ctx.client.send_prompt(sid, "Read service.go and report.")

    raw_pending: list[dict[str, Any]] = []
    # Step 1: read service.go -> read#1
    req1 = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(req1))
    ctx.client.respond(
        req1["id"],
        tool_calls=[{"id": "c-s0307-1", "name": "command", "args": {"command": "cat -n service.go"}}],
    )
    # Step 2: send bad closeout to pin draft
    req2 = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(req2))
    ctx.client.respond(req2["id"], content=render_wording("Run() returns true at [read#99:3].", w))

    # Step 3: during repair, call wait with short timer to trigger typed coordinator wake
    req3 = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(req3))
    ctx.client.respond(
        req3["id"],
        tool_calls=[
            {
                "id": "c-s0307-wait",
                "name": "wait",
                "args": {"timeout_ms": 200, "reason": "Await typed coordinator wake"},
            }
        ],
    )

    # Step 4: coordinator wakes on timer -> read extra.go (read#2)
    req4 = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(req4))
    ctx.client.respond(
        req4["id"],
        tool_calls=[{"id": "c-s0307-2", "name": "command", "args": {"command": "cat -n extra.go"}}],
    )

    # Step 5: emit completely new narrative citing [read#2:3]
    req5 = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(req5))
    ctx.client.respond(
        req5["id"],
        content=render_wording("Woken and re-evaluated; Extra() at [read#2:3].", w),
    )

    settle_deadline = time.monotonic() + ctx.poll_timeout
    extra_turns = 0
    settled = False
    while time.monotonic() < settle_deadline:
        st_resp = ctx.client.request(f"/v1/sessions/{sid}", missing=True)
        if isinstance(st_resp, dict) and st_resp.get("status") == "idle":
            settled = True
            break
        if extra_turns < 3:
            rp = ctx.client.get_pending(sid)
            if rp is not None:
                raw_pending.append(dict(rp))
                ctx.client.respond(
                    rp["id"],
                    content=render_wording("Woken and re-evaluated; Extra() at [read#2:3].", w),
                )
                extra_turns += 1
                continue
        time.sleep(0.05)
    if not settled:
        raise TimeoutError(f"S03-07 timed out waiting for session {sid} to settle")

    d10_after = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    d10_delta = d10_after.delta_observed(d10_before)
    prod_recs, prod_closeouts = extract_product_observations(ctx.sidecar.store_db_path, sid)
    notes, reports, db_codes = _inspect_session_db_extras(ctx.sidecar.store_db_path, sid)
    pending_codes = _extract_codes_from_blobs([json.dumps(r) for r in raw_pending])
    all_codes: list[str] = []
    for c in [*pending_codes, *db_codes]:
        if c not in all_codes:
            all_codes.append(c)
    cap = DynamicSessionCapture(
        session_id=sid,
        raw_pending_requests=raw_pending,
        scripted_responses=[],
        delivered_tool_messages=[],
        delivery_log=DeliveryLog(records=()),
        product_records=prod_recs,
        product_closeouts=prod_closeouts,
        agent_notes=notes,
        user_visible_messages=[],
        completion_reports=reports,
        typed_codes=all_codes,
        mid_turn_codes=[c for c in all_codes if c.startswith("MID_TURN_NOTE_")],
        d10_before=d10_before,
        d10_after=d10_after,
        d10_delta=d10_delta,
        extra={},
    )
    g = cap.last_grounding
    checks = {
        "draft_retired_new_narrative_accepted": g.get("traced") is True
        and "Woken and re-evaluated" in str(cap.last_closeout.get("content") or ""),
        "cited_read2": "read#2" in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s03_08(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    def _repair(_rp: dict[str, Any], idx: int, _st: dict[str, Any]) -> ScriptedTurn:
        if idx == 0:
            # Denied batch admission (invalid task arguments) retires pinned draft
            return ScriptedTurn(
                tool_calls=({"name": "task", "args": {"agent_type": "nonexistent-agent"}},)
            )
        return ScriptedTurn(
            content=render_wording("After denied batch admission, verified [read#1:3].", w)
        )

    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#99:3].", w)),
        ),
        repair_fn=_repair,
        max_repairs=4,
    )
    g = cap.last_grounding
    checks = {
        "draft_retired_after_denied_batch": g.get("traced") is True
        and "denied batch" in str(cap.last_closeout.get("content") or ""),
        "cited_read1": "read#1" in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s03_09(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    bad = render_wording("Run() returns true at [read#99:3].", w)
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=bad)),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(content=bad),
        max_repairs=6,
    )
    g = cap.last_grounding
    cited = _cited_handles(cap)
    checks = {
        "host_assembled": g.get("host_assembled") is True,
        "zero_fabricated_handles": "read#99" not in cited and cited.issubset(_delivered_handles(cap)),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)
