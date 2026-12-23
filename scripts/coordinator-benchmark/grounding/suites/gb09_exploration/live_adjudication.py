"""Adjudicate model-visible grounding refusals from actual provider projections."""
from __future__ import annotations

from dataclasses import asdict
import json
from pathlib import Path
from vocab_catalog import load_wire_enum_group, require_live_policy_codes

from grounding.delivery_log import DeliveryLog, DeliveryRecord
from grounding.reference_resolver import ADMITTED_URL_KINDS, Citation, PermittedScope, has_citable_observation, parse_handle, resolve_citation
from grounding.sidecar_driver import (
    _DELIVERY_TAG_RE,
    _derive_actual_range_and_numbering,
    _parse_command_wire_projection,
    _parse_delivery_tags,
    _strip_cat_n_prefixes,
)

_CITATION_CODES = require_live_policy_codes(frozenset({
    "WORKER_EVIDENCE_HANDLE_UNKNOWN", "WORKER_EXCERPT_HANDLE_MISMATCH",
    "WORKER_URL_NOT_OBSERVED", "SYNTH_HANDLE_NOT_IN_LEGS", "SYNTH_URL_NOT_OBSERVED",
    "SYNTH_CITATION_UNVERIFIABLE", "INVEST_HANDLE_NOT_OBSERVED", "INVEST_URL_NOT_OBSERVED",
    "INVEST_CITATION_UNVERIFIABLE",
}))
_REQUIRED_CODES = require_live_policy_codes(frozenset({"SYNTH_CITATIONS_REQUIRED", "INVEST_CITATIONS_REQUIRED"}))


def _citations(args: dict) -> list[Citation]:
    locations = list(args.get("cited_evidence") or ())
    for item in args.get("findings") or ():
        locations.extend(item.get("where") or [item])
    citations = []
    for item in locations:
        handle, path = item.get("evidence", ""), item.get("path", "")
        if not handle and not path:
            continue
        kind = "handle_path" if handle and path else "handle" if handle else "path_coord"
        citations.append(Citation(
            kind, handle=handle, path=path, start_line=item.get("line") or None,
            end_line=item.get("end_line") or None, excerpt=item.get("excerpt", ""),
        ))
    citations.extend(Citation("url", url=url) for url in (args.get("cited_urls") or ()))
    return citations


def _provider_delivery(message: dict, witness: dict, session: str, leg: str) -> list[DeliveryRecord]:
    fresh = message["content"]
    if not isinstance(fresh, str):
        return []
    content = fresh.removeprefix("Data from tool:\n")
    separated = _parse_command_wire_projection(content)
    if separated is not None:
        metadata, source = separated
        metadata = metadata.lstrip("\r\n").removeprefix("Command result metadata:\n")
    else:
        metadata, _, _ = content.partition("\n\nData from host (tool_feedback):\n")
        source = metadata
    leading = []
    lines = metadata.lstrip("\r\n").splitlines(keepends=True)
    for line in lines:
        if not _DELIVERY_TAG_RE.fullmatch(line.strip()):
            break
        leading.append(line)
    tags = _parse_delivery_tags("".join(leading), witness["handles"])
    typed_url = ""
    if separated is None:
        source = "".join(lines[len(leading):])
        try:
            value = json.loads(source)
        except ValueError:
            value = None
        if isinstance(value, dict):
            final_url = value.get("final_url") or value.get("url")
            if isinstance(final_url, str) and final_url.startswith(("https://", "http://")):
                typed_url = final_url
            if isinstance(value.get("stdout"), str):
                source = value["stdout"]
    records = []
    for tag in tags:
        match = _DELIVERY_TAG_RE.fullmatch(tag)
        handle = match.group("handle")
        parsed = parse_handle(handle)
        if parsed is None:
            continue
        _, kind, _ = parsed
        path = (match.group("path") or "").strip('"')
        url = path if path.startswith(("https://", "http://")) else typed_url if kind in ADMITTED_URL_KINDS else ""
        if url:
            path = ""
        ranges, numbered, mismatch = _derive_actual_range_and_numbering(source, delivery_tags=(tag,))
        raw = source.encode()
        if path and not (numbered or mismatch):
            raw = _strip_cat_n_prefixes(source)
        records.append(DeliveryRecord(
            tool=witness["tool"], arguments=witness["args"], raw_bytes=raw,
            delivered_ranges=ranges, delivery_tags=(tag,), line_numbered=numbered,
            printed_other_numbers=mismatch, session_id=session, worker_leg=leg, round_id="",
            intent_window="", source_revision="", handle=handle, kind=kind, path=path, url=url,
            artifact_id="", call_id=witness["call_id"], fixture_provenance="live_provider_projection",
            shape="file_region" if path else "command" if kind == "command" else "",
            trust=witness["trust"],
        ))
    return records


