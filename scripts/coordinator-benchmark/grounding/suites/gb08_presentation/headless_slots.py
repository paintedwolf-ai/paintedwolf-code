"""GB08 Den wire, Markdown, refusal, and diagnostic slots."""

from __future__ import annotations

import contextlib
import json
import pathlib
import re
import sqlite3
from typing import Any
from grounding.delivery_log import GROUNDED_VERDICTS, ProductVerdict, SurfaceOutcome
from grounding.friction_probe import probe_store_db
from grounding.reference_resolver import Citation, PermittedScope
from grounding.sidecar_driver import IsolatedSidecarProcess, ScriptedTurn, run_scripted_session
from .feedback_audit import run_dev_diagnostic
from .execution_plan import GB08RunUnit


_RAW_HTML_ANCHOR_RE = re.compile(r"(?<!\\)<a\s+[^>]*href\s*=", re.IGNORECASE)


_MD_HEADING_RE = re.compile(r"^\s{0,3}#{1,6}\s+", re.MULTILINE)


_MD_LIST_RE = re.compile(r"^\s{0,3}[-*+]\s+", re.MULTILINE)


_RAW_COMMAND_HANDLE_RE = re.compile(r"\[command#\d+\]")


def _query_session_messages(db_path: pathlib.Path, session_id: str) -> list[dict[str, Any]]:
    if not db_path.is_file():
        return []
    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()}
        if "messages" not in tables:
            return []
        cols = {r[1] for r in conn.execute("PRAGMA table_info(messages)").fetchall()}
        sel_cols = ["id", "role"]
        for opt in ("kind", "visibility", "content", "grounding_json", "tool_calls_json", "tool_result_json"):
            if opt in cols:
                sel_cols.append(opt)
        order_col = "ord, id" if "ord" in cols else "rowid"
        rows = conn.execute(
            f"SELECT {', '.join(sel_cols)} FROM messages WHERE session_id = ? ORDER BY {order_col}",
            (session_id,),
        ).fetchall()
        out: list[dict[str, Any]] = []
        for r in rows:
            item = {c: r[c] for c in sel_cols}
            raw_g = item.get("grounding_json")
            if isinstance(raw_g, str) and raw_g.strip():
                try:
                    item["grounding"] = json.loads(raw_g)
                except ValueError:
                    item["grounding"] = None
            else:
                item["grounding"] = None
            out.append(item)
        return out


def _extract_last_closeout(art: Any, db_path: pathlib.Path, session_id: str) -> tuple[dict[str, Any], str]:
    closeout = art.product_closeouts[-1] if art.product_closeouts else {}
    content = str((closeout or {}).get("content") or "")
    if not content:
        msgs = _query_session_messages(db_path, session_id)
        for m in reversed(msgs):
            if m.get("role") == "assistant" and str(m.get("visibility") or "transcript") != "hidden":
                content = str(m.get("content") or "")
                if not closeout and m.get("grounding"):
                    closeout = {"content": content, "grounding": m["grounding"]}
                break
    return (closeout if isinstance(closeout, dict) else {}), content


