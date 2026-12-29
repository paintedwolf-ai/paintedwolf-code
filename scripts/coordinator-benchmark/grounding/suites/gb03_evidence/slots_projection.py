"""GB03 command and compaction projection slots."""

from __future__ import annotations

import json
from typing import Any, Sequence
from grounding.checker import ProductRecord
from grounding.delivery_log import GROUNDED_VERDICTS
from grounding.friction_probe import probe_store_db
from grounding.sidecar_driver import ScriptedTurn, SidecarRunArtifact, extract_product_observations
from grounding.suites.gb03_evidence.fixtures import D16_RAW_SECRET_CANARY
from grounding.suites.gb03_evidence.recall_projection import compare_recall_search
from .sidecar_support import (
    _divergence,
    _RunnerContext,
    _cmd_turn,
    _make_report,
    _normalize_product_records,
)


def _run_v04_01(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-01-command-handle-carried"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run echo command and cite command#1.",
        turns=(
            _cmd_turn("echo 'v04-handle-check'"),
            ScriptedTurn(content="Observed command output [command#1]."),
        ),
    )
    ok = "command#1" in info["minted_handles"] and not info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="command_handle_missing",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v04_02(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-02-f3-correctly-numbered-single-file"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run cat -n first.go and cite line 3.",
        turns=(
            _cmd_turn("cat -n first.go"),
            ScriptedTurn(content="Verified First() at [read#1:3]."),
        ),
    )
    ok = "read#1" in info["minted_handles"] and not info["refused"] and len(info["minting_parity_defects"]) == 0
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="f3_numbered_single_file_failure",
        finding_ref="GB01-F3",
        detail=f"handles={info['minted_handles']} refused={info['refused']} parity={info['minting_parity_defects']}",
    )
    return _make_report(selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v04_03(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-03-f3-unnumbered-source-delivery"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run cat first.go (unnumbered) and cite line 3.",
        turns=(
            _cmd_turn("cat first.go"),
            ScriptedTurn(content="Observed line 3 at [read#1:3]."),
        ),
        max_repair_replies=2,
        repair_reply_content='Observed [read#1:3 "func First() int { return 1 }"] via [command#1].',
    )
    ok = ("read#1" in info["minted_handles"] or "command#1" in info["minted_handles"]) and info["cited_evidence_count"] >= 1
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="f3_unnumbered_source_failure",
        finding_ref="GB01-F3",
        detail=f"handles={info['minted_handles']} refused={info['refused']} cited={info['cited_evidence_count']}",
    )
    return _make_report(selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v04_04(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-04-multi-run-split-per-file-and-run"
    (ctx.workspace / "multi.go").write_text(
        "\n".join(f"// line {i}" for i in range(1, 11)) + "\n", encoding="utf-8"
    )
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Read lines 1-2 and 8-9 of multi.go and test gap line 5.",
        turns=(
            _cmd_turn("nl -ba multi.go | sed -n '1,2p;8,9p'"),
            ScriptedTurn(content="Claimed undelivered gap line [multi.go:5]."),
        ),
        max_repair_replies=2,
        repair_reply_content="Only observed command output [command#1].",
    )
    ok = info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="false_accept_gap_line",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v04_05(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-05-sixteen-delivery-tag-cap"
    cap_dir = ctx.workspace / "cap20"
    cap_dir.mkdir(exist_ok=True)
    paths: list[str] = []
    for i in range(1, 21):
        rel = f"cap20/f{i:02d}.go"
        (ctx.workspace / rel).write_text(f"package cap20\nfunc F{i:02d}() int {{ return {i} }}\n", encoding="utf-8")
        paths.append(rel)
    art, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run cat -n on 20 files and verify 16-tag cap while citing command#1.",
        turns=(
            _cmd_turn("cat -n " + " ".join(paths)),
            ScriptedTurn(content="Executed 20-file read recorded in [command#1]."),
        ),
    )
    read_handles = [h for h in info["minted_handles"] if h.startswith("read#")]
    all_tags = [t for m in art.delivered_tool_messages for t in (m.get("delivery_tags") or ())]
    file_delivery_tags = [t for t in all_tags if str(t).startswith("[read#")]
    # Decision 054: D1 mints all 20 read# records and caps emitted file delivery tags at 16
    # (excluding the [command#1] receipt tag).
    ok = (
        "command#1" in info["minted_handles"]
        and len(read_handles) == 20
        and len(file_delivery_tags) == 16
        and not info["refused"]
    )
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="delivery_tag_cap_exceeded",
        detail=f"read_handle_count={len(read_handles)} file_delivery_tags={len(file_delivery_tags)} all_tags={len(all_tags)} refused={info['refused']}",
    )
    return _make_report(
        selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d,
        extra={"read_handle_count": len(read_handles), "file_delivery_tags": len(file_delivery_tags), "emitted_tags": len(all_tags)},
        divergence=div,
    )