def adjudicate_refusals(receipt: dict, call_joins: list[dict], wire: Path) -> list[dict]:
    """Report a justified rejection, false rejection or explicit unresolved observation."""
    sessions = receipt.get("sessions", {})
    witness = receipt.get("delivery_witness", {})
    owners = {row["id"]: row["session_id"] for row in receipt.get("host_model_calls", [])}
    projections = {session: [] for session in sessions}
    conversation_callers = load_wire_enum_group("LLMCaller", "conversation")
    for ordinal, call in enumerate(call_joins):
        session = owners.get(call["host_call_id"])
        if session in projections and call["caller"] in conversation_callers:
            path = wire / f"{call['reservation_id']}-request.json"
            projections[session].append((ordinal, call["reservation_id"], json.loads(path.read_bytes())["messages"]))
    tools = {
        session: {item["call_id"]: item for item in rows} for session, rows in witness.get("tools_by_session", {}).items()
    }
    jobs = witness.get("worker_jobs", ())
    outcomes = []
    for session, facts in sessions.items():
        leg = next((job["leg_id"] or "" for job in jobs if job["child_session_id"] == session), "")
        scope = PermittedScope(session_id=session, worker_leg=leg, platform=receipt["provenance"]["platform"])
        for refusal in facts["tool_refusals"]:
            outcome = {
                "session_id": session, "message_id": refusal["message_id"],
                "refused_call_id": refusal.get("tool_call_id"), "codes": refusal.get("codes", []),
                "tool": refusal.get("tool"),
            }
            outcome.update(_adjudicate_one(refusal, projections, tools, scope, jobs))
            outcomes.append(outcome)
        typed_codes = {code for row in facts["tool_refusals"] for code in row.get("codes", ())}
        for refusal in facts["refusals"]:
            observation = refusal["grounding"]
            hint = observation.get("hint_code")
            envelope = {"session_id": session, "message_id": refusal["message_id"], "codes": [hint]}
            # AC-CLO-05 assembles an uncited answer without submitting a repair to the model.
            if (
                hint in _REQUIRED_CODES and observation.get("host_assembled") is True
                and observation.get("retry_count", 0) == 0
            ):
                outcomes.append({**envelope, "verdict": "host_assembly_without_retry"})
            elif hint and hint not in typed_codes:
                outcomes.append({
                    **envelope, "verdict": "unresolved", "reason": "closeout_without_originating_typed_attempt",
                })
    return outcomes


def _scoped_deliveries(messages: list[dict], observations: dict, session: str, leg: str) -> tuple[list, set]:
    deliveries = []
    unmatched = set()
    for message in messages:
        if message.get("role") != "tool":
            continue
        witness = observations.get(message.get("tool_call_id"))
        if witness:
            observed = _provider_delivery(message, witness, session, leg)
            deliveries.extend(observed)
            unmatched.update(set(witness["handles"]) - {item.handle for item in observed})
    return deliveries, unmatched


