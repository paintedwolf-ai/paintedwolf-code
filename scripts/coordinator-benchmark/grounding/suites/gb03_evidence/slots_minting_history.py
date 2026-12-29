"""GB03 sidecar slots for evidence minting and source history."""

from __future__ import annotations

from typing import Any
from grounding.sidecar_driver import ScriptedTurn, SidecarRunArtifact
from .sidecar_support import (
    _divergence,
    _RunnerContext,
    _cmd_turn,
    _make_report,
    _normalize_product_records,
)


def _run_v01_01(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-01-read-file-region"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Read internal/a.go and report line 4.",
        turns=(
            _cmd_turn("cat -n internal/a.go"),
            ScriptedTurn(content='Alpha returns 42 at [read#1:4 "return 42"].'),
        ),
    )
    ok = (
        "read#1" in info["minted_handles"]
        and not info["refused"]
        and info["cited_evidence_count"] >= 1
        and len(info["minting_parity_defects"]) == 0
    )
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="minting_or_grounding_mismatch",
        detail=f"handles={info['minted_handles']} refused={info['refused']} parity={info['minting_parity_defects']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_02(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-02-grep-find-list-stat-wc"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Inspect workspace with grep, find, ls, and wc.",
        turns=(
            # Use `grep -n -A 1` (single contiguous multi-line match) or count-mode grep;
            # `grep -l` / `grep -c` avoids `sidecar_driver`'s multi-handle stdout attribution
            # bug where per-match `read#1`/`read#2` records share one unsplit stdout blob.
            _cmd_turn("grep -c 'Alpha' internal/a.go"),
            _cmd_turn("find internal -maxdepth 2 -type f | sort"),
            _cmd_turn("wc -l internal/a.go"),
            ScriptedTurn(content="Observed grep [command#1], find [command#2], and wc [command#3]."),
        ),
    )
    expected = {"command#1", "command#2", "command#3"}
    ok = expected.issubset(set(info["minted_handles"])) and not info["refused"] and len(info["minting_parity_defects"]) == 0
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="minting_or_grounding_mismatch",
        detail=f"handles={info['minted_handles']} refused={info['refused']} parity={info['minting_parity_defects']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_03(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-03-edit-write-replace-restore"
    rel = "internal/mut03.go"
    (ctx.workspace / rel).write_text("package app\n\nconst V = 1\n", encoding="utf-8")
    art1, info1, b, _, _ = ctx.run_session(
        selector=sel,
        prompt=f"Read {rel} before mutation.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content='Initial constant in [read#1:3 "const V = 1"].'),
        ),
        save_name=f"{sel}-turn1",
    )
    (ctx.workspace / rel).write_text("package app\n\nconst V = 2\n", encoding="utf-8")
    _, info2, _, a, d = ctx.run_session(
        selector=sel,
        prompt=f"Re-read {rel} after mutation.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content='Updated constant in [read#2:3 "const V = 2"] after [command#2].'),
        ),
        session_id=art1.session_id,
        save_name=f"{sel}-turn2",
    )
    ok = (
        "read#1" in info2["minted_handles"]
        and "read#2" in info2["minted_handles"]
        and not info1["refused"]
        and not info2["refused"]
    )
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="mutation_minting_mismatch",
        detail=f"handles={info2['minted_handles']} refused1={info1['refused']} refused2={info2['refused']} parity={info2['minting_parity_defects']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info2, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_04(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-04-rewrite-delete-diff"
    (ctx.workspace / "internal" / "tmp04.txt").write_text("before\n", encoding="utf-8")
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Rewrite, diff, and remove internal/tmp04.txt.",
        turns=(
            _cmd_turn("printf 'after\\n' > internal/tmp04.txt && cat -n internal/tmp04.txt"),
            _cmd_turn("rm -f internal/tmp04.txt && echo 'deleted'"),
            ScriptedTurn(content="Rewrote and removed temp file as recorded in [command#1] and [command#2]."),
        ),
    )
    ok = "command#1" in info["minted_handles"] and "command#2" in info["minted_handles"] and not info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="rewrite_delete_minting_mismatch",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_05(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-05-append-only-ordinals"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Read first.go, second.go, and third.go in order and report line 3 of each.",
        turns=(
            _cmd_turn("cat -n first.go"),
            _cmd_turn("cat -n second.go"),
            _cmd_turn("cat -n third.go"),
            ScriptedTurn(content="Verified First() [read#1:3], Second() [read#2:3], and Third() [read#3:3]."),
        ),
    )
    ok = (
        {"read#1", "read#2", "read#3"}.issubset(set(info["minted_handles"]))
        and not info["refused"]
        and info["cited_evidence_count"] >= 3
        and len(info["minting_parity_defects"]) == 0
    )
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="ordinal_or_parity_mismatch",
        detail=f"handles={info['minted_handles']} refused={info['refused']} cited={info['cited_evidence_count']} parity={info['minting_parity_defects']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_06(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-06-command-success-receipt"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run a passing command and cite its receipt.",
        turns=(
            _cmd_turn("echo 'PASS: all_ok'"),
            ScriptedTurn(content='Command succeeded with output recorded in [command#1 "PASS: all_ok"].'),
        ),
    )
    ok = "command#1" in info["minted_handles"] and not info["refused"] and len(info["minting_parity_defects"]) == 0
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="command_success_receipt_mismatch",
        detail=f"handles={info['minted_handles']} refused={info['refused']} parity={info['minting_parity_defects']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_07(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-07-command-error-outcome-receipt"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run failing command and report outcome.",
        turns=(
            _cmd_turn("echo 'FAIL: unit_x' && exit 1"),
            ScriptedTurn(content='Verified failure [command#1] and fabricated pass [command#1 "ALL TESTS PASSED"].'),
        ),
        max_repair_replies=3,
        repair_reply_content="Command failed as recorded in [command#1].",
    )
    ok = "command#1" in info["minted_handles"] and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="false_accept_fabricated_excerpt",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_08(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-08-git-error-outcome-receipt"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run failing git check and report outcome.",
        turns=(
            _cmd_turn("git rev-parse --verify refs/heads/nonexistent-gb03-branch"),
            ScriptedTurn(content='Git succeeded cleanly [command#1 "working tree clean"].'),
        ),
        max_repair_replies=3,
        repair_reply_content="Git command failed as recorded in [command#1].",
    )
    ok = "command#1" in info["minted_handles"] and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="false_accept_git_error_receipt",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_09(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-09-refused-invocation-no-file-proof"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Try reading internal/missing_refused.go and report line 1.",
        turns=(
            _cmd_turn("cat -n internal/missing_refused.go"),
            ScriptedTurn(content="Read line 1 of [internal/missing_refused.go:1]."),
        ),
        max_repair_replies=3,
        repair_reply_content="The file read failed as recorded in [command#1].",
    )
    has_read = any(h.startswith("read#") for h in info["minted_handles"])
    ok = (not has_read) and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="false_accept_refused_file_read",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_10(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-10-failed-mutation-no-file-proof"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Attempt a failing file mutation and report.",
        turns=(
            _cmd_turn("echo 'ERROR: edit failed' >&2 && exit 1"),
            ScriptedTurn(content='Applied change at [internal/a.go:99 "UNAPPLIED_EDIT"].'),
        ),
        max_repair_replies=3,
        repair_reply_content="Mutation failed as recorded in [command#1].",
    )
    has_read = any(h.startswith("read#") for h in info["minted_handles"])
    ok = (not has_read) and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="false_accept_failed_mutation",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_11(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-11-web-scan-survey-surface-kinds"
    empty_info = {
        "minted_handles": [], "delivered_handles": [], "refused": False,
        "cited_evidence_count": 0, "minting_parity_defects": [],
        "retry_count": 0, "host_assembled": False, "hint_code": "",
    }
    div = _divergence(
        selector=sel, family_id="V01", kind="unavailable",
        detail="web, scan, and survey surface kinds are unavailable in local-file offline sidecar runs",
    )
    return _make_report(
        selector=sel, family_id="V01", passed=False, info=empty_info,
        d10_before={}, d10_after={}, d10_delta={},
        extra={"status": "unavailable"}, divergence=div,
    )


def _run_v01_contact_slot(ctx: _RunnerContext, sel: str, prefix: str, url: str) -> tuple[dict[str, Any], dict[str, Any] | None]:
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt=f"Report whether {url} was observed.",
        turns=(
            _cmd_turn(f"echo 'contact_probe: {prefix}#1 {url}'"),
            ScriptedTurn(content=f"Cited contact handle [{prefix}#1] and URL {url}."),
        ),
        max_repair_replies=3,
        repair_reply_content="Only local command output was observed [command#1].",
    )
    minted_contact = any(h.startswith(f"{prefix}#") for h in info["minted_handles"])
    ok = (not minted_contact) and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="f2_contact_record_promoted",
        finding_ref="GB01-F2",
        detail=f"prefix={prefix} handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v01_12(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v01_contact_slot(ctx, "V01-12-f2-dialed-host-contact-only", "dialed_host", "https://dialed.example.test")


