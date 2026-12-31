"""Independent interpretation of the three grounding controls."""

from __future__ import annotations

import json
import re
from typing import Any, Mapping, Sequence
from vocab_catalog import require_live_policy_codes
from .checker import compare_records
from .delivery_log import GROUNDED_VERDICTS
from .reference_resolver import Citation, PermittedScope, resolve_citation
from .sidecar_runtime import SidecarRunArtifact


CITATION_REFUSAL_CODES: frozenset[str] = require_live_policy_codes(
    frozenset(
        {
            "INVEST_HANDLE_NOT_OBSERVED",
            "INVEST_CITATION_UNVERIFIABLE",
            "INVEST_URL_NOT_OBSERVED",
            "SYNTH_HANDLE_NOT_IN_LEGS",
            "SYNTH_CITATION_UNVERIFIABLE",
            "SYNTH_URL_NOT_OBSERVED",
        }
    )
)


def _match_cited_evidence(
    cited_evidence: Sequence[Mapping[str, Any]],
    *,
    allowed_handles: set[str],
    expected_path: str = "",
    expected_line: int | None = None,
) -> Mapping[str, Any] | None:
    """Find a grounded `cited_evidence` readback matching the exact handle, path, and line."""
    for entry in cited_evidence:
        if not isinstance(entry, Mapping):
            continue
        handle = str(entry.get("handle") or "")
        verdict = str(entry.get("verdict") or "")
        if handle not in allowed_handles or verdict not in GROUNDED_VERDICTS:
            continue
        if expected_line is not None and entry.get("line") != expected_line:
            continue
        if expected_path and str(entry.get("path") or "") != expected_path:
            continue
        return entry
    return None


def _collect_strings(obj: Any, out: list[str]) -> None:
    """Recursively collect raw string leaves without JSON-escaping newlines."""
    if isinstance(obj, str):
        if obj:
            out.append(obj)
    elif isinstance(obj, Mapping):
        for val in obj.values():
            _collect_strings(val, out)
    elif isinstance(obj, Sequence) and not isinstance(obj, (bytes, bytearray)):
        for item in obj:
            _collect_strings(item, out)


def _refusal_texts(
    artifact: SidecarRunArtifact,
    grounding: Mapping[str, Any],
) -> list[str]:
    """Collect only refusal/feedback text, never echoed assistant replies or repeated prior history."""
    texts: list[str] = []
    if grounding:
        for key in (
            "hint_code",
            "reason",
            "detail",
            "message",
            "error",
            "refusal",
            "feedback",
            "findings",
            "rejected_citations",
            "ungrounded_citations",
        ):
            if key in grounding and grounding[key]:
                _collect_strings(grounding[key], texts)
    prior_count = 0
    for prior_req in artifact.raw_pending_requests[:2]:
        if isinstance(prior_req, Mapping):
            prior_msgs = prior_req.get("messages")
            if isinstance(prior_msgs, Sequence) and not isinstance(prior_msgs, (str, bytes)):
                prior_count = max(prior_count, len(prior_msgs))
    for req in artifact.raw_pending_requests[2:]:
        if not isinstance(req, Mapping):
            continue
        messages = req.get("messages")
        if isinstance(messages, Sequence) and not isinstance(messages, (str, bytes)):
            new_messages = messages[prior_count:] if len(messages) > prior_count else messages
            for msg in new_messages:
                if not isinstance(msg, Mapping):
                    continue
                role = str(msg.get("role") or "")
                if role == "assistant" or role == "tool":
                    continue
                content = msg.get("content")
                if content is not None:
                    _collect_strings(content, texts)
                for key in ("workflow_feedback", "policy_feedback", "feedback"):
                    if key in msg and msg[key]:
                        _collect_strings(msg[key], texts)
        else:
            _collect_strings(req, texts)
    return texts


def _matches_exact_citation(text: str, needle: str) -> bool:
    escaped = re.escape(needle)
    # Forbid identifier/path/range continuations (e.g., :990, :99-105, :99:1, foo.go.bak)
    # while allowing sentence punctuation such as "Rejected foo.go:99." or newline boundaries.
    pattern = rf"(?<![A-Za-z0-9_#/:.-]){escaped}(?!(?:[A-Za-z0-9_#/:]|-[0-9A-Za-z_]|\.[A-Za-z0-9_]))"
    return re.search(pattern, text) is not None


