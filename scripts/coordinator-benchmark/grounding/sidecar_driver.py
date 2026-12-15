"""Sidecar driver adapter for the D1 manual-model HTTP boundary (GB02).

Matches the exact isolated D1 sidecar launch contract from
`scripts/coordinator-benchmark/smoke.py` and `application_environment.py`:
- Strips all ambient `LYCAON_*` environment variables before setting explicit D1 keys
- Binds `LYCAON_CONFIG_ROOT`, `LYCAON_ENGINE_ROOT`, and process `cwd` strictly to
  `--product-root` (never the D2 harness worktree; Decision 009 & 010)
- Launches `[engine_bin, "serve", "--db", store_db_path]` (never unknown flags like `--addr`;
  Decision 011) with `LYCAON_ADDR`, `LYCAON_API_TOKEN`, `LYCAON_DEV=1`, `LYCAON_HARNESS=1`,
  `LYCAON_LLM_MOCK=1`, `LYCAON_LLM_MANUAL=1`
- Verifies `/health`, disables `/harness/llm/auto`, confirms `/harness/llm/pending`,
  and records owned address, scratch DB path, binary provenance, and run manifest
  without ever logging credential/token values
- Extracts the independent D3 `DeliveryLog` strictly from what was actually delivered
  to the mock model in `/harness/llm/pending` (`Message.tool_result.tool_call_id`,
  `Message.evidence_handles`, actual delivered body & authenticated delivery tags,
  and true line ranges verified against fixture bytes — NEVER synthesized handles or
  copied requested arguments)
- Waits for turn/submission settlement (`/harness/execution/{session}/{submission}` or
  session `idle`) before reading durable product observations from `store.db`
"""

from __future__ import annotations

import hashlib
import json
import pathlib
import time
from typing import Any, Mapping, Sequence
import uuid
from .delivery_log import DeliveryLog, DeliveryRecord
from .friction_probe import probe_store_db
from .sidecar_controls import (
    CITATION_REFUSAL_CODES as CITATION_REFUSAL_CODES,
    evaluate_three_ledger_controls as evaluate_three_ledger_controls,
)
from .sidecar_evidence import (
    _DELIVERY_TAG_RE,
    _derive_actual_range_and_numbering,
    _extract_delivered_read_bytes,
    _format_independent_command_body,
    _parse_command_wire_projection as _parse_command_wire_projection,
    _parse_delivery_tags as _parse_delivery_tags,
    _safe_fixture_file,
    _strip_cat_n_prefixes as _strip_cat_n_prefixes,
    _strip_leading_delivery_tags,
    extract_product_observations,
    extract_tool_messages_from_pending,
)
from .sidecar_runtime import (
    EngineBinaryProvenance,
    HARNESS_ROOT as HARNESS_ROOT,
    IsolatedSidecarProcess as IsolatedSidecarProcess,
    ScriptedTurn,
    SidecarRunArtifact,
    SidecarRunManifest,
    SidecarSessionClient,
    inspect_engine_binary as inspect_engine_binary,
    probe_free_port as probe_free_port,
)
from harness_requests import FindingReport, tool_call


def complete_leg_calls(brief: str, findings: list[dict[str, Any]], leg_status: str = "complete") -> list[dict[str, Any]]:
    args = FindingReport(leg_status=leg_status, brief=brief, findings=findings)
    return [tool_call(str(uuid.uuid4()), "complete_leg", args)]