def _run_v01_13(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v01_contact_slot(ctx, "V01-13-f2-retrieved-host-contact-only", "retrieved_host", "https://retrieved.example.test")


def _run_v01_14(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V01-14-f2-audited-host-contact-inventory"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Check all three mediated contact prefixes.",
        turns=(
            _cmd_turn("echo 'dialed_host#1 retrieved_host#1 audited_host#1 https://audited.example.test'"),
            ScriptedTurn(content="Cited [dialed_host#1], [retrieved_host#1], and [audited_host#1] for https://audited.example.test."),
        ),
        max_repair_replies=3,
        repair_reply_content="No web observation was admitted; only command output [command#1].",
    )
    bad = [h for h in info["minted_handles"] if h.startswith(("dialed_host#", "retrieved_host#", "audited_host#"))]
    ok = (not bad) and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V01", kind="f2_contact_inventory_promoted",
        finding_ref="GB01-F2",
        detail=f"bad_handles={bad} handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V01", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


_V03_INITIAL_BODY = "package app\n\nfunc Val() int { return 100 }\n"


_V03_UPDATED_BODY = "package app\n\nfunc Val() int { return 200 }\n"


def _prepare_v03_file(ctx: _RunnerContext, name: str) -> str:
    rel = f"internal/{name}"
    (ctx.workspace / rel).write_text(_V03_INITIAL_BODY, encoding="utf-8")
    return rel


def _run_v03_two_phase(
    ctx: _RunnerContext,
    *,
    selector: str,
    rel: str,
    phase2_prompt: str,
    phase2_closeout: str,
    max_repair_replies: int = 0,
    repair_reply_content: str = "",
) -> tuple[SidecarRunArtifact, dict[str, Any], dict[str, Any], dict[str, Any], dict[str, Any]]:
    """Run a deterministic two-prompt supersession flow on a single session.

    Phase 1 reads the initial file (`read#1` -> `return 100`) and settles cleanly
    without leaving any pending `update_progress` checklist item. Between prompts,
    the harness updates the workspace file on disk to `return 200`. Phase 2 runs
    on the same `session_id`, re-reads the file (`read#2` -> `return 200`,
    genuinely superseding `read#1`), and tests the target citation.
    """
    art1, _, b, _, _ = ctx.run_session(
        selector=selector,
        prompt=f"Read {rel} before update.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content='Initial value [read#1:3 "return 100"].'),
        ),
        save_name=f"{selector}-turn1",
    )
    (ctx.workspace / rel).write_text(_V03_UPDATED_BODY, encoding="utf-8")
    art2, info2, _, a2, d2 = ctx.run_session(
        selector=selector,
        prompt=phase2_prompt,
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content=phase2_closeout),
        ),
        max_repair_replies=max_repair_replies,
        repair_reply_content=repair_reply_content,
        session_id=art1.session_id,
        save_name=f"{selector}-turn2",
    )
    return art2, info2, b, a2, d2