def _adjudicate_one(refusal: dict, projections: dict, tools: dict, scope: PermittedScope, jobs) -> dict:
    codes = set(refusal.get("codes", ()))
    if not codes & (_CITATION_CODES | _REQUIRED_CODES):
        return {"verdict": "unresolved", "reason": "outside_supported_typed_citation_codes"}
    session = scope.session_id
    own_tools = tools.get(session, {})
    refused_id = refusal.get("tool_call_id")
    for ordinal, reservation, messages in projections[session]:
        if not any(m.get("role") == "tool" and m.get("tool_call_id") == refused_id for m in messages):
            continue
        attempt = next((idx for idx, message in enumerate(messages)
                        if any(row.get("id") == refused_id for row in message.get("tool_calls") or ())), None)
        if attempt is not None:
            break
    else:
        return {"verdict": "unresolved", "reason": "no_visible_provider_attempt"}
    visible = messages[:attempt]
    deliveries, unmatched_handles = _scoped_deliveries(visible, own_tools, session, scope.worker_leg)
    visible_dispatches = {
        message.get("tool_call_id") for message in visible
        if message.get("role") == "tool" and own_tools.get(message.get("tool_call_id"), {}).get("dispatch")
    }
    dispatched = {}
    for job in jobs:
        if job.get("parent_session_id") != session or job.get("source_tool_call_id") not in visible_dispatches:
            continue
        leg, child = job["leg_id"], job["child_session_id"]
        dispatch = own_tools[job["source_tool_call_id"]]["dispatch"]
        if not leg or (dispatch.get("child_session_id"), dispatch.get("leg_id")) != (child, leg):
            continue
        child_projections = [entry for entry in projections.get(child, ()) if entry[0] < ordinal]
        if not child_projections:
            continue
        dispatched[leg] = child
        child_rows, missing = _scoped_deliveries(child_projections[-1][2], tools.get(child, {}), child, leg)
        deliveries.extend(child_rows)
        unmatched_handles.update(f"{leg}:{handle}" for handle in missing)
    scope = PermittedScope(session_id=session, worker_leg=scope.worker_leg, platform=scope.platform,
                           dispatched_legs=dispatched)
    log = DeliveryLog(records=tuple(deliveries))
    citations = _citations(refusal.get("tool_args") or {})
    if not citations:
        if codes & _REQUIRED_CODES and has_citable_observation(log, scope) is True:
            return {"verdict": "justified_reject", "reservation_id": reservation,
                    "reason": "typed_citations_missing_with_observed_sources"}
        return {"verdict": "unresolved", "reservation_id": reservation, "reason": "no_typed_citation"}
    if unmatched_handles and any(
        cite.path or cite.url or cite.has_coordinate or cite.excerpt or not cite.handle
        or (f"{cite.worker_leg}:{cite.handle}" if cite.worker_leg else cite.handle) in unmatched_handles
        for cite in citations
    ):
        return {"verdict": "unresolved", "reservation_id": reservation,
                "reason": "delivery_shape_not_attributed", "unmatched_handles": sorted(unmatched_handles)}
    if any(
        citation.worker_leg and citation.worker_leg != scope.worker_leg and citation.worker_leg not in dispatched
        for citation in citations
    ):
        return {"verdict": "unresolved", "reservation_id": reservation,
                "reason": "cross_leg_delivery_scope_requires_attribution"}
    evaluations = [resolve_citation(log, citation, scope) for citation in citations]
    grounded = sum(verdict.verdict_class == "grounded" for verdict in evaluations)
    verdict_label = "false_reject" if grounded == len(evaluations) else "justified_reject"
    if 0 < grounded < len(evaluations):
        verdict_label = "unresolved"
    return {
        "verdict": verdict_label,
        "reservation_id": reservation,
        "citations": [{"input": asdict(citation), "reference": asdict(verdict)}
                      for citation, verdict in zip(citations, evaluations)],
        "delivery_call_ids": sorted({item.call_id for item in deliveries}),
        "delivered_observations": [
            {"call_id": item.call_id, "handle": item.handle, "path": item.path, "url": item.url,
             "body_sha256": item.body_sha256, "ranges": [line.to_dict() for line in item.delivered_ranges]}
            for item in deliveries
        ],
    }
