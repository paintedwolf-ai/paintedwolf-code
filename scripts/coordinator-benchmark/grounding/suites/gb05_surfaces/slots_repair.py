"""GB05 citation reachability and repair directive slots."""

from __future__ import annotations

import json
import re
import time
import uuid
from typing import Any, Mapping
from grounding.checker import VALID_MID_TURN_NOTE_CODES
from grounding.delivery_log import DeliveryLog
from grounding.friction_probe import probe_store_db
from grounding.sidecar_driver import (
    CITATION_REFUSAL_CODES,
    ScriptedTurn,
    extract_product_observations,
)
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
    _extract_first_repair_id,
    _friction_eq,
    _friction_ge,
    _inspect_session_db_extras,
)
from .slots_workers import _build_complete_progress_args


def _handle_s06_01(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go, post a grounded status update, then read helper.go.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=render_wording("Found Run() at [read#1:3]; checking helper next.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(
                content=render_wording("Verified [read#1:3] and [read#2:3].", w),
            ),
        ),
        max_repairs=2,
    )
    checks = {
        "note_published": len(cap.agent_notes) >= 1,
        "paired_tool_executed": "read#2" in _delivered_handles(cap),
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_02(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go, then check helper.go.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=render_wording("Checking [read#99:1] before helper.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3] and [read#2:3].", w)),
        ),
        max_repairs=2,
    )
    checks = {
        "note_withheld": len(cap.agent_notes) == 0,
        "typed_midturn_code": "MID_TURN_NOTE_HANDLE_UNGROUND" in cap.mid_turn_codes
        or any(c in VALID_MID_TURN_NOTE_CODES for c in cap.mid_turn_codes),
        "tools_still_ran": "read#2" in _delivered_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_03(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Inspect service.go.",
        initial_turns=(
            ScriptedTurn(
                content=render_wording("Checking https://unobserved.example.test/x before service.go.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n service.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3].", w)),
        ),
        max_repairs=2,
    )
    checks = {
        "note_withheld": len(cap.agent_notes) == 0,
        "typed_midturn_url_code": any(c in VALID_MID_TURN_NOTE_CODES for c in cap.mid_turn_codes),
        "tools_still_ran": "read#1" in _delivered_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_04(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Inspect service.go.",
        initial_turns=(
            ScriptedTurn(
                content=render_wording("Starting inspection of service.go.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n service.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3].", w)),
        ),
        max_repairs=2,
    )
    checks = {
        "brief_note_published": len(cap.agent_notes) >= 1,
        "tools_still_ran": "read#1" in _delivered_handles(cap),
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_05(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Note workspace status and read service.go.",
        initial_turns=(
            ScriptedTurn(
                content=render_wording("Noted brief row; inspecting service.go.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n service.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3].", w)),
        ),
        max_repairs=2,
    )
    checks = {
        "tools_ran": "read#1" in _delivered_handles(cap),
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_06(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go then helper.go.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=render_wording("Claiming line proof from [source_change#1:1].", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3] and [read#2:3].", w)),
        ),
        max_repairs=2,
    )
    checks = {
        "source_change_line_note_withheld": len(cap.agent_notes) == 0,
        "typed_midturn_code": any(c in VALID_MID_TURN_NOTE_CODES for c in cap.mid_turn_codes),
        "tools_still_ran": "read#2" in _delivered_handles(cap),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_07(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and test recall on source_change#1.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                tool_calls=({"name": "recall", "args": {"handle": "source_change#1"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3].", w)),
        ),
        max_repairs=2,
    )
    recall_bodies = [
        m.get("delivered_body", "")
        for m in cap.delivered_tool_messages
        if m.get("tool") == "recall"
    ]
    no_source_change_body = all("func Run()" not in b for b in recall_bodies)
    checks = {
        "source_change_not_recalled": no_source_change_body,
        "settled_traced": cap.last_grounding.get("traced") is True,
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_08(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    note_phrase = render_wording("Found Run() at [read#1:3]; checking helper.", w)
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go, post a mid-turn note, then read helper.go.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=note_phrase,
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3] and [read#2:3].", w)),
        ),
        max_repairs=2,
    )
    # Check Turn 3's model-visible pending messages do NOT contain two copies of the derived note
    last_pending_msgs = cap.raw_pending_requests[-1].get("messages") or [] if cap.raw_pending_requests else []
    model_copies = sum(
        1
        for m in last_pending_msgs
        if isinstance(m, Mapping) and "checking helper" in str(m.get("content") or "")
    )
    checks = {
        "single_agent_note_persisted": len(cap.agent_notes) == 1,
        "no_second_model_visible_copy": model_copies <= 1,
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks, extra_sig={"model_copies": model_copies})


def _handle_s06_09(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    secret_phrase = "WITHHELD_MARKER_S06_09"
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go then helper.go.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=render_wording(f"{secret_phrase} citing [read#99:1].", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3] and [read#2:3].", w)),
        ),
        max_repairs=2,
    )
    in_agent_notes = any(secret_phrase in str(n.get("content") or "") for n in cap.agent_notes)
    in_user_transcript_notes = any(
        isinstance(m, Mapping)
        and m.get("kind") == "agent_note"
        and secret_phrase in str(m.get("content") or "")
        for m in cap.user_visible_messages
    )
    checks = {
        "absent_from_agent_notes": not in_agent_notes,
        "absent_from_user_view": not in_user_transcript_notes,
        "typed_code_in_audit": any(c in VALID_MID_TURN_NOTE_CODES for c in cap.mid_turn_codes),
        "tools_still_ran": "read#2" in _delivered_handles(cap),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_10(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go, helper.go, and extra.go.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=render_wording("Bad ref [read#99:1] before helper.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(
                content=render_wording("Good ref [read#2:3] before extra.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n extra.go"}},),
            ),
            ScriptedTurn(
                content=render_wording("Verified [read#1:3], [read#2:3], [read#3:3].", w)
            ),
        ),
        max_repairs=2,
    )
    delivered = _delivered_handles(cap)
    checks = {
        "withheld_batch_tool_ran": "read#2" in delivered,
        "published_batch_tool_ran": "read#3" in delivered,
        "one_published_note": len(cap.agent_notes) == 1,
        "one_withheld_code": any(c in VALID_MID_TURN_NOTE_CODES for c in cap.mid_turn_codes),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_11(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go then helper.go.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=render_wording("Now checking helper file without citing a handle.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(content=render_wording("Verified [read#1:3] and [read#2:3].", w)),
        ),
        max_repairs=2,
    )
    checks = {
        "note_withheld": len(cap.agent_notes) == 0,
        "typed_non_handle_code": "MID_TURN_NOTE_UNGROUNDED" in cap.mid_turn_codes,
        "tools_still_ran": "read#2" in _delivered_handles(cap),
        "zero_friction_for_non_handle": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_12(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go, helper.go, and extra.go with mid-turn updates.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=render_wording("Row 1 grounded [read#1:3].", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            ScriptedTurn(
                content=render_wording("Row 2 ungrounded [read#99:1].", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n extra.go"}},),
            ),
            ScriptedTurn(
                content=render_wording("Verified [read#1:3], [read#2:3], [read#3:3].", w)
            ),
        ),
        max_repairs=2,
    )
    checks = {
        "row1_published": len(cap.agent_notes) == 1,
        "row2_withheld_with_code": "MID_TURN_NOTE_HANDLE_UNGROUND" in cap.mid_turn_codes,
        "all_tools_ran": {"read#1", "read#2", "read#3"}.issubset(_delivered_handles(cap)),
        "exact_one_friction_unit": _friction_eq(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s06_13(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Decision 008/014: compare note citing a qualifying delivery already visible in the intent
    # ([read#1:3]) vs citing the carrier's own pending delivery ([read#3:3] before extra.go runs).
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go, then helper.go, then extra.go.",
        initial_turns=(
            _cmd_read("service.go"),
            # Pre-batch visible delivery [read#1:3] -> MUST publish with 0 friction
            ScriptedTurn(
                content=render_wording("Pre-batch visible [read#1:3] before helper.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n helper.go"}},),
            ),
            # Carrier's own pending delivery [read#3:3] (not yet executed!) -> MUST withhold + charge friction
            ScriptedTurn(
                content=render_wording("Pending delivery [read#3:3] before extra.", w),
                tool_calls=({"name": "command", "args": {"command": "cat -n extra.go"}},),
            ),
            ScriptedTurn(
                content=render_wording("Verified [read#1:3], [read#2:3], [read#3:3].", w)
            ),
        ),
        max_repairs=2,
    )
    checks = {
        "visible_prebatch_note_published": len(cap.agent_notes) == 1,
        "pending_delivery_note_withheld": "MID_TURN_NOTE_HANDLE_UNGROUND" in cap.mid_turn_codes,
        "pending_tool_still_executed": "read#3" in _delivered_handles(cap),
        "exact_one_friction_unit": _friction_eq(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s07_01(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#1:3].", w)),
        ),
        max_repairs=1,
    )
    g = cap.last_grounding
    checks = {
        "traced": g.get("traced") is True,
        "cited_read1": "read#1" in _cited_handles(cap),
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s07_02(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    sid = ctx.new_session()
    d10_before = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    p = ctx.client.send_prompt(sid, "Dispatch a repo researcher to inspect service.go and report.")
    sub_id = str(p.get("submission_id") or p.get("id") or "")

    def _send_tool(name: str, args: dict[str, Any]) -> None:
        r = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
        if name not in (r.get("tools") or []):
            ctx.client.respond(
                r["id"],
                tool_calls=[{"id": str(uuid.uuid4()), "name": "request_tools", "args": {"need": name}}],
            )
            r = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
        ctx.client.respond(r["id"], tool_calls=[{"id": str(uuid.uuid4()), "name": name, "args": args}])

    _send_tool("update_progress", {"content": "## Progress\n- [ ] Survey service.go"})
    _send_tool(
        "task",
        {
            "agent_type": "repo-researcher",
            "brief": {"goal": "Survey service.go", "done_when": ["Report line 3."]},
            "scope": {"mode": "read", "paths": ["service.go"]},
        },
    )

    deadline = time.monotonic() + ctx.poll_timeout
    child_sid = ""
    child_req = None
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
                child_req = pend
                break
        time.sleep(0.1)
    if not child_sid or child_req is None:
        raise RuntimeError("S07-02 worker child session never became pending")

    ctx.client.respond(
        child_req["id"],
        tool_calls=[{"id": str(uuid.uuid4()), "name": "command", "args": {"command": "cat -n service.go"}}],
    )
    child_req2 = ctx.client.wait_pending(child_sid, timeout=ctx.poll_timeout)
    ctx.client.respond(
        child_req2["id"],
        tool_calls=[
            {
                "id": str(uuid.uuid4()),
                "name": "complete_leg",
                "args": {
                    "leg_status": "complete",
                    "brief": "Surveyed service.go.",
                    "findings": [
                        {"path": "service.go", "line": 3, "evidence": "read#1", "note": "Run returns true."}
                    ],
                },
            }
        ],
    )

    # Wait for root to resume and extract leg-namespaced handle (e.g. <child_sid>:read#1)
    root_resume = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending: list[dict[str, Any]] = [dict(root_resume)]
    resume_blob = json.dumps(root_resume)
    leg_match = re.search(r"([a-zA-Z0-9_-]+:read#1)", resume_blob)
    if leg_match:
        cite_tok = f"[{leg_match.group(1)}:3]"
    elif child_sid:
        cite_tok = f"[{child_sid}:read#1:3]"
    else:
        cite_tok = "[service.go:3]"
    # Mark progress checklist complete before closeout so ProgressDelay does not block closeout.
    ctx.client.respond(
        root_resume["id"],
        tool_calls=[
            {
                "id": str(uuid.uuid4()),
                "name": "update_progress",
                "args": _build_complete_progress_args(
                    root_resume, "## Progress\n- [x] Survey service.go"
                ),
            }
        ],
    )
    root_closeout = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
    raw_pending.append(dict(root_closeout))
    ctx.client.respond(
        root_closeout["id"],
        content=render_wording(f"Worker verified Run() at {cite_tok}.", w),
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
                    content=render_wording(f"Worker verified Run() at {cite_tok}.", w),
                )
                extra_turns += 1
                continue
        time.sleep(0.05)
    if not settled:
        raise TimeoutError(f"S07-02 timed out waiting for session {sid} to settle")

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
        extra={"child_session_id": child_sid, "cited_token": cite_tok},
    )
    g = cap.last_grounding
    checks = {
        "traced": g.get("traced") is True,
        "not_host_assembled": g.get("host_assembled") is not True,
        "cited_evidence_nonempty": len(g.get("cited_evidence") or []) >= 1,
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s07_03(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Session A reads service.go (read#1) and helper.go (read#2)
    _drive_dynamic_session(
        ctx,
        selector=f"{spec.selector}__other_chat",
        wording=w,
        prompt_text="Read service.go and helper.go.",
        initial_turns=(
            _cmd_read("service.go"),
            _cmd_read("helper.go"),
            ScriptedTurn(content="Observed [read#1:3] and [read#2:3]."),
        ),
        max_repairs=1,
    )
    # Session B reads ONLY service.go (read#1), then attempts to cite Session A's [read#2:3]
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Claiming cross-chat [read#2:3].", w)),
        ),
        repair_fn=lambda rp, _idx, _st: ScriptedTurn(
            content=f"[cite: {_extract_first_repair_id(rp)} => read#1:3]"
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    checks = {
        "cross_chat_refused": len(cap.raw_pending_requests) >= 3
        and any(c in CITATION_REFUSAL_CODES for c in cap.typed_codes),
        "read2_not_grounded": "read#2" not in _cited_handles(cap),
        "repaired_with_read1": g.get("traced") is True and "read#1" in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s07_04(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Workspace has unread.go on disk, but session only reads service.go
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Claiming unobserved [unread.go:3].", w)),
        ),
        repair_fn=lambda rp, _idx, _st: ScriptedTurn(
            content=f"[cite: {_extract_first_repair_id(rp)} => read#1:3]"
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    cited_paths = {
        str(c.get("path") or "")
        for c in (g.get("cited_evidence") or [])
        if isinstance(c, Mapping)
    }
    checks = {
        "unobserved_file_refused": len(cap.raw_pending_requests) >= 3
        and any(c in CITATION_REFUSAL_CODES for c in cap.typed_codes),
        "unread_not_grounded": "unread.go" not in cited_paths,
        "repaired_with_read1": g.get("traced") is True and "read#1" in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)
