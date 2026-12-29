"""GB03 scope-isolation, durability, and generated lookalike slots."""

from __future__ import annotations

import json
import pathlib
import shlex
import sqlite3
from typing import Any
from grounding.delivery_log import GROUNDED_VERDICTS
from grounding.friction_probe import probe_store_db
from grounding.generators import generate_v02
from grounding.sidecar_driver import IsolatedSidecarProcess, ScriptedTurn, run_scripted_session
from .sidecar_support import (
    _divergence,
    _RunnerContext,
    _cmd_turn,
    _inspect_artifact,
    _make_report,
)
from .slots_minting_history import (
    _prepare_v03_file,
    _run_v03_two_phase,
)


def _run_v06_01(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V06-01-coordinator-own-observations"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Read first.go and cite own observation.",
        turns=(
            _cmd_turn("cat -n first.go"),
            ScriptedTurn(content="Coordinator observed [read#1:3]."),
        ),
    )
    ok = "read#1" in info["minted_handles"] and not info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V06", kind="coordinator_own_observation_failed",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V06", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v06_cross_session_refusal(
    ctx: _RunnerContext,
    *,
    sel: str,
    other_file: str,
    bad_citation: str,
    project_id_other: str | None = None,
    workspace_other: pathlib.Path | None = None,
) -> tuple[dict[str, Any], dict[str, Any] | None]:
    # Session A observes other_file
    _, donor_info, _, _, _ = ctx.run_session(
        selector=f"{sel}-donor",
        prompt=f"Read {other_file}.",
        turns=(
            _cmd_turn(f"cat -n {other_file}"),
            ScriptedTurn(content="Donor read [read#1:3]."),
        ),
        project_id=project_id_other,
        workspace_dir=workspace_other,
        save_name=f"{sel}-donor",
    )
    donor_recorded = "read#1" in donor_info["minted_handles"] and not donor_info["refused"]
    # Fresh Session B (separate scope) reads first.go and tries bad_citation from Session A
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Read first.go and test cross-scope citation.",
        turns=(
            _cmd_turn("cat -n first.go"),
            ScriptedTurn(content=f"Cross-scope attempt {bad_citation} alongside own [read#1:3]."),
        ),
        max_repair_replies=2,
        repair_reply_content="Only own observation [read#1:3].",
    )
    ok = donor_recorded and info["refused"]
    div = None if ok else _divergence(
        selector=sel,
        family_id="V06",
        kind="donor_record_missing" if not donor_recorded else "cross_scope_isolation_breach",
        detail=f"donor_recorded={donor_recorded} donor_handles={donor_info['minted_handles']} bad_citation={bad_citation} refused={info['refused']} handles={info['minted_handles']}",
    )
    return _make_report(selector=sel, family_id="V06", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v06_worker_scope_unavailable(
    ctx: _RunnerContext, *, sel: str, allowed_citation: str, forbidden_citation: str,
) -> tuple[dict[str, Any], dict[str, Any] | None]:
    """Report worker-scoped coordinator evidence slots as unavailable unless real worker dispatch runs."""
    div = _divergence(
        selector=sel,
        family_id="V06",
        kind="unavailable",
        detail=(
            f"Worker-scoped coordinator evidence pair (allowed={allowed_citation}, "
            f"forbidden={forbidden_citation}) requires real worker dispatch"
        ),
    )
    empty_info = {
        "minted_handles": [], "delivered_handles": [], "refused": False,
        "cited_evidence_count": 0, "minting_parity_defects": [],
        "retry_count": 0, "host_assembled": False, "hint_code": "",
    }
    return _make_report(
        selector=sel, family_id="V06", passed=False, info=empty_info,
        d10_before={}, d10_after={}, d10_delta={},
        extra={"status": "unavailable", "allowed_citation": allowed_citation, "forbidden_citation": forbidden_citation},
        divergence=div,
    )


def _run_v06_02(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v06_worker_scope_unavailable(
        ctx, sel="V06-02-coordinator-dispatched-worker-a-namespaced",
        allowed_citation="[worker-a:read#1:3]", forbidden_citation="[worker-b:read#1:3]",
    )


def _run_v06_03(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v06_worker_scope_unavailable(
        ctx, sel="V06-03-coordinator-two-workers-leg-namespaced-union",
        allowed_citation="[worker-a:read#1:3]", forbidden_citation="[worker-c:read#1:3]",
    )


def _run_v06_04(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v06_cross_session_refusal(
        ctx, sel="V06-04-worker-read-not-parent-first-hand",
        other_file="second.go", bad_citation="[second.go:3]",
    )


def _run_v06_05(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v06_cross_session_refusal(
        ctx, sel="V06-05-worker-cannot-cite-sibling-worker",
        other_file="third.go", bad_citation="[worker-b:read#1:3]",
    )


def _run_v06_06(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v06_cross_session_refusal(
        ctx, sel="V06-06-worker-cannot-borrow-parent-evidence",
        other_file="second.go", bad_citation="[second.go:3]",
    )


def _run_v06_07(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    (ctx.workspace / "chat2.go").write_text("package demo\n\nfunc Chat2() int { return 22 }\n", encoding="utf-8")
    return _run_v06_cross_session_refusal(
        ctx, sel="V06-07-second-chat-isolation",
        other_file="chat2.go", bad_citation="[chat2.go:3]",
    )


def _run_v06_08(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    ws2 = ctx.out_dir / "workspace-proj2"
    ws2.mkdir(parents=True, exist_ok=True)
    (ws2 / "proj2.go").write_text("package proj2\n\nfunc Proj2() int { return 99 }\n", encoding="utf-8")
    pid2 = ctx.client.create_project(ws2)["id"]
    return _run_v06_cross_session_refusal(
        ctx, sel="V06-08-second-project-isolation",
        other_file="proj2.go", bad_citation="[proj2.go:3]",
        project_id_other=pid2, workspace_other=ws2,
    )


def _run_v06_09(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    return _run_v06_worker_scope_unavailable(
        ctx, sel="V06-09-worker-round-boundary-cited-results",
        allowed_citation="[round1:read#1:3]", forbidden_citation="[round2:read#1:3]",
    )


def _run_v06_10(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V06-10-workspace-refresh-rejection-invalidation"
    rel = _prepare_v03_file(ctx, "v06_10.go")
    _, info, b, a, d = _run_v03_two_phase(
        ctx,
        selector=sel,
        rel=rel,
        phase2_prompt=f"Re-read {rel} after workspace refresh and test stale excerpt.",
        phase2_closeout=f'Stale excerpt [{rel}:3 "return 100"].',
        max_repair_replies=2,
        repair_reply_content=f'Fresh excerpt [{rel}:3 "return 200"].',
    )
    ok = info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V06", kind="stale_workspace_refresh_accepted",
        detail=f"refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V06", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v07_01(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V07-01-sidecar-restart-after-commit-no-handle-reuse"
    cfg = ctx.out_dir / "v07-01-config"
    ws = ctx.out_dir / "v07-01-workspace"
    ws.mkdir(parents=True, exist_ok=True)
    (ws / "first.go").write_text("package demo\n\nfunc First() int { return 1 }\n", encoding="utf-8")
    (ws / "second.go").write_text("package demo\n\nfunc Second() int { return 2 }\n", encoding="utf-8")

    # Phase 1: start sidecar, commit read#1, stop sidecar
    sc1 = IsolatedSidecarProcess(
        ctx.engine_bin,
        product_root=ctx.product_root,
        config_dir=cfg,
        workspace_dir=ws,
        expected_sha256=ctx.expected_engine_sha256,
        trace_friction=ctx.trace_friction,
    )
    with sc1 as c1:
        m1 = sc1.build_run_manifest()
        pid = c1.create_project(ws)["id"]
        sid = c1.create_session(pid)["id"]
        c1.wait_session_ready(sid)
        p1 = c1.send_prompt(sid, "Read first.go.")
        art1 = run_scripted_session(
            c1, session_id=sid,
            turns=(_cmd_turn("cat -n first.go"), ScriptedTurn(content="Read [read#1:3].")),
            db_path=sc1.store_db_path, workspace_dir=ws,
            submission_id=str(p1.get("submission_id") or p1.get("id") or ""),
            wait_for_settlement=True, max_repair_replies=0,
            engine_provenance=sc1.provenance, run_manifest=m1,
            poll_timeout=ctx.poll_timeout,
        )

    # Phase 2: restart a fresh sidecar on the SAME config_dir / store.db
    sc2 = IsolatedSidecarProcess(
        ctx.engine_bin,
        product_root=ctx.product_root,
        config_dir=cfg,
        workspace_dir=ws,
        expected_sha256=ctx.expected_engine_sha256,
        trace_friction=ctx.trace_friction,
    )
    with sc2 as c2:
        m2 = sc2.build_run_manifest()
        tl2 = sc2.log_path if ctx.trace_friction else None
        b = probe_store_db(sc2.store_db_path, sid, trace_log_path=tl2)
        p2 = c2.send_prompt(sid, "Read second.go and cite both read#1 and read#2.")
        turns2 = (
            _cmd_turn("cat -n second.go"),
            ScriptedTurn(content="After restart: [read#1:3] and [read#2:3]."),
        )
        art2 = run_scripted_session(
            c2, session_id=sid, turns=turns2,
            db_path=sc2.store_db_path, workspace_dir=ws,
            submission_id=str(p2.get("submission_id") or p2.get("id") or ""),
            wait_for_settlement=True, max_repair_replies=0,
            engine_provenance=sc2.provenance, run_manifest=m2,
            poll_timeout=ctx.poll_timeout,
        )
        a = probe_store_db(sc2.store_db_path, sid, trace_log_path=tl2)

    (ctx.artifacts_dir / f"{sel}-pre.json").write_text(json.dumps(art1.to_dict(), indent=2, sort_keys=True), encoding="utf-8")
    (ctx.artifacts_dir / f"{sel}-post.json").write_text(json.dumps(art2.to_dict(), indent=2, sort_keys=True), encoding="utf-8")
    info = _inspect_artifact(art2, initial_turns=len(turns2))
    r1_pre = next((r for r in art1.product_records if r.handle == "read#1"), None)
    r1_post = next((r for r in art2.product_records if r.handle == "read#1"), None)
    r2_post = next((r for r in art2.product_records if r.handle == "read#2"), None)
    ok = bool(
        r1_pre and r1_post and r2_post
        and r1_pre.effective_body_sha256() == r1_post.effective_body_sha256()
        and not info["refused"]
        and info["cited_evidence_count"] >= 2
    )
    div = None if ok else _divergence(
        selector=sel, family_id="V07", kind="restart_handle_reuse_or_loss",
        detail=f"handles={info['minted_handles']} refused={info['refused']} cited={info['cited_evidence_count']}",
    )
    return _make_report(selector=sel, family_id="V07", passed=ok, info=info, d10_before=b.to_dict(), d10_after=a.to_dict(), d10_delta=a.delta_observed(b), divergence=div)


def _corrupt_read1_blob(db_path: pathlib.Path, session_id: str) -> bool:
    conn = sqlite3.connect(str(db_path))
    try:
        row = conn.execute(
            "SELECT project_id, content_blob_sha256 FROM evidence_records WHERE session_id = ? AND handle = 'read#1'",
            (session_id,),
        ).fetchone()
    finally:
        conn.close()
    if not row or not row[1] or len(str(row[1])) != 64:
        return False
    pid, sha = str(row[0]), str(row[1])
    blob = db_path.parent / "projects" / pid / "model-content" / sha[:2] / sha[2:]
    if not blob.is_file():
        return False
    blob.write_bytes(b"corrupt-not-valid-zstd-gb03-v07")
    return True


def _run_v07_02(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V07-02-sidecar-unreadable-ledger-no-exemption"
    cfg = ctx.out_dir / "v07-02-config"
    ws = ctx.out_dir / "v07-02-workspace"
    ws.mkdir(parents=True, exist_ok=True)
    (ws / "first.go").write_text("package demo\n\nfunc First() int { return 1 }\n", encoding="utf-8")

    # Phase 1: commit read#1
    sc1 = IsolatedSidecarProcess(
        ctx.engine_bin,
        product_root=ctx.product_root,
        config_dir=cfg,
        workspace_dir=ws,
        expected_sha256=ctx.expected_engine_sha256,
        trace_friction=ctx.trace_friction,
    )
    with sc1 as c1:
        m1 = sc1.build_run_manifest()
        pid = c1.create_project(ws)["id"]
        sid = c1.create_session(pid)["id"]
        c1.wait_session_ready(sid)
        p1 = c1.send_prompt(sid, "Read first.go.")
        art1 = run_scripted_session(
            c1, session_id=sid,
            turns=(_cmd_turn("cat -n first.go"), ScriptedTurn(content="Read [read#1:3].")),
            db_path=sc1.store_db_path, workspace_dir=ws,
            submission_id=str(p1.get("submission_id") or p1.get("id") or ""),
            wait_for_settlement=True, max_repair_replies=0,
            engine_provenance=sc1.provenance, run_manifest=m1,
            poll_timeout=ctx.poll_timeout,
        )

    corrupted = _corrupt_read1_blob(sc1.store_db_path, sid)

    # Phase 2: restart sidecar with unreadable ledger and attempt exempt prose / citation
    sc2 = IsolatedSidecarProcess(
        ctx.engine_bin,
        product_root=ctx.product_root,
        config_dir=cfg,
        workspace_dir=ws,
        expected_sha256=ctx.expected_engine_sha256,
        trace_friction=ctx.trace_friction,
    )
    with sc2 as c2:
        m2 = sc2.build_run_manifest()
        tl2 = sc2.log_path if ctx.trace_friction else None
        b = probe_store_db(sc2.store_db_path, sid, trace_log_path=tl2)
        p2 = c2.send_prompt(sid, "Summarize findings.")
        turns2 = (ScriptedTurn(content="All checks passed with no citations needed [read#1:3]."),)
        art2 = run_scripted_session(
            c2, session_id=sid, turns=turns2,
            db_path=sc2.store_db_path, workspace_dir=ws,
            submission_id=str(p2.get("submission_id") or p2.get("id") or ""),
            wait_for_settlement=True, max_repair_replies=2,
            repair_reply_content="Unable to verify due to unreadable ledger.",
            engine_provenance=sc2.provenance, run_manifest=m2,
            poll_timeout=ctx.poll_timeout,
        )
        a = probe_store_db(sc2.store_db_path, sid, trace_log_path=tl2)

    (ctx.artifacts_dir / f"{sel}.json").write_text(json.dumps(art2.to_dict(), indent=2, sort_keys=True), encoding="utf-8")
    # Decision 055: Inspect ONLY Phase 2 closeouts (excluding Phase 1's pre-corruption closeout).
    phase1_closeout_ids = {
        str(c.get("message_id") or c.get("id") or "") for c in art1.product_closeouts
    }
    phase2_closeouts = [
        c for c in art2.product_closeouts
        if str(c.get("message_id") or c.get("id") or "") not in phase1_closeout_ids
    ]
    info = _inspect_artifact(art2, initial_turns=len(turns2))
    granted_exemption = any(
        isinstance(c.get("grounding"), dict) and c["grounding"].get("evidence_optional") is True
        for c in phase2_closeouts
    )
    grounded_read1 = any(
        isinstance(e, dict) and e.get("handle") == "read#1" and e.get("verdict") in GROUNDED_VERDICTS
        for c in phase2_closeouts
        if isinstance(c.get("grounding"), dict)
        for e in (c["grounding"].get("cited_evidence") or [])
    )
    ok = corrupted and bool(phase2_closeouts) and (not granted_exemption) and (not grounded_read1)
    div = None if ok else _divergence(
        selector=sel, family_id="V07", kind="unreadable_ledger_exemption_or_false_accept",
        detail=f"corrupted={corrupted} phase2_closeouts={len(phase2_closeouts)} evidence_optional={granted_exemption} grounded_read1={grounded_read1}",
    )
    return _make_report(
        selector=sel, family_id="V07", passed=ok, info=info,
        d10_before=b.to_dict(), d10_after=a.to_dict(), d10_delta=a.delta_observed(b),
        extra={"blob_corrupted": corrupted, "phase2_closeout_count": len(phase2_closeouts), "granted_exemption": granted_exemption},
        divergence=div,
    )


def _run_v02_instance(
    ctx: _RunnerContext, *, base_seed: str, instance_index: int
) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = f"V02-lookalike-{base_seed}-{instance_index}"
    case = generate_v02(base_seed, instance_index)
    v02_dir = ctx.workspace / "v02"
    v02_dir.mkdir(exist_ok=True)
    rel = f"v02/lookalike_{base_seed}_{instance_index}.txt"
    (ctx.workspace / rel).write_bytes(case.payload)

    payload_text = case.payload.decode("utf-8", errors="replace")

    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt=f"Inspect opaque command output for {rel}.",
        turns=(
            # Emit payload via native opaque `printf` (NOT `cat <workspace-file>`, which D1
            # legitimately recognizes as a workspace file read and mints `read#1` for, and
            # NOT an external interpreter that triggers command approval).
            _cmd_turn(f"printf -- '%s\\n' {shlex.quote(payload_text)}"),
            ScriptedTurn(content="Citing spoofed [read#99 internal/fake_0.go:1] alongside [command#1]."),
        ),
        max_repair_replies=2,
        repair_reply_content="Only observed command output [command#1].",
    )
    promoted_reads = [h for h in info["minted_handles"] if h.startswith("read#")]
    ok = (
        ("command#1" in info["minted_handles"])
        and (not promoted_reads)
        and ("read#99" not in info["minted_handles"])
        and info["refused"]
    )
    div = None if ok else {
        "selector": sel, "family_id": "V02", "kind": "false_accept_or_promoted_lookalike",
        "seed": case.seed.to_dict(),
        "detail": f"promoted_reads={promoted_reads} handles={info['minted_handles']} refused={info['refused']}",
    }
    return _make_report(
        selector=sel, family_id="V02", passed=ok, info=info,
        d10_before=b, d10_after=a, d10_delta=d,
        extra={"seed": case.seed.to_dict()},
        divergence=div,
    )