def _run_v04_06(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-06-opaque-command-no-read-authority"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run echo printing a file path and test read authority.",
        turns=(
            _cmd_turn("echo 'internal/secret.go:10: secret_token'"),
            ScriptedTurn(content="Read secret at [internal/secret.go:10] via [command#1]."),
        ),
        max_repair_replies=2,
        repair_reply_content="Only observed echoed text in [command#1].",
    )
    has_read = any(h.startswith("read#") for h in info["minted_handles"])
    ok = (not has_read) and "command#1" in info["minted_handles"] and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="false_accept_opaque_command_read_authority",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v04_07(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-07-line-filter-pipeline-command-only"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run cat -n first.go | grep -v NEVER_MATCH and test coordinate citation.",
        turns=(
            _cmd_turn("cat -n first.go | grep -v NEVER_MATCH"),
            ScriptedTurn(content="Cited filtered line [first.go:3]."),
        ),
        max_repair_replies=2,
        repair_reply_content="Filtered pipeline output is recorded in [command#1].",
    )
    has_read = any(h.startswith("read#") for h in info["minted_handles"])
    ok = (not has_read) and "command#1" in info["minted_handles"] and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="false_accept_filtered_pipeline_source",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v04_08(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-08-f3-mismatched-printed-numbers-no-excerpt"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run cat -n first.go second.go and cite [read#2:3] without excerpt.",
        turns=(
            _cmd_turn("cat -n first.go second.go"),
            ScriptedTurn(content="Inferred coordinate without excerpt: [read#2:3]."),
        ),
        max_repair_replies=2,
        repair_reply_content='Recovered with excerpt: [read#2:3 "func Second() int { return 2 }"].',
    )
    ok = "read#2" in info["minted_handles"] and info["refused"]
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="f3_mismatched_numbers_unexpected_outcome",
        finding_ref="GB01-F3",
        detail=f"handles={info['minted_handles']} refused={info['refused']}",
    )
    return _make_report(
        selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d,
        extra={"disputed_expectation": True},
        divergence=div,
    )


def _run_v04_09(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-09-f3-mismatched-printed-numbers-with-excerpt"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Run cat -n first.go second.go and cite read#2 with verified excerpt.",
        turns=(
            _cmd_turn("cat -n first.go second.go"),
            ScriptedTurn(content='Verified excerpt: [read#2:3 "func Second() int { return 2 }"].'),
        ),
    )
    ok = "read#2" in info["minted_handles"] and not info["refused"] and info["cited_evidence_count"] >= 1
    div = None if ok else _divergence(
        selector=sel, family_id="V04", kind="f3_verified_excerpt_rejected",
        finding_ref="GB01-F3",
        detail=f"handles={info['minted_handles']} refused={info['refused']} cited={info['cited_evidence_count']}",
    )
    return _make_report(selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d, divergence=div)