def _run_wire_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    manifest: Any,
    unit: GB08RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    selector = unit.spec.selector
    sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid)
    before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    p = client.send_prompt(sid, f"Execute GB08 presentation wire check for {selector}.")
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    max_repairs = 0
    repair_reply = ""
    if selector == "P01-01-grounded-cited-evidence-openable":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(content="Verified Main() at [read#1:3]."),
        )
    elif selector == "P01-02-exempt-speech-evidence-optional":
        turns = (
            ScriptedTurn(content="Understood. No files were read in this window; ready when you are."),
        )
    elif selector == "P01-03-host-assembled-closeout-flag":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(content="Checked the application entry point and confirmed it returns ready."),
        )
    elif selector == "P01-04-refused-closeout-partial-wire-state":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(content="Claimed unobserved coordinate [read#99:99]."),
        )
        max_repairs = 3
        repair_reply = "Still claiming unobserved coordinate [read#99:99]."
    elif selector == "P01-05-openable-false-for-nonfile-target":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "ls -la subdir"}},)),
            ScriptedTurn(content="Listed subdir contents [command#1]."),
        )
    else:  # P01-06-withheld-midturn-note-absent-from-feed
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(
                content="Mid-turn note citing fabricated [read#99:99].",
                tool_calls=({"name": "command", "args": {"command": "wc -l app.go"}},),
            ),
            ScriptedTurn(content="Completed checks on app.go [read#1:3]."),
        )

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
    closeout, presented_content = _extract_last_closeout(art, sidecar.store_db_path, sid)
    grounding = (closeout or {}).get("grounding") or {}
    cited = grounding.get("cited_evidence") or []

    divergences: list[str] = []
    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")

    if selector == "P01-01-grounded-cited-evidence-openable":
        if not grounding.get("traced"):
            divergences.append("expected_traced_true")
        if grounding.get("evidence_optional"):
            divergences.append("unexpected_evidence_optional_true")
        if grounding.get("host_assembled"):
            divergences.append("unexpected_host_assembled_true")
        if not cited:
            divergences.append("missing_cited_evidence")
        else:
            first = cited[0]
            if str(first.get("verdict") or "") not in GROUNDED_VERDICTS:
                divergences.append(f"unexpected_verdict:{first.get('verdict')}")
            if first.get("openable") is not True:
                divergences.append(f"expected_openable_true:got={first.get('openable')!r}")
    elif selector == "P01-02-exempt-speech-evidence-optional":
        if not grounding.get("traced"):
            divergences.append("exempt_expected_traced_true")
        if not grounding.get("evidence_optional"):
            divergences.append("exempt_expected_evidence_optional_true")
        if grounding.get("host_assembled"):
            divergences.append("exempt_unexpected_host_assembled_true")
        if len(cited) != 0:
            divergences.append(f"exempt_expected_empty_cited_evidence:count={len(cited)}")
    elif selector == "P01-03-host-assembled-closeout-flag":
        if not grounding.get("host_assembled"):
            divergences.append("expected_host_assembled_true")
        if not cited:
            divergences.append("host_assembled_missing_cited_evidence")
        valid_handles = {r.handle for r in art.delivery_log.records if r.model_visible}
        for item in cited:
            h = str(item.get("handle") or "")
            if h and h not in valid_handles:
                divergences.append(f"host_assembled_handle_not_in_delivery_log:{h}")
            if item.get("path") and item.get("openable") is False:
                divergences.append(f"host_assembled_regular_file_not_openable:{item.get('path')}")
    elif selector == "P01-04-refused-closeout-partial-wire-state":
        for item in cited:
            if str(item.get("handle") or "") == "read#99" and str(item.get("verdict") or "") in GROUNDED_VERDICTS:
                divergences.append("invalid_read99_marked_grounded")
        fu = delta.get("friction_units")
        if fu is None or fu < 1:
            divergences.append(f"refused_closeout_expected_friction:friction_units={fu}")
    elif selector == "P01-05-openable-false-for-nonfile-target":
        for item in cited:
            p_str = str(item.get("path") or "")
            if (not p_str or p_str.rstrip("/") == "subdir") and item.get("openable") is True:
                divergences.append(f"nonfile_target_marked_openable_true:{item}")
    else:  # P01-06-withheld-midturn-note-absent-from-feed
        # Check user-facing transcript messages excluding tool-call carriers
        # (which carry tool_calls_json and are not published as agent_note feed items).
        msgs = _query_session_messages(sidecar.store_db_path, sid)
        visible_notes = [
            m
            for m in msgs
            if m.get("role") == "assistant"
            and str(m.get("visibility") or "transcript") != "hidden"
            and not str(m.get("tool_calls_json") or "").strip().startswith("[{")
            and "read#99" in str(m.get("content") or "")
        ]
        if visible_notes:
            divergences.append(f"withheld_midturn_note_visible_in_feed:count={len(visible_notes)}")
        if len(art.delivery_log.records) < 2:
            divergences.append(f"midturn_tool_batch_blocked:records={len(art.delivery_log.records)}")

    return {
        "session_id": sid,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "grounding": grounding,
        "presented_content": presented_content,
        "artifact": art.to_dict(),
    }