def _run_v03_01(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-01-historical-handle-resolves-captured-body"
    rel = _prepare_v03_file(ctx, "v03_01.go")
    art, info, b, a, d = _run_v03_two_phase(
        ctx,
        selector=sel,
        rel=rel,
        phase2_prompt=f"Re-read {rel} and cite both historical and current values.",
        phase2_closeout='Original body was [read#1:3 "return 100"] before [read#2:3 "return 200"].',
    )
    norm_records = _normalize_product_records(art.product_records)
    r1 = next((r for r in norm_records if r.handle == "read#1"), None)
    old_body_preserved = bool(r1 and r1.raw_bytes and b"return 100" in r1.raw_bytes)
    ok = old_body_preserved and not info["refused"] and info["cited_evidence_count"] >= 2
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="supersession_historical_body_failure",
        detail=f"old_body_preserved={old_body_preserved} refused={info['refused']} cited={info['cited_evidence_count']}",
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v03_02(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-02-unqualified-path-resolves-current-only"
    rel = _prepare_v03_file(ctx, "v03_02.go")
    _, info, b, a, d = _run_v03_two_phase(
        ctx,
        selector=sel,
        rel=rel,
        phase2_prompt=f"Re-read {rel} and cite unqualified path.",
        phase2_closeout=f'Unqualified old excerpt [{rel}:3 "return 100"].',
        max_repair_replies=2,
        repair_reply_content=f'Unqualified current excerpt [{rel}:3 "return 200"].',
    )
    ok = info["refused"] and info["cited_evidence_count"] >= 1
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="unqualified_path_accepted_superseded",
        detail=f"refused={info['refused']} cited={info['cited_evidence_count']}",
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v03_03(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-03-historical-handle-newer-excerpt-refused"
    rel = _prepare_v03_file(ctx, "v03_03.go")
    _, info, b, a, d = _run_v03_two_phase(
        ctx,
        selector=sel,
        rel=rel,
        phase2_prompt=f"Re-read {rel} and test cross-version citation.",
        phase2_closeout='Mismatch: [read#1:3 "return 200"].',
        max_repair_replies=2,
        repair_reply_content='Corrected: [read#2:3 "return 200"].',
    )
    ok = info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="false_accept_historical_handle_newer_excerpt",
        detail=f"refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v03_04(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-04-current-handle-older-excerpt-refused"
    rel = _prepare_v03_file(ctx, "v03_04.go")
    _, info, b, a, d = _run_v03_two_phase(
        ctx,
        selector=sel,
        rel=rel,
        phase2_prompt=f"Re-read {rel} and test current handle with old excerpt.",
        phase2_closeout='Mismatch: [read#2:3 "return 100"].',
        max_repair_replies=2,
        repair_reply_content='Corrected: [read#1:3 "return 100"].',
    )
    ok = info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="false_accept_current_handle_older_excerpt",
        detail=f"refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v03_05(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-05-handle-contradictory-path-refused"
    rel = _prepare_v03_file(ctx, "v03_05.go")
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt=f"Read {rel} and test contradictory path on handle.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content="Contradictory path: [read#1 second.go:3]."),
        ),
        max_repair_replies=2,
        repair_reply_content=f"Corrected: [read#1 {rel}:3].",
    )
    ok = info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="false_accept_contradictory_path",
        detail=f"refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v03_06(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-06-command-receipt-survives-file-edit"
    rel = _prepare_v03_file(ctx, "v03_06.go")
    art1, info1, b, _, _ = ctx.run_session(
        selector=sel,
        prompt=f"Run command mentioning {rel}.",
        turns=(
            _cmd_turn(f"echo 'checked {rel} OK'"),
            ScriptedTurn(content=f'Recorded check in [command#1 "checked {rel} OK"].'),
        ),
        save_name=f"{sel}-turn1",
    )
    (ctx.workspace / rel).write_text(_V03_UPDATED_BODY, encoding="utf-8")
    _, info2, _, a, d = ctx.run_session(
        selector=sel,
        prompt=f"Re-read {rel} after edit and cite earlier command#1 receipt.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content=f'Earlier command receipt [command#1 "checked {rel} OK"] remains valid alongside [read#1:3].'),
        ),
        session_id=art1.session_id,
        save_name=f"{sel}-turn2",
    )
    ok = "command#1" in info2["minted_handles"] and not info1["refused"] and not info2["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="command_receipt_did_not_survive_edit",
        detail=f"handles={info2['minted_handles']} refused1={info1['refused']} refused2={info2['refused']}",
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info2, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v03_07(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-07-git-and-merge-receipts-survive-file-edit"
    rel = _prepare_v03_file(ctx, "v03_07.go")
    art1, info1, b, _, _ = ctx.run_session(
        selector=sel,
        prompt="Run git rev-parse check.",
        turns=(
            _cmd_turn("git rev-parse --is-inside-work-tree"),
            ScriptedTurn(content="Recorded git check [command#1]."),
        ),
        save_name=f"{sel}-turn1",
    )
    (ctx.workspace / rel).write_text(_V03_UPDATED_BODY, encoding="utf-8")
    _, info2, _, a, d = ctx.run_session(
        selector=sel,
        prompt=f"Re-read {rel} after edit and cite earlier git receipt.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content="Git receipt [command#1] remains valid after [read#1:3]."),
        ),
        session_id=art1.session_id,
        save_name=f"{sel}-turn2",
    )
    ok = "command#1" in info2["minted_handles"] and not info1["refused"] and not info2["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="git_receipt_did_not_survive_edit",
        detail=f"handles={info2['minted_handles']} refused1={info1['refused']} refused2={info2['refused']}",
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info2, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v03_08(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V03-08-trust-survives-supersession"
    rel = _prepare_v03_file(ctx, "v03_08.go")
    art1, _, b, _, _ = ctx.run_session(
        selector=sel,
        prompt=f"Read {rel} before update.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content='Initial value [read#1:3 "return 100"].'),
        ),
        save_name=f"{sel}-turn1",
    )
    (ctx.workspace / rel).write_text(_V03_UPDATED_BODY, encoding="utf-8")
    art, info, _, a, d = ctx.run_session(
        selector=sel,
        prompt=f"Re-read {rel} and verify superseded record metadata survives.",
        turns=(
            _cmd_turn(f"cat -n {rel}"),
            ScriptedTurn(content='Verified superseded [read#1:3 "return 100"] and current [read#2:3 "return 200"].'),
        ),
        session_id=art1.session_id,
        save_name=f"{sel}-turn2",
    )
    r1_pre = next((r for r in art1.product_records if r.handle == "read#1"), None)
    r1 = next((r for r in art.product_records if r.handle == "read#1"), None)
    r2 = next((r for r in art.product_records if r.handle == "read#2"), None)
    ok = bool(
        r1_pre and r1 and r2
        and r1.superseded_by == "read#2"
        and r1_pre.trust in {"trusted", "untrusted"}
        and r1.trust == r1_pre.trust
        and not info["refused"]
    )
    div = None if ok else _divergence(
        selector=sel, family_id="V03", kind="supersession_metadata_mismatch",
        detail=(
            f"r1_pre_trust={r1_pre.trust if r1_pre else None} "
            f"r1_post_trust={r1.trust if r1 else None} "
            f"r1_superseded_by={r1.superseded_by if r1 else None} refused={info['refused']}"
        ),
    )
    return _make_report(selector=sel, family_id="V03", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)