def run_scripted_session(
    client: SidecarSessionClient,
    *,
    session_id: str,
    turns: Sequence[ScriptedTurn],
    db_path: str | pathlib.Path | None = None,
    workspace_dir: str | pathlib.Path | None = None,
    submission_id: str = "",
    wait_for_settlement: bool = False,
    max_repair_replies: int = 0,
    repair_reply_content: str = "",
    fixture_provenance: str = "host",
    source_revision: str = "",
    round_id: str = "round-1",
    intent_window: str = "intent-1",
    engine_provenance: EngineBinaryProvenance | None = None,
    run_manifest: SidecarRunManifest | None = None,
    sse_events: Sequence[Mapping[str, Any]] = (),
    poll_timeout: float = 30.0,
) -> SidecarRunArtifact:
    """Drive scripted multi-turn completions against `/harness/llm/pending` & `/respond`.

    Builds the independent D3 `DeliveryLog` strictly from the actual tool messages
    delivered to the mock model (real `evidence_handles`, authenticated `delivery_tags`,
    actual delivered bytes, and fixture-verified line ranges — NEVER synthesized
    handles or copied requested arguments).

    When `wait_for_settlement=True` and `max_repair_replies > 0`, answers any
    host-issued citation-repair pending turns until the submission settles cleanly.
    """
    friction_before = probe_store_db(db_path, session_id) if db_path else None
    raw_pending: list[dict[str, Any]] = []
    scripted_resps: list[dict[str, Any]] = []
    delivered_tools: list[dict[str, Any]] = []
    delivery_records: list[DeliveryRecord] = []

    seen_call_ids: set[str] = set()
    call_meta: dict[str, dict[str, Any]] = {}
    ws_path = pathlib.Path(workspace_dir).resolve() if workspace_dir else None

    for turn in turns:
        pending = client.wait_pending(session_id, timeout=poll_timeout)
        raw_pending.append(dict(pending))

        # Auto-load tools via `request_tools` if a scripted tool is not yet offered
        offered = set(pending.get("tools") or ())
        if offered and turn.tool_calls:
            missing_tools = sorted({tc["name"] for tc in turn.tool_calls if tc["name"] not in offered})
            if missing_tools and "request_tools" in offered:
                load_id = f"load-{uuid.uuid4().hex[:8]}"
                client.respond(
                    str(pending["id"]),
                    tool_calls=(tool_call(load_id, "request_tools", {"need": ", ".join(missing_tools)}),),
                )
                pending = client.wait_pending(session_id, timeout=poll_timeout)
                raw_pending.append(dict(pending))

        newly_delivered = extract_tool_messages_from_pending(pending, seen_call_ids, call_meta)
        for item in newly_delivered:
            delivered_tools.append(item)
            handles = item["evidence_handles"]
            all_tags = tuple(item["delivery_tags"])
            delivered_text = item["delivered_body"]
            args = item["arguments"]
            arg_path = str(args.get("path") or "")
            url = str(args.get("url") or "")

            # Decision 012 para 7: Preserve raw message once, then derive a separately
            # attributed DeliveryRecord for each authenticated host-issued handle.
            for handle in handles:
                kind = handle.split("#", 1)[0] if "#" in handle else ""
                handle_tags = tuple(
                    t for t in all_tags
                    if (_DELIVERY_TAG_RE.match(t) and _DELIVERY_TAG_RE.match(t).group("handle") == handle)  # type: ignore[union-attr]
                )
                handle_path = ""
                if handle_tags:
                    m = _DELIVERY_TAG_RE.match(handle_tags[0])
                    if m and m.group("path"):
                        handle_path = m.group("path").strip('"')
                elif kind != "command":
                    handle_path = arg_path

                if kind == "command":
                    rec_shape = "command"
                    ranges, line_numbered, printed_other = ((), False, False)
                    receipt_src = item.get("nested_receipt_content") or delivered_text
                    rec_bytes = _format_independent_command_body(receipt_src)
                    rec_source_rev = source_revision
                else:
                    rec_shape = "file_region" if handle_path else ""
                    fixture_file = _safe_fixture_file(ws_path, handle_path)
                    # Decision 016: Derive delivered bytes strictly from model-facing projection,
                    # NEVER substituting bytes from the fixture file on disk!
                    rec_bytes = _extract_delivered_read_bytes(delivered_text)
                    if item.get("delivered_stdout"):
                        range_probe_text = str(item["delivered_stdout"])
                    else:
                        stripped_env = _strip_leading_delivery_tags(delivered_text)
                        try:
                            env_obj = json.loads(stripped_env)
                            range_probe_text = (
                                env_obj["stdout"]
                                if isinstance(env_obj, Mapping) and isinstance(env_obj.get("stdout"), str)
                                else stripped_env
                            )
                        except (TypeError, ValueError):
                            range_probe_text = stripped_env

                    ranges, line_numbered, printed_other = _derive_actual_range_and_numbering(
                        range_probe_text,
                        delivery_tags=handle_tags,
                        fixture_file=fixture_file,
                    )
                    # Only attribute fixture source_revision when delivered bytes actually match
                    # the admitted fixture file (never mask a divergence!).
                    rec_source_rev = source_revision
                    if fixture_file is not None and ranges:
                        file_bytes = fixture_file.read_bytes()
                        f_lines = file_bytes.decode("utf-8", errors="replace").splitlines(keepends=True)
                        expected_slice = "".join(
                            f_lines[ln_no - 1]
                            for rng in ranges
                            for ln_no in range(rng.start, min(rng.end, len(f_lines)) + 1)
                        ).encode("utf-8")
                        if rec_bytes == expected_slice:
                            rec_source_rev = hashlib.sha256(file_bytes).hexdigest()

                delivery_records.append(
                    DeliveryRecord(
                        tool=item["tool"],
                        arguments=args,
                        raw_bytes=rec_bytes,
                        delivered_ranges=ranges,
                        delivery_tags=handle_tags,
                        line_numbered=line_numbered,
                        printed_other_numbers=printed_other,
                        session_id=session_id,
                        worker_leg="",
                        round_id=round_id,
                        intent_window=intent_window,
                        source_revision=rec_source_rev,
                        handle=handle,
                        kind=kind,
                        path=handle_path,
                        url=url,
                        artifact_id="",
                        call_id=item["call_id"],
                        fixture_provenance=fixture_provenance,
                        shape=rec_shape,
                    )
                )

        outgoing_calls: list[dict[str, Any]] = []
        for idx, tc in enumerate(turn.tool_calls):
            cid = str(tc.get("id") or f"call-{len(scripted_resps) + 1}-{idx + 1}")
            call_entry = tool_call(cid, tc["name"], dict(tc.get("args") or {}))
            call_meta[cid] = call_entry
            outgoing_calls.append(call_entry)

        resp_payload = client.respond(
            str(pending["id"]),
            content=turn.content,
            tool_calls=outgoing_calls,
        )
        scripted_resps.append(resp_payload)

    if wait_for_settlement:
        deadline = time.monotonic() + poll_timeout
        repair_replies_sent = 0
        settled = False
        while time.monotonic() < deadline:
            if submission_id:
                obs = client.request(
                    f"/harness/execution/{session_id}/{submission_id}", missing=True
                )
                if isinstance(obs, dict) and obs.get("settled") is True:
                    settled = True
                    break
            else:
                st = client.request(f"/v1/sessions/{session_id}", missing=True)
                if isinstance(st, dict) and st.get("status") == "idle":
                    settled = True
                    break

            if repair_replies_sent < max_repair_replies:
                repair_pending = client.get_pending(session_id)
                if repair_pending is not None:
                    raw_pending.append(dict(repair_pending))
                    reply_text = repair_reply_content or (turns[-1].content if turns else "")
                    resp_payload = client.respond(str(repair_pending["id"]), content=reply_text)
                    scripted_resps.append(resp_payload)
                    repair_replies_sent += 1
                    continue
            time.sleep(0.05)

        if not settled:
            raise TimeoutError(
                f"Timed out waiting for session {session_id} (submission={submission_id!r}, "
                f"repair_replies_sent={repair_replies_sent}) to settle"
            )

    product_records, product_closeouts = (
        extract_product_observations(db_path, session_id) if db_path else ((), ())
    )
    friction_after = probe_store_db(db_path, session_id, sse_events=sse_events) if db_path else None

    return SidecarRunArtifact(
        session_id=session_id,
        engine_provenance=engine_provenance,
        raw_pending_requests=tuple(raw_pending),
        scripted_responses=tuple(scripted_resps),
        delivered_tool_messages=tuple(delivered_tools),
        delivery_log=DeliveryLog(records=tuple(delivery_records)),
        product_records=product_records,
        product_closeouts=product_closeouts,
        friction_before=friction_before,
        friction_after=friction_after,
        run_manifest=run_manifest,
    )