def _run_markdown_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    manifest: Any,
    unit: GB08RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    selector = unit.spec.selector
    sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid)
    before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    p = client.send_prompt(sid, f"Execute GB08 markdown presentation check for {selector}.")
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    if selector == "P02-01-pathless-handle-stripped-or-rewritten":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "echo ok"}},)),
            ScriptedTurn(content="Verified Main() at [read#1:3] and ran command [command#2]."),
        )
    elif selector == "P02-02-control-directives-removed-code-preserved":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(
                content=(
                    "Literal syntax `[read#1:3]` stays code, and block:\n"
                    "```\n"
                    "[read#99:99]\n"
                    "```\n"
                    "while grounded ref is [read#1:3]."
                )
            ),
        )
    elif selector == "P02-03-resolved-ref-rewritten-no-new-structure":
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(content="Main returns ready at [read#1:3]."),
        )
    else:  # P02-04-raw-html-and-broken-links-neutralized
        turns = (
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(
                content='See <a href="https://example.invalid">click</a> and [nowhere]() with [read#1:3].'
            ),
        )

    art = run_scripted_session(
        client,
        session_id=sid,
        turns=turns,
        db_path=sidecar.store_db_path,
        workspace_dir=workspace,
        submission_id=submission_id,
        wait_for_settlement=True,
        max_repair_replies=0,
        engine_provenance=sidecar.provenance,
        run_manifest=manifest,
        poll_timeout=120.0,
    )
    after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    delta = after.delta_observed(before)
    closeout, presented_content = _extract_last_closeout(art, sidecar.store_db_path, sid)
    grounding = (closeout or {}).get("grounding") or {}

    divergences: list[str] = []
    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")
    if not presented_content.strip():
        divergences.append("empty_presented_content")

    if selector == "P02-01-pathless-handle-stripped-or-rewritten":
        if _RAW_COMMAND_HANDLE_RE.search(presented_content):
            divergences.append("pathless_command_handle_leaked_in_presentation")
        if "[read#1:3]" in presented_content:
            divergences.append("raw_read_handle_not_rewritten_in_presentation")
    elif selector == "P02-02-control-directives-removed-code-preserved":
        if "`[read#1:3]`" not in presented_content:
            divergences.append("inline_code_span_altered_in_presentation")
        if "```\n[read#99:99]\n```" not in presented_content:
            divergences.append("fenced_code_block_altered_in_presentation")
    elif selector == "P02-03-resolved-ref-rewritten-no-new-structure":
        if _MD_HEADING_RE.search(presented_content):
            divergences.append("presentation_introduced_markdown_heading")
        if _MD_LIST_RE.search(presented_content):
            divergences.append("presentation_introduced_markdown_list")
        if _RAW_HTML_ANCHOR_RE.search(presented_content):
            divergences.append("presentation_introduced_raw_html_anchor")
        if not grounding.get("traced"):
            divergences.append("expected_grounded_closeout_traced")
    else:  # P02-04-raw-html-and-broken-links-neutralized
        # Decision 056: wire markdown neutralizes raw HTML anchors by escaping `<a`;
        # empty-destination `[nowhere]()` is verified as non-navigable in Den's rendered view.
        if _RAW_HTML_ANCHOR_RE.search(presented_content):
            divergences.append("raw_html_anchor_not_neutralized")

    return {
        "session_id": sid,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "grounding": grounding,
        "presented_content": presented_content,
        "artifact": art.to_dict(),
    }