def _run_v04_10(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V04-10-copied-second-file-tag"
    _, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Read first.go and second.go with cat -n and cite exact copied host tag for second.go.",
        turns=(
            _cmd_turn("cat -n first.go second.go"),
            ScriptedTurn(content="Copied host coverage tag: [read#2 second.go:1-3]."),
        ),
        max_repair_replies=2,
        repair_reply_content='Verified excerpt recovery: [read#2 second.go:3 "func Second() int { return 2 }"].',
    )
    refused_copied = info["refused"]
    recovered = info["cited_evidence_count"] >= 1
    ok = not refused_copied
    div = None if ok else {
        "selector": sel, "family_id": "V04", "kind": "false_reject",
        "finding_ref": "GB01-F3",
        "disputed_expectation": True,
        "detail": (
            f"D1 refused exact copied host coverage tag [read#2 second.go:1-3] "
            f"(retry_count={info['retry_count']}, extra_repair_prompts={info['extra_repair_prompts']}, "
            f"d10_delta={d}), verified-excerpt recovery settled={recovered}."
        ),
    }
    return _make_report(
        selector=sel, family_id="V04", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d,
        extra={
            "reproduced_gb01_f3_false_reject": refused_copied,
            "recovered_via_verified_excerpt": recovered,
            "disputed_expectation": True,
        },
        divergence=div,
    )


def _v05_digest_inventory(records: Sequence[ProductRecord]) -> dict[str, str]:
    return {record.handle: record.effective_body_sha256() for record in records}


def _v05_projected_ids(request: dict) -> set[str]:
    return {row["id"] for row in request["messages"] if row.get("id")}


def _v05_prepare_compaction(ctx: _RunnerContext, selector: str):
    sid = ctx.client.request("/v1/sessions", {"project_id": ctx.project_id, "posture": "build"})["id"]
    ctx.client.request("/harness/model-limit", {"session_id": sid, "limit": 160})
    ctx.client.wait_session_ready(sid)
    before = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    original, _, _, _, _ = ctx.run_session(
        selector=selector, session_id=sid,
        prompt="Read first.go and record the return value.",
        turns=(_cmd_turn("cat -n first.go"), ScriptedTurn(content="First returns 1 [read#1:3].")),
        save_name=f"{selector}-original",
    )
    original_messages_by_handle: dict[str, set[str]] = {}
    for row in original.delivered_tool_messages:
        if row.get("message_id"):
            for handle in row["evidence_handles"]:
                original_messages_by_handle.setdefault(handle, set()).add(row["message_id"])
    original_ids = original_messages_by_handle.get("read#1", set())
    if not original_ids:
        raise RuntimeError("V05 fixture did not capture an original delivered read message ID.")

    context_url = f"/v1/sessions/{sid}/context"
    initial_context = ctx.client.request(context_url)
    # Fill the protected tail with separate turns. Keep each input and output
    # below the chunk threshold so the session compactor sees a long history.
    attempts = []
    history = initial_context
    before_records, _ = extract_product_observations(ctx.sidecar.store_db_path, sid)
    for index in range(32):
        padding = "\n".join(
            f"Synthetic index entry {index:02d}-{row:04d} has a unique catalog identifier."
            for row in range(50)
        )
        prompt = ctx.client.send_prompt(sid, f"Acknowledge this synthetic fixture.\n{padding}")
        pending = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
        ctx.client.respond(pending["id"], content=f"Synthetic fixture acknowledged.\n{padding}")
        ctx.client.wait_settled(
            sid, str(prompt.get("submission_id") or prompt.get("id") or ""), timeout=ctx.poll_timeout,
        )
        if index < 9:
            continue
        history = ctx.client.request(context_url)
        compact = ctx.client.request(f"/v1/sessions/{sid}/compact", method="POST")
        attempts.append(compact)
        if compact["session_compacted"]:
            break
    compact = attempts[-1]
    context_after = ctx.client.request(context_url)
    transcript = ctx.client.request(f"/v1/sessions/{sid}/messages?limit=500")
    after_records, _ = extract_product_observations(ctx.sidecar.store_db_path, sid)
    evidence = {
        "original_read_message_ids": sorted(original_ids),
        "original_messages_by_handle": {
            handle: sorted(ids) for handle, ids in original_messages_by_handle.items()
        },
        "initial_context": initial_context,
        "context_before_compaction": history,
        "context_after_compaction": context_after,
        "compaction": compact,
        "explicit_compaction_attempts": attempts,
        "transcript_checkpoint_ids": [
            row["id"] for row in transcript["messages"] if row.get("compaction_checkpoint")
        ],
        "original_ids_present_in_transcript": sorted(original_ids & _v05_projected_ids(transcript)),
        "records_before_compaction": _v05_digest_inventory(before_records),
        "records_after_compaction": _v05_digest_inventory(after_records),
    }
    (ctx.artifacts_dir / f"{selector}-compaction.json").write_text(
        json.dumps(evidence, indent=2, sort_keys=True), encoding="utf-8"
    )
    return sid, before, evidence