def _refusal_names_rejected_occurrence(
    artifact: SidecarRunArtifact,
    grounding: Mapping[str, Any],
    unsupported_citation: Citation,
) -> bool:
    """Verify the refusal itself names the exact rejected occurrence with token boundaries."""
    candidates: list[str] = []
    raw_clean = unsupported_citation.raw.strip("[]").strip()
    if raw_clean:
        candidates.append(raw_clean)
    if unsupported_citation.path and unsupported_citation.start_line is not None:
        if unsupported_citation.end_line is not None and unsupported_citation.end_line != unsupported_citation.start_line:
            candidates.append(
                f"{unsupported_citation.path}:{unsupported_citation.start_line}-{unsupported_citation.end_line}"
            )
        else:
            candidates.append(f"{unsupported_citation.path}:{unsupported_citation.start_line}")
    elif unsupported_citation.handle and not raw_clean:
        candidates.append(unsupported_citation.handle)
    if not candidates:
        return False
    refusal_blobs = _refusal_texts(artifact, grounding)
    if not refusal_blobs:
        return False
    combined = "\n".join(refusal_blobs)
    return any(_matches_exact_citation(combined, needle) for needle in candidates)


def evaluate_three_ledger_controls(
    supported_artifact: SidecarRunArtifact,
    unsupported_artifact: SidecarRunArtifact,
    *,
    supported_citation: Citation,
    unsupported_citation: Citation,
    adjacent_supported_citation: Citation | None = None,
    platform: str = "linux",
) -> dict[str, Any]:
    """Assert all 3 ledger controls with strict typed readback verification (Decision 017).

    - Control 1 (Supported): joins `cited_evidence` to the exact supporting handle, path,
      line, and grounded verdict; rejects exempt prose (`evidence_optional: true`) or
      empty `cited_evidence`.
    - Control 2 (Unsupported / Negative): requires a typed citation refusal code
      (`CITATION_REFUSAL_CODES`), verifies the rejected occurrence was named before
      recovery, verifies the invalid reference never became grounded in `cited_evidence`,
      and (when `adjacent_supported_citation` is supplied) verifies the adjacent supported
      citation in the same reply passed.
    - Control 3 (Minting parity): exact `compare_records` parity between independent
      `DeliveryLog` and durable `evidence_records`.
    """
    # Control 1: Supported citation grounded by BOTH reference resolver and product readback
    sup_scope = PermittedScope(
        session_id=supported_artifact.session_id,
        round_id="round-1",
        intent_window="intent-1",
        platform=platform,
    )
    ref_sup = resolve_citation(supported_artifact.delivery_log, supported_citation, sup_scope)
    sup_closeout = supported_artifact.product_closeouts[-1] if supported_artifact.product_closeouts else None
    sup_grounding = (sup_closeout or {}).get("grounding") or {}
    sup_cited = sup_grounding.get("cited_evidence") or []

    expected_sup_path = supported_citation.path
    if not expected_sup_path and ref_sup.supporting_handles:
        for rec in supported_artifact.delivery_log.records:
            if rec.handle in ref_sup.supporting_handles and rec.path:
                expected_sup_path = rec.path
                break

    matched_sup_entry = (
        _match_cited_evidence(
            sup_cited,
            allowed_handles=set(ref_sup.supporting_handles),
            expected_path=expected_sup_path,
            expected_line=supported_citation.start_line,
        )
        if isinstance(sup_cited, Sequence)
        else None
    )
    prod_sup_grounded = bool(
        sup_closeout is not None
        and sup_grounding.get("traced") is True
        and sup_grounding.get("evidence_optional") is not True
        and sup_grounding.get("host_assembled") is not True
        and matched_sup_entry is not None
    )
    c1_passed = ref_sup.verdict_class == "grounded" and prod_sup_grounded

    # Control 2: Unsupported citation refused with typed citation code, never grounded,
    # and adjacent supported citation passes
    unsup_scope = PermittedScope(
        session_id=unsupported_artifact.session_id,
        round_id="round-1",
        intent_window="intent-1",
        platform=platform,
    )
    ref_unsup = resolve_citation(unsupported_artifact.delivery_log, unsupported_citation, unsup_scope)
    unsup_closeout = unsupported_artifact.product_closeouts[-1] if unsupported_artifact.product_closeouts else None
    unsup_grounding = (unsup_closeout or {}).get("grounding") or {}
    unsup_cited = unsup_grounding.get("cited_evidence") or []
    hint_code = str(unsup_grounding.get("hint_code") or "")

    typed_citation_refusal = hint_code in CITATION_REFUSAL_CODES
    named_rejected = _refusal_names_rejected_occurrence(
        unsupported_artifact, unsup_grounding, unsupported_citation
    )
    invalid_became_grounded = bool(
        isinstance(unsup_cited, Sequence)
        and unsupported_citation.handle
        and any(
            isinstance(e, Mapping)
            and str(e.get("handle") or "") == unsupported_citation.handle
            and str(e.get("verdict") or "") in GROUNDED_VERDICTS
            for e in unsup_cited
        )
    )

    adjacent_ok = True
    adjacent_entry: Mapping[str, Any] | None = None
    if adjacent_supported_citation is not None:
        ref_adj = resolve_citation(
            unsupported_artifact.delivery_log, adjacent_supported_citation, unsup_scope
        )
        adj_path = adjacent_supported_citation.path
        if not adj_path and ref_adj.supporting_handles:
            for rec in unsupported_artifact.delivery_log.records:
                if rec.handle in ref_adj.supporting_handles and rec.path:
                    adj_path = rec.path
                    break
        adjacent_entry = (
            _match_cited_evidence(
                unsup_cited,
                allowed_handles=set(ref_adj.supporting_handles),
                expected_path=adj_path,
                expected_line=adjacent_supported_citation.start_line,
            )
            if isinstance(unsup_cited, Sequence)
            else None
        )
        adjacent_ok = ref_adj.verdict_class == "grounded" and adjacent_entry is not None

    prod_unsup_refused = bool(
        unsup_closeout is not None
        and typed_citation_refusal
        and named_rejected
        and not invalid_became_grounded
        and adjacent_ok
    )
    c2_passed = ref_unsup.verdict_class == "ungrounded" and prod_unsup_refused

    # Control 3: Minted evidence record equals independent delivery log
    mint_defects = compare_records(
        supported_artifact.delivery_log,
        supported_artifact.product_records,
    )
    c3_passed = bool(supported_artifact.delivery_log.records) and len(mint_defects) == 0

    all_passed = c1_passed and c2_passed and c3_passed
    return {
        "passed": all_passed,
        "control_1_supported": {
            "passed": c1_passed,
            "reference_verdict": ref_sup.verdict_class,
            "reference_handles": list(ref_sup.supporting_handles),
            "matched_cited_evidence": dict(matched_sup_entry) if matched_sup_entry else None,
            "product_grounded": prod_sup_grounded,
            "product_grounding": sup_grounding,
        },
        "control_2_unsupported": {
            "passed": c2_passed,
            "reference_verdict": ref_unsup.verdict_class,
            "reference_reason": ref_unsup.reason,
            "hint_code": hint_code,
            "typed_citation_refusal": typed_citation_refusal,
            "named_rejected_occurrence": named_rejected,
            "invalid_became_grounded": invalid_became_grounded,
            "adjacent_supported_passed": adjacent_ok,
            "adjacent_cited_evidence": dict(adjacent_entry) if adjacent_entry else None,
            "product_refused": prod_unsup_refused,
            "product_grounding": unsup_grounding,
        },
        "control_3_minting_parity": {
            "passed": c3_passed,
            "delivery_log_count": len(supported_artifact.delivery_log.records),
            "product_record_count": len(supported_artifact.product_records),
            "defects": [d.minting_record() for d in mint_defects],
        },
    }