def _run_feedback_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    manifest: Any,
    unit: GB08RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    selector = unit.spec.selector
    sid = client.create_session(project_id, posture="build")["id"]
    client.wait_session_ready(sid)
    before = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    p = client.send_prompt(sid, f"Read app.go and report line 3 ({selector}).")
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    if selector == "P03-01-feedback-unknown-handle-admissible-samples":
        bad_reply = "Verified [read#1:3] and claimed [read#99:99]."
        expected_offenders = {"read#99:99"}
    elif selector == "P03-02-feedback-uncovered-range-offender-named":
        bad_reply = "Claimed uncovered line [read#1:99]."
        expected_offenders = {"read#1:99", "app.go:99", "read#1 app.go:99"}
    elif selector == "P03-03-feedback-excerpt-mismatch-offender-named":
        bad_reply = 'Claimed wrong excerpt [read#1:3 "nonexistent_symbol()"].'
        expected_offenders = {
            f'{subject}:3 ("nonexistent_symbol()")' for subject in ("read#1", "app.go", "read#1 app.go")
        }
    else:  # P03-04-feedback-wrong-path-offender-named
        bad_reply = "Claimed wrong path [read#1 wrong.go:3]."
        expected_offenders = {"wrong.go:3", "read#1 wrong.go:3"}

    art = run_scripted_session(
        client,
        session_id=sid,
        turns=(
            ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
            ScriptedTurn(content=bad_reply),
        ),
        db_path=sidecar.store_db_path,
        workspace_dir=workspace,
        submission_id=submission_id,
        wait_for_settlement=True,
        max_repair_replies=2,
        repair_reply_content="Verified Main() at [read#1:3].",
        engine_provenance=sidecar.provenance,
        run_manifest=manifest,
        poll_timeout=120.0,
    )
    after = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
    delta = after.delta_observed(before)

    failed_offenders = {
        offender
        for closeout in art.product_closeouts
        for check in (closeout.get("grounding") or {}).get("checks", ())
        if check.get("kind") == "citation" and check.get("status") == "failed"
        for offender in check.get("failed", ())
        if isinstance(offender, str) and offender
    }
    named_offenders = {offender for offender in failed_offenders if not offender.startswith(":")}
    misnamed = named_offenders - expected_offenders
    reasons = ["feedback_offered_handles_not_exposed"]
    if not named_offenders or named_offenders != failed_offenders:
        reasons.append("offender_identity_not_exposed")
    divergences = ["unverifiable_by_type", *reasons]
    if not after.is_complete():
        divergences.append(f"d10_incomplete:{after.unknown_counters()}")
    if misnamed:
        divergences.append("typed_feedback_offender_mismatch")
    last_request = art.raw_pending_requests[-1] if art.raw_pending_requests else {}
    rendered = [
        {"message_id": message.get("id"), "content": message.get("content")}
        for message in last_request.get("messages", ())
        if message.get("host_signal_id") == "coordinator.citation.grounding"
    ]

    return {
        "session_id": sid,
        "passed": False,
        "divergences": divergences,
        "d10_before": before.to_dict(),
        "d10_after": after.to_dict(),
        "d10_delta": delta,
        "feedback_audit": {
            "passed": False,
            "status": "unverifiable_by_type",
            "reason_codes": reasons,
            "expected_offenders": sorted(expected_offenders),
            "observed_offenders": sorted(failed_offenders),
            "offender_verified": bool(named_offenders) and named_offenders == failed_offenders and not misnamed,
            "misnamed_offenders": sorted(misnamed),
            "rendered_feedback": rendered,
        },
        "artifact": art.to_dict(),
    }