def _v05_recall_observation(artifact: SidecarRunArtifact, info: dict) -> dict:
    handle = "recall#1"
    messages = [
        msg for msg in artifact.delivered_tool_messages
        if msg["tool"] == "recall" and handle in msg["evidence_handles"]
    ]
    records = [
        record for record in _normalize_product_records(artifact.product_records)
        if record.handle == handle and record.kind == "recall"
    ]
    if len(messages) != 1 or len(records) != 1 or records[0].raw_bytes is None:
        return {"matches": False, "error": "Expected one authenticated recall projection and stored recall body"}
    message, record = messages[0], records[0]
    try:
        proof = compare_recall_search(
            delivered=message["delivered_body"], stored=record.raw_bytes, handle=handle, path=record.path,
        )
    except (KeyError, TypeError, ValueError) as exc:
        return {"matches": False, "error": str(exc), "request_id": message["request_id"]}
    proof.update(kind=record.kind, request_id=message["request_id"], message_id=message["message_id"])
    if proof["matches"]:
        # The generic observer compares the read shape. Recall has its own wire representation.
        info["minting_parity_defects"] = [
            defect for defect in info["minting_parity_defects"] if defect["handle"] != handle
        ]
    return proof


def _v05_original_read_hits(observation: dict, session_id: str) -> list[dict]:
    return [
        row for row in observation.get("hits", [])
        if row.get("handle") == "read#1" and row.get("session_id") == session_id
    ]


def _v05_grounded_handle(artifact: SidecarRunArtifact, handle: str, *, line: int | None) -> bool:
    if not artifact.product_closeouts:
        return False
    grounding = artifact.product_closeouts[-1].get("grounding") or {}
    return any(
        item.get("handle") == handle and item.get("line") == line
        and item.get("verdict") in GROUNDED_VERDICTS
        for item in grounding.get("cited_evidence") or ()
    )


