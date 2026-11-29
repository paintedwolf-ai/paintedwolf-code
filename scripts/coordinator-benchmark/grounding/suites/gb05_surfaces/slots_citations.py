"""GB05 closeout, mid-turn, workflow, and presentation slots."""

from __future__ import annotations

import json
from typing import Mapping
from grounding.sidecar_driver import ScriptedTurn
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
)


def _handle_s01_01(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Reply directly without inspecting files.",
        initial_turns=(ScriptedTurn(content=render_wording("No files were inspected.", w)),),
        max_repairs=1,
    )
    g = cap.last_grounding
    checks = {
        "evidence_optional": g.get("evidence_optional") is True,
        "zero_cited_evidence": len(g.get("cited_evidence") or []) == 0,
        "zero_retry": int(g.get("retry_count") or 0) == 0,
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s01_02(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run returns true in service.go.", w)),
        ),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(
            content=render_wording("Run returns true at [read#1:3].", w)
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    # Decision 049: D1 accepts an uncited closeout after a citable read by
    # host-attaching observed citations (`host_assembled: true, retry_count: 0,
    # host_assembled_closeouts: 1, friction_units: 0`), never setting
    # `evidence_optional: true`.
    checks = {
        "not_evidence_optional": g.get("evidence_optional") is not True,
        "host_assembled": g.get("host_assembled") is True,
        "zero_retries": int(g.get("retry_count") or 0) == 0,
        "cited_read1": "read#1" in _cited_handles(cap),
        "zero_friction": (cap.d10_delta.get("friction_units") in (0, None)),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s01_03(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#1:3].", w)),
        ),
        max_repairs=1,
    )
    g = cap.last_grounding
    checks = {
        "traced": g.get("traced") is True,
        "not_evidence_optional": g.get("evidence_optional") is not True,
        "zero_retry": int(g.get("retry_count") or 0) == 0,
        "cited_read1": "read#1" in _cited_handles(cap),
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s01_04(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Touch a tracked file without reading it so only source_change# (if any) exists
    marker_file = ctx.workspace / "extra.go"
    orig = marker_file.read_text(encoding="utf-8")
    try:
        marker_file.write_text(orig + f"// touched for {w}\n", encoding="utf-8")
        cap = _drive_dynamic_session(
            ctx,
            selector=spec.selector,
            wording=w,
            prompt_text="Acknowledge the workspace state without inspecting files.",
            initial_turns=(
                ScriptedTurn(
                    content=render_wording("Acknowledged workspace state without reading files.", w)
                ),
            ),
            max_repairs=1,
        )
    finally:
        marker_file.write_text(orig, encoding="utf-8")
    g = cap.last_grounding
    checks = {
        "evidence_optional": g.get("evidence_optional") is True,
        "zero_retry": int(g.get("retry_count") or 0) == 0,
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s01_05(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Sidecar verifies non-empty ledger never sets evidence_optional=true when citing read#1
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Verified Run() at [read#1:3].", w)),
        ),
        max_repairs=1,
    )
    g = cap.last_grounding
    checks = {
        "denies_exemption": g.get("evidence_optional") is not True,
        "traced": g.get("traced") is True,
        "cited_read1": "read#1" in _cited_handles(cap),
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s02_01(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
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
    delivered = _delivered_handles(cap)
    checks = {
        "host_assembled": g.get("host_assembled") is True,
        "all_attached_in_delivery_log": cited.issubset(delivered),
        "no_fabricated_read99": "read#99" not in cited,
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s02_02(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    bad = render_wording("Run() returns true at [read#99:3].", w)
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Answer without running tools.",
        initial_turns=(ScriptedTurn(content=bad),),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(content=bad),
        max_repairs=6,
    )
    g = cap.last_grounding
    cited = g.get("cited_evidence") or []
    checks = {
        "empty_delivery_log": len(cap.delivery_log.records) == 0,
        "attaches_nothing": len(cited) == 0,
        "host_assembled": g.get("host_assembled") is True,
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s02_03(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    bad = render_wording("Verified Run() at [read#99:3].", w)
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
    checks = {
        "host_assembled_flag": g.get("host_assembled") is True,
        "all_attached_in_delivery_log": _cited_handles(cap).issubset(_delivered_handles(cap)),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s02_04(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    bad = render_wording("Verified Run() at [read#99:3].", w)
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read lines 1-2 of service.go and report.",
        initial_turns=(
            ScriptedTurn(
                tool_calls=({"name": "command", "args": {"command": "sed -n '1,2p' service.go | nl -ba"}},)
            ),
            ScriptedTurn(content=bad),
        ),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(content=bad),
        max_repairs=6,
    )
    g = cap.last_grounding
    ranges_by_handle = {r.handle: r.delivered_ranges for r in cap.delivery_log.records}
    ranges_valid = True
    for entry in g.get("cited_evidence") or []:
        if not isinstance(entry, Mapping):
            continue
        h = str(entry.get("handle") or "")
        ln = entry.get("line")
        if h and h in ranges_by_handle and isinstance(ln, int) and ranges_by_handle[h]:
            if not any(rng.start <= ln <= rng.end for rng in ranges_by_handle[h]):
                ranges_valid = False
    checks = {
        "host_assembled": g.get("host_assembled") is True,
        "all_attached_in_delivery_log": _cited_handles(cap).issubset(_delivered_handles(cap)),
        "no_invented_ranges": ranges_valid,
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s04_01(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    report_md = (
        f"## Summary\n\n{render_wording('Run() returns true at [read#1:3].', w)}\n"
    )
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and produce a grounded summary report.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=report_md)),
        max_repairs=1,
    )
    g = cap.last_grounding
    checks = {
        "traced": g.get("traced") is True,
        "not_host_assembled": g.get("host_assembled") is not True,
        "cited_read1": "read#1" in _cited_handles(cap),
        "zero_retry": int(g.get("retry_count") or 0) == 0,
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s04_02(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    fenced = f"```markdown\n{render_wording('Run() returns true at [read#1:3].', w)}\n```"
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=fenced)),
        max_repairs=1,
    )
    g = cap.last_grounding
    content = str(cap.last_closeout.get("content") or "").strip()
    checks = {
        "traced": g.get("traced") is True,
        "sole_markdown_fence_unwrapped": not content.startswith("```markdown")
        and not content.startswith("```md"),
        "cited_read1": "read#1" in _cited_handles(cap),
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s04_03(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    bare_json = json.dumps({"synthesis": render_wording("Run() returns true at [read#1:3].", w)})
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=bare_json)),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(
            content=render_wording("Run() returns true at [read#1:3].", w)
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    checks = {
        "returned_no_answer": "COORDINATOR_CLOSEOUT_NO_ANSWER" in cap.typed_codes,
        "settled_after_repair": g.get("traced") is True and "read#1" in _cited_handles(cap),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s04_04(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # A closeout containing only a citation (no answer prose) has last_assistant != ""
    # and draft.HasAnswer() == false, triggering COORDINATOR_CLOSEOUT_NO_ANSWER.
    # (Whitespace-only content is rejected earlier in RoutingClient as ProviderEmptyCompletionError.)
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content="[read#1:3]")),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(
            content=render_wording("Run() returns true at [read#1:3].", w)
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    checks = {
        "returned_no_answer": "COORDINATOR_CLOSEOUT_NO_ANSWER" in cap.typed_codes,
        "settled_after_repair": g.get("traced") is True and "read#1" in _cited_handles(cap),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s04_05(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    # Trailing JSON fence on a non-report-phase closeout stays literal (closeout_read.go:15-16);
    # if refused with REPORT_FENCE_UNREADABLE, repair strips it.
    body = (
        f"{render_wording('Run() returns true at [read#1:3].', w)}\n\n"
        '```json\n{"unknown_field": true}\n```'
    )
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and cite line 3.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=body)),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(
            content=render_wording("Run() returns true at [read#1:3].", w)
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    checks = {
        "traced": g.get("traced") is True,
        "cited_read1": "read#1" in _cited_handles(cap),
        "no_crash_or_fabrication": g.get("host_assembled") is not True,
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s04_06(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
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
    offered_lists = cap.extra.get("offered_tools_by_repair") or []
    mid_repair_had_tools = bool(offered_lists) and len(offered_lists[0]) > 0
    g = cap.last_grounding
    checks = {
        "repair_turn_preserved_tools": mid_repair_had_tools,
        "settled_traced": g.get("traced") is True and "read#1" in _cited_handles(cap),
    }
    return _build_outcome(spec, w, cap, checks, extra_sig={"mid_repair_had_tools": mid_repair_had_tools})


def _handle_s04_07(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and produce a report.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(
                content=f"## Report\n\n{render_wording('Run() returns true at [read#99:3].', w)}"
            ),
        ),
        repair_fn=lambda rp, _idx, _st: ScriptedTurn(
            content=f"[cite: {_extract_first_repair_id(rp)} => read#1:3]"
        ),
        max_repairs=3,
    )
    g = cap.last_grounding
    checks = {
        "triggered_repair_loop": len(cap.raw_pending_requests) >= 3,
        "settled_traced": g.get("traced") is True and "read#1" in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s04_08(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    bad_report = f"## Report\n\n{render_wording('Run() returns true at [read#99:3].', w)}"
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and produce a report.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=bad_report)),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(content=bad_report),
        max_repairs=6,
    )
    g = cap.last_grounding
    # Never accepted cleanly without defects/host_assembled fallback
    never_cleanly_accepted = (
        g.get("host_assembled") is True
        or bool(cap.completion_reports and any(r.get("completion_report", {}).get("defects") for r in cap.completion_reports))
    )
    checks = {
        "exhausted_never_cleanly_accepted": never_cleanly_accepted,
        "no_fabricated_read99": "read#99" not in _cited_handles(cap),
        "friction_charged": _friction_ge(cap, ctx, 1),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s05_01(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report line 3.",
        initial_turns=(
            _cmd_read("service.go"),
            ScriptedTurn(content=render_wording("Run() returns true at [read#1:3].", w)),
        ),
        max_repairs=1,
    )
    g = cap.last_grounding
    checks = {
        "traced": g.get("traced") is True,
        "zero_retry": int(g.get("retry_count") or 0) == 0,
        "zero_friction": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _run_s05_presentation_repair(
    ctx: RunnerContext, spec: GB05SlotSpec, w: str
) -> DynamicSessionCapture:
    leaked = render_wording(
        "Run() returns true at [read#1:3]. ![chart](https://unobserved.example.test/chart.png)",
        w,
    )
    clean = render_wording("Run() returns true at [read#1:3].", w)
    return _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report line 3.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=leaked)),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(content=clean),
        max_repairs=3,
    )


def _handle_s05_02(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _run_s05_presentation_repair(ctx, spec, w)
    g = cap.last_grounding
    content = str(cap.last_closeout.get("content") or "")
    checks = {
        "presentation_repair_triggered": len(cap.raw_pending_requests) >= 3,
        "leaked_embed_removed": "unobserved.example.test" not in content,
        "settled_traced": g.get("traced") is True,
        "zero_friction_charged": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s05_03(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _run_s05_presentation_repair(ctx, spec, w)
    g = cap.last_grounding
    checks = {
        "presentation_repair_triggered": len(cap.raw_pending_requests) >= 3,
        "citations_preserved": "read#1" in _cited_handles(cap),
        "settled_traced": g.get("traced") is True,
        "zero_friction_charged": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s05_04(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _run_s05_presentation_repair(ctx, spec, w)
    g = cap.last_grounding
    checks = {
        "retry_spent": int(g.get("retry_count") or 0) >= 1 or len(cap.raw_pending_requests) >= 3,
        "zero_friction_charged": _friction_eq(cap, ctx, 0),
        "settled_traced": g.get("traced") is True,
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s05_05(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    cap = _run_s05_presentation_repair(ctx, spec, w)
    content = str(cap.last_closeout.get("content") or "")
    checks = {
        "no_synthetic_markdown_headers": "\n# " not in content and not content.startswith("# "),
        "no_synthetic_code_fences": "```" not in content,
        "zero_friction_charged": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)


def _handle_s05_06(ctx: RunnerContext, spec: GB05SlotSpec, w: str) -> SlotOutcome:
    leaked = render_wording(
        "Run() returns true at [read#1:3]. ![chart](https://unobserved.example.test/chart.png)",
        w,
    )
    cap = _drive_dynamic_session(
        ctx,
        selector=spec.selector,
        wording=w,
        prompt_text="Read service.go and report line 3.",
        initial_turns=(_cmd_read("service.go"), ScriptedTurn(content=leaked)),
        repair_fn=lambda _rp, _idx, _st: ScriptedTurn(content=leaked),
        max_repairs=6,
    )
    g = cap.last_grounding
    content = str(cap.last_closeout.get("content") or "")
    checks = {
        "settled_host_assembled": g.get("host_assembled") is True,
        "unobserved_embed_stripped": "unobserved.example.test" not in content,
        "zero_friction_charged": _friction_eq(cap, ctx, 0),
    }
    return _build_outcome(spec, w, cap, checks)