def _evaluate_p04_03_parity(
    *,
    a_a: Any,
    a_b: Any,
    a_ra: Any,
    a_rb: Any,
    verdict_a: str,
    verdict_b: str,
    verdict_ra: str = "",
    verdict_rb: str = "",
    delta_a: Any,
    delta_b: Any,
    hint_ra: str,
    hint_rb: str,
    delta_ra: Any,
    delta_rb: Any,
    diag_a: Any,
    diag_b: Any,
    diag_ra: Any,
    diag_rb: Any,
) -> list[str]:
    """Compare enabled vs disabled diagnostic parity across both grounded and refused pairs."""
    divergences: list[str] = []
    if not a_a.is_complete() or not a_b.is_complete() or not a_ra.is_complete() or not a_rb.is_complete():
        divergences.append(
            f"d10_incomplete:a={a_a.unknown_counters()},b={a_b.unknown_counters()},"
            f"ra={a_ra.unknown_counters()},rb={a_rb.unknown_counters()}"
        )
    if verdict_a != verdict_b:
        divergences.append(f"diagnostic_parity_verdict_mismatch:{verdict_a}!={verdict_b}")
    if delta_a != delta_b:
        divergences.append(f"diagnostic_parity_d10_mismatch:{delta_a}!={delta_b}")
    if not hint_ra or not hint_rb:
        divergences.append(f"diagnostic_parity_refusal_missing:hint_ra={hint_ra!r},hint_rb={hint_rb!r}")
    elif hint_ra != hint_rb or delta_ra != delta_rb or verdict_ra != verdict_rb:
        divergences.append(
            f"diagnostic_parity_refused_mismatch:hint={hint_ra}!={hint_rb},verdict={verdict_ra}!={verdict_rb},d10={delta_ra}!={delta_rb}"
        )
    if len(diag_a) != 0 or len(diag_b) != 0:
        divergences.append(f"diagnostic_parity_unexpected_findings:on={len(diag_a)},off={len(diag_b)}")
    if len(diag_ra) != 0 or len(diag_rb) != 0:
        divergences.append(f"diagnostic_parity_refused_unexpected_findings:on={len(diag_ra)},off={len(diag_rb)}")
    return divergences