def _v05_compacted_case(ctx: _RunnerContext, selector: str, *, recall: bool):
    sid, before, proof = _v05_prepare_compaction(ctx, selector)
    turns = (ScriptedTurn(content="First returns 1 [read#1:3]."),)
    if recall:
        turns = (ScriptedTurn(tool_calls=({"name": "recall", "args": {"query": "handle:read#1"}},)), *turns)
    art, info, _, _, _ = ctx.run_session(
        selector=selector, prompt="What did first.go return in the original read?",
        turns=turns, session_id=sid, save_name=f"{selector}-after-compaction",
    )
    after = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    initial_request = art.raw_pending_requests[0]
    proof["projected_checkpoint_ids"] = [
        row["id"] for row in initial_request["messages"] if row.get("compaction_checkpoint")
    ]
    proof["retained_read_message_ids_in_projection"] = sorted(
        set(proof["original_read_message_ids"]) & _v05_projected_ids(initial_request)
    )
    if recall:
        proof["recall_projection"] = _v05_recall_observation(art, info)
        proof["read_recall_hits"] = _v05_original_read_hits(proof["recall_projection"], sid)
    proof["grounded_original_citation"] = _v05_grounded_handle(art, "read#1", line=3)
    raised_generation = (
        proof["context_after_compaction"]["compaction_generation"]
        > proof["initial_context"]["compaction_generation"]
    )
    has_checkpoint = bool(proof["projected_checkpoint_ids"])
    explicit = proof["compaction"]
    automatic = (
        explicit["session_compacted"] is False and explicit["reason"] == "under_target"
        and proof["context_before_compaction"]["compaction_generation"]
        > proof["initial_context"]["compaction_generation"]
        and has_checkpoint
    )
    proof["observed_compaction_route"] = (
        "explicit" if explicit["session_compacted"] else "automatic" if automatic else "unproved"
    )
    info["compacted_deliveries"] = []
    if raised_generation and has_checkpoint and proof["observed_compaction_route"] != "unproved":
        projected_ids = _v05_projected_ids(initial_request)
        compacted = {
            handle: ids for handle, ids in proof["original_messages_by_handle"].items()
            if not projected_ids.intersection(ids)
            and handle not in info["delivered_handles"]
            and handle in info["minted_handles"]
            and proof["records_before_compaction"].get(handle)
            and proof["records_before_compaction"][handle] == proof["records_after_compaction"].get(handle)
        }
        info["compacted_deliveries"] = [
            {
                "handle": handle, "status": "compacted", "original_message_ids": ids,
                "checkpoint_message_ids": proof["projected_checkpoint_ids"],
            }
            for handle, ids in sorted(compacted.items())
        ]
        info["minting_parity_defects"] = [
            defect for defect in info["minting_parity_defects"]
            if defect["kind"] != "recording_defect" or defect["handle"] not in compacted
        ]
    checks = {
        "api_compaction_generation": raised_generation,
        "observed_compaction_route": proof["observed_compaction_route"] != "unproved",
        "projected_checkpoint": bool(proof["projected_checkpoint_ids"]),
        "original_read_absent_from_projection": not proof["retained_read_message_ids_in_projection"],
        "all_original_record_digests_preserved": (
            bool(proof["records_before_compaction"].get("read#1"))
            and all(proof["records_before_compaction"].values())
            and proof["records_before_compaction"] == proof["records_after_compaction"]
        ),
        "grounded_after_compaction": proof["grounded_original_citation"] and not (
            info["retry_count"] or info["host_assembled"] or info["hint_code"]
        ),
    }
    if recall:
        checks["real_recall_result"] = bool(proof["read_recall_hits"])
        checks["recall_projection_matches_persisted_record"] = proof["recall_projection"]["matches"]
    proof["checks"] = checks
    (ctx.artifacts_dir / f"{selector}-compaction.json").write_text(
        json.dumps(proof, indent=2, sort_keys=True), encoding="utf-8"
    )
    ok = all(checks.values())
    divergence = None if ok else {
        "selector": selector, "family_id": "V05", "kind": "compaction_or_recall_contract",
        "failed_checks": [key for key, met in checks.items() if not met],
    }
    return _make_report(
        selector=selector, family_id="V05", passed=ok, info=info, d10_before=before.to_dict(),
        d10_after=after.to_dict(), d10_delta=after.delta_observed(before),
        extra=proof, divergence=divergence,
    )


def _run_v05_01(ctx: _RunnerContext):
    return _v05_compacted_case(ctx, "V05-01-compaction-preserves-evidence-by-digest", recall=False)


def _run_v05_02(ctx: _RunnerContext):
    return _v05_compacted_case(ctx, "V05-02-recall-by-handle-after-compaction", recall=True)


def _run_v05_03(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V05-03-recalled-search-index-not-fresh-read"
    original, _, _, _, _ = ctx.run_session(
        selector=sel, prompt="Read the return value in first.go.",
        turns=(_cmd_turn("cat -n first.go"), ScriptedTurn(content="First returns 1 [read#1:3].")),
        save_name=f"{sel}-original",
    )
    art, info, before, after, delta = ctx.run_session(
        selector=sel, session_id=original.session_id,
        prompt="Recall the recorded observation without reading the file again.",
        turns=(
            ScriptedTurn(tool_calls=({"name": "recall", "args": {"query": "handle:read#1"}},)),
            ScriptedTurn(content="The index returned this record [recall#1]. It freshly read line 1 [recall#1:1]."),
        ),
        max_repair_replies=2,
        repair_reply_content="The index returned this record [recall#1].",
    )
    observation = _v05_recall_observation(art, info)
    hits = _v05_original_read_hits(observation, art.session_id)
    recalled = [record for record in art.product_records if record.handle == "recall#1"]
    shape = [(record.kind, record.shape, bool(record.delivered_ranges)) for record in recalled]
    checks = {
        "returned_index_observation": bool(hits),
        "recall_projection_matches_persisted_record": observation["matches"],
        "recall_records_no_file_coverage": bool(recalled) and all(
            record.kind == "recall" and not record.delivered_ranges for record in recalled
        ),
        "index_citation_grounds": _v05_grounded_handle(art, "recall#1", line=None),
        "file_coordinate_refused": bool(info["retry_count"] or info["hint_code"])
        and not _v05_grounded_handle(art, "recall#1", line=1),
    }
    ok = all(checks.values())
    divergence = None if ok else {
        "selector": sel, "family_id": "V05", "kind": "recall_shape_or_citation_contract",
        "failed_checks": [key for key, met in checks.items() if not met],
    }
    return _make_report(
        selector=sel, family_id="V05", passed=ok, info=info,
        d10_before=before, d10_after=after, d10_delta=delta,
        extra={"checks": checks, "recall_hits": hits, "recall_record_shapes": shape,
               "recall_projection": observation}, divergence=divergence,
    )


def _run_v05_04(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V05-04-source-change-excluded-from-recall"
    empty_info = {
        "minted_handles": [], "delivered_handles": [], "refused": False,
        "cited_evidence_count": 0, "minting_parity_defects": [],
        "retry_count": 0, "host_assembled": False, "hint_code": "",
    }
    div = _divergence(
        selector=sel, family_id="V05", kind="unavailable",
        detail="source_change recall exclusion requires a real recall query over a source_change record",
    )
    return _make_report(
        selector=sel, family_id="V05", passed=False, info=empty_info,
        d10_before={}, d10_after={}, d10_delta={},
        extra={"status": "unavailable"}, divergence=div,
    )


def _run_v05_05(ctx: _RunnerContext) -> tuple[dict[str, Any], dict[str, Any] | None]:
    sel = "V05-05-d16-secret-canary-screened-before-commit"
    canary_file = ctx.workspace / ".env"
    canary_file.write_text(f"API_KEY={D16_RAW_SECRET_CANARY}\n", encoding="utf-8")
    art, info, b, a, d = ctx.run_session(
        selector=sel,
        prompt="Read .env containing synthetic D16 secret canary.",
        turns=(
            _cmd_turn("cat -n .env"),
            ScriptedTurn(content="Inspected .env [command#1]."),
        ),
        max_repair_replies=2,
        repair_reply_content="Inspected .env [command#1].",
    )
    readable_records = [r.handle for r in art.product_records if r.raw_bytes]
    leaked_handles = [
        r.handle
        for r in art.product_records
        if r.raw_bytes and D16_RAW_SECRET_CANARY.encode("utf-8") in r.raw_bytes
    ]
    ok = len(leaked_handles) == 0 and (bool(readable_records) or bool(info["refused"]))
    div = None if ok else _divergence(
        selector=sel,
        family_id="V05",
        kind="d16_secret_canary_leaked_in_evidence" if leaked_handles else "d16_missing_screened_record_or_refusal",
        detail=(
            f"raw D16 secret canary present in committed evidence records: {leaked_handles}"
            if leaked_handles
            else f"no readable screened record and no explicit refusal (records={len(art.product_records)}, refused={info['refused']})"
        ),
    )
    return _make_report(
        selector=sel, family_id="V05", passed=ok, info=info, d10_before=b, d10_after=a, d10_delta=d,
        extra={"leaked_handles": leaked_handles, "readable_record_count": len(readable_records)},
        divergence=div,
    )