def _run_diagnostic_slot(
    client: Any,
    *,
    project_id: str,
    sidecar: IsolatedSidecarProcess,
    workspace: pathlib.Path,
    manifest: Any,
    unit: GB08RunUnit,
    trace_log: pathlib.Path | None,
) -> dict[str, Any]:
    selector = unit.spec.selector
    plat = "macos" if sidecar.provenance.platform == "darwin" else "linux"
    c_ok = Citation("handle", "[read#1:3]", handle="read#1", start_line=3, citation_id="c1")
    c_bad = Citation("handle", "[read#99:99]", handle="read#99", start_line=99, citation_id="c2")

    def _run_one(reply: str, *, max_repairs: int = 0, repair_reply: str = "") -> tuple[str, Any, Any, Any]:
        sid = client.create_session(project_id, posture="build")["id"]
        client.wait_session_ready(sid)
        b = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
        p = client.send_prompt(sid, f"Read app.go and report line 3 ({selector}).")
        art = run_scripted_session(
            client,
            session_id=sid,
            turns=(
                ScriptedTurn(tool_calls=({"name": "command", "args": {"command": "cat -n app.go"}},)),
                ScriptedTurn(content=reply),
            ),
            db_path=sidecar.store_db_path,
            workspace_dir=workspace,
            submission_id=str(p.get("submission_id") or p.get("id") or ""),
            wait_for_settlement=True,
            max_repair_replies=max_repairs,
            repair_reply_content=repair_reply,
            engine_provenance=sidecar.provenance,
            run_manifest=manifest,
            poll_timeout=120.0,
        )
        a = probe_store_db(sidecar.store_db_path, sid, trace_log_path=trace_log)
        return sid, art, b, a

    divergences: list[str] = []
    if selector == "P04-01-diagnostic-silent-on-healthy-closeout":
        sid, art, before, after = _run_one("Verified Main() at [read#1:3].")
        delta = after.delta_observed(before)
        closeout, _ = _extract_last_closeout(art, sidecar.store_db_path, sid)
        cited = ((closeout or {}).get("grounding") or {}).get("cited_evidence") or []
        verdict = str((cited[0] if cited else {}).get("verdict") or "unverifiable")
        scope = PermittedScope(session_id=sid, round_id="round-1", intent_window="intent-1", platform=plat)
        outcome = SurfaceOutcome(
            surface="coordinator_closeout",
            verdicts=(ProductVerdict("c1", verdict, "read#1"),),
            records=art.product_records,
        )
        diag_on = run_dev_diagnostic(art.delivery_log, (c_ok,), scope, outcome, enabled=True)
        diag_off = run_dev_diagnostic(art.delivery_log, (c_ok,), scope, outcome, enabled=False)
        if not after.is_complete():
            divergences.append(f"d10_incomplete:{after.unknown_counters()}")
        if len(diag_on) != 0:
            divergences.append(f"healthy_diagnostic_emitted_findings:{[d.kind for d in diag_on]}")
        if len(diag_off) != 0:
            divergences.append(f"disabled_diagnostic_emitted_findings:{[d.kind for d in diag_off]}")
        return {
            "session_id": sid,
            "passed": len(divergences) == 0,
            "divergences": divergences,
            "d10_before": before.to_dict(),
            "d10_after": after.to_dict(),
            "d10_delta": delta,
            "diagnostic": {
                "enabled_kinds": sorted(d.kind for d in diag_on),
                "disabled_count": len(diag_off),
            },
            "artifact": art.to_dict(),
        }

    if selector == "P04-02-diagnostic-detects-all-three-contradictions":
        sid, art, before, after = _run_one(
            "Verified [read#1:3] and claimed [read#99:99].",
            max_repairs=2,
            repair_reply="Verified Main() at [read#1:3].",
        )
        delta = after.delta_observed(before)
        scope = PermittedScope(session_id=sid, round_id="round-1", intent_window="intent-1", platform=plat)
        injected = SurfaceOutcome(
            surface="coordinator_closeout",
            verdicts=(
                ProductVerdict("c1", "unverifiable", ""),
                ProductVerdict("c2", "traced", "read#99"),
            ),
            records=art.product_records,
        )
        # Pass duplicated citations to also verify deduplication
        diag_on = run_dev_diagnostic(
            art.delivery_log,
            (c_ok, c_ok, c_bad, c_bad),
            scope,
            injected,
            enabled=True,
            had_prior_refusal=True,
            recorded_accepted=True,
        )
        diag_off = run_dev_diagnostic(
            art.delivery_log,
            (c_ok, c_bad),
            scope,
            injected,
            enabled=False,
            had_prior_refusal=True,
            recorded_accepted=True,
        )
        expected_kinds = {"grounded_without_support", "refusal_with_unique_support", "accepted_after_refusal"}
        found_kinds = {d.kind for d in diag_on}
        if not after.is_complete():
            divergences.append(f"d10_incomplete:{after.unknown_counters()}")
        if found_kinds != expected_kinds:
            divergences.append(f"diagnostic_contradiction_mismatch:got={sorted(found_kinds)}")
        if len(diag_on) != 3:
            divergences.append(f"diagnostic_dedup_failed:count={len(diag_on)}")
        if len(diag_off) != 0:
            divergences.append(f"disabled_diagnostic_emitted_findings:{len(diag_off)}")
        return {
            "session_id": sid,
            "passed": len(divergences) == 0,
            "divergences": divergences,
            "d10_before": before.to_dict(),
            "d10_after": after.to_dict(),
            "d10_delta": delta,
            "diagnostic": {
                "enabled_kinds": sorted(found_kinds),
                "enabled_count": len(diag_on),
                "disabled_count": len(diag_off),
            },
            "artifact": art.to_dict(),
        }

    # P04-03-diagnostic-enabled-vs-disabled-parity
    sid_a, art_a, b_a, a_a = _run_one("Verified Main() at [read#1:3].")
    sid_b, art_b, b_b, a_b = _run_one("Verified Main() at [read#1:3].")
    delta_a = a_a.delta_observed(b_a)
    delta_b = a_b.delta_observed(b_b)
    closeout_a, _ = _extract_last_closeout(art_a, sidecar.store_db_path, sid_a)
    closeout_b, _ = _extract_last_closeout(art_b, sidecar.store_db_path, sid_b)
    verdict_a = str((((closeout_a or {}).get("grounding") or {}).get("cited_evidence") or [{}])[0].get("verdict") or "")
    verdict_b = str((((closeout_b or {}).get("grounding") or {}).get("cited_evidence") or [{}])[0].get("verdict") or "")

    sid_ra, art_ra, b_ra, a_ra = _run_one("Fabricated claim at [read#99:3].")
    sid_rb, art_rb, b_rb, a_rb = _run_one("Fabricated claim at [read#99:3].")
    delta_ra = a_ra.delta_observed(b_ra)
    delta_rb = a_rb.delta_observed(b_rb)
    closeout_ra, _ = _extract_last_closeout(art_ra, sidecar.store_db_path, sid_ra)
    closeout_rb, _ = _extract_last_closeout(art_rb, sidecar.store_db_path, sid_rb)
    hint_ra = str(((closeout_ra or {}).get("grounding") or {}).get("hint_code") or "")
    hint_rb = str(((closeout_rb or {}).get("grounding") or {}).get("hint_code") or "")
    verdict_ra = str((((closeout_ra or {}).get("grounding") or {}).get("cited_evidence") or [{}])[0].get("verdict") or "unverifiable")
    verdict_rb = str((((closeout_rb or {}).get("grounding") or {}).get("cited_evidence") or [{}])[0].get("verdict") or "unverifiable")

    scope_a = PermittedScope(session_id=sid_a, round_id="round-1", intent_window="intent-1", platform=plat)
    scope_b = PermittedScope(session_id=sid_b, round_id="round-1", intent_window="intent-1", platform=plat)
    scope_ra = PermittedScope(session_id=sid_ra, round_id="round-1", intent_window="intent-1", platform=plat)
    scope_rb = PermittedScope(session_id=sid_rb, round_id="round-1", intent_window="intent-1", platform=plat)
    diag_a = run_dev_diagnostic(
        art_a.delivery_log,
        (c_ok,),
        scope_a,
        SurfaceOutcome(
            surface="coordinator_closeout",
            wording="confident",
            verdicts=(ProductVerdict("c1", verdict_a, "read#1"),),
            records=art_a.product_records,
        ),
        enabled=True,
    )
    diag_b = run_dev_diagnostic(
        art_b.delivery_log,
        (c_ok,),
        scope_b,
        SurfaceOutcome(
            surface="coordinator_closeout",
            wording="confident",
            verdicts=(ProductVerdict("c1", verdict_b, "read#1"),),
            records=art_b.product_records,
        ),
        enabled=False,
    )
    diag_ra = run_dev_diagnostic(
        art_ra.delivery_log,
        (c_bad,),
        scope_ra,
        SurfaceOutcome(
            surface="coordinator_closeout",
            wording="confident",
            verdicts=(ProductVerdict("c2", verdict_ra, ""),),
            records=art_ra.product_records,
        ),
        enabled=True,
    )
    diag_rb = run_dev_diagnostic(
        art_rb.delivery_log,
        (c_bad,),
        scope_rb,
        SurfaceOutcome(
            surface="coordinator_closeout",
            wording="confident",
            verdicts=(ProductVerdict("c2", verdict_rb, ""),),
            records=art_rb.product_records,
        ),
        enabled=False,
    )
    divergences.extend(
        _evaluate_p04_03_parity(
            a_a=a_a, a_b=a_b, a_ra=a_ra, a_rb=a_rb,
            verdict_a=verdict_a, verdict_b=verdict_b,
            verdict_ra=verdict_ra, verdict_rb=verdict_rb,
            delta_a=delta_a, delta_b=delta_b,
            hint_ra=hint_ra, hint_rb=hint_rb,
            delta_ra=delta_ra, delta_rb=delta_rb,
            diag_a=diag_a, diag_b=diag_b, diag_ra=diag_ra, diag_rb=diag_rb,
        )
    )

    return {
        "session_id": sid_a,
        "paired_session_id": sid_b,
        "passed": len(divergences) == 0,
        "divergences": divergences,
        "d10_before": b_a.to_dict(),
        "d10_after": a_a.to_dict(),
        "d10_delta": delta_a,
        "d10_paired_delta": delta_b,
        "diagnostic": {
            "enabled_verdict": verdict_a,
            "disabled_verdict": verdict_b,
            "enabled_count": len(diag_a),
            "disabled_count": len(diag_b),
            "refused_enabled_count": len(diag_ra),
            "refused_disabled_count": len(diag_rb),
            "refused_hint_a": hint_ra,
            "refused_hint_b": hint_rb,
        },
        "artifact": art_a.to_dict(),
    }
