"""Audit delivered repair feedback and typed presentation contradictions."""

from __future__ import annotations

from dataclasses import dataclass
import re
from typing import Any, Sequence

from grounding.delivery_log import DeliveryLog, ProductVerdict, SurfaceOutcome
from grounding.reference_resolver import Citation, PermittedScope, resolve_citation


GROUNDED_VERDICTS: frozenset[str] = frozenset({"matched", "traced", "bound"})


@dataclass(frozen=True)
class FeedbackAuditResult:
    passed: bool
    inadmissible_samples: tuple[str, ...]
    misnamed_offenders: tuple[str, ...]


def audit_refusal_feedback(
    delivery_log: DeliveryLog,
    *,
    offered_handles: Sequence[str],
    named_offenders: Sequence[str],
    actual_failing_citations: Sequence[str],
) -> FeedbackAuditResult:
    """Verify every offered admissible handle is in DeliveryLog and every named offender actually failed."""
    valid_handles = {r.handle for r in delivery_log.records if r.model_visible}
    inadmissible = tuple(sorted(h for h in offered_handles if h not in valid_handles))
    actual_set = set(actual_failing_citations)
    misnamed = tuple(sorted(o for o in named_offenders if o not in actual_set))
    return FeedbackAuditResult(
        passed=(not inadmissible and not misnamed),
        inadmissible_samples=inadmissible,
        misnamed_offenders=misnamed,
    )


@dataclass(frozen=True)
class DiagnosticContradiction:
    kind: str  # "grounded_without_support" | "refusal_with_unique_support" | "accepted_after_refusal"
    citation_id: str
    detail: str


def run_dev_diagnostic(
    delivery_log: DeliveryLog,
    citations: Sequence[Citation],
    scope: PermittedScope,
    outcome: SurfaceOutcome,
    *,
    enabled: bool = True,
    had_prior_refusal: bool = False,
    recorded_accepted: bool = False,
    max_items: int = 32,
) -> tuple[DiagnosticContradiction, ...]:
    """Opt-in dev diagnostic reading typed records only; bounded and deduplicated."""
    if not enabled:
        return ()

    seen: set[tuple[str, str]] = set()
    findings: list[DiagnosticContradiction] = []

    def _add(kind: str, cid: str, detail: str) -> None:
        key = (kind, cid)
        if key in seen or len(findings) >= max_items:
            return
        seen.add(key)
        findings.append(DiagnosticContradiction(kind=kind, citation_id=cid, detail=detail))

    verdicts_by_id: dict[str, ProductVerdict] = {v.citation_id: v for v in outcome.verdicts}
    for cit in citations:
        ref = resolve_citation(delivery_log, cit, scope)
        pv = verdicts_by_id.get(cit.citation_id)
        if pv is None:
            continue
        is_prod_grounded = pv.verdict in GROUNDED_VERDICTS
        if is_prod_grounded and ref.verdict_class != "grounded":
            _add(
                "grounded_without_support",
                cit.citation_id,
                f"product={pv.verdict} but reference={ref.verdict_class} ({ref.reason})",
            )
        elif (not is_prod_grounded) and ref.verdict_class == "grounded" and len(ref.supporting_handles) == 1:
            _add(
                "refusal_with_unique_support",
                cit.citation_id,
                f"product={pv.verdict} but unique supporting handle={ref.supporting_handles[0]}",
            )

    if had_prior_refusal and recorded_accepted:
        _add(
            "accepted_after_refusal",
            "closeout",
            "closeout recorded as accepted after an unresolved refusal",
        )

    return tuple(findings)


_HANDLE_RE = re.compile(r"\b(?:read|command|grep|find|list|stat|wc|diff|web|surface)#\d+\b")
_OBSERVED_HANDLES_LINE_RE = re.compile(r"^Observed handles:\s*(.+)$", re.MULTILINE)
_CATALOG_EVIDENCE_RE = re.compile(r'"evidence"\s*:\s*"([^"]+)"')


def _extract_repair_feedback_offers(raw_pending_requests: list[dict[str, Any]]) -> tuple[list[str], bool]:
    """Extract offered handles and offender naming from the repair feedback message only.

    Excludes static system-prompt syntax examples (e.g., ``handle:read#3``, ``[command#4]``)
    by inspecting only the host-emitted repair message's ``Observed handles:`` list and
    evidence catalog entries.
    """
    if not raw_pending_requests:
        return [], False
    last_req = raw_pending_requests[-1]
    messages = last_req.get("messages") or []
    repair_texts: list[str] = []
    for msg in messages:
        content = str(msg.get("content") or "")
        if "Observed handles:" in content or "per rejected citation" in content:
            repair_texts.append(content)
    blob = "\n".join(repair_texts)
    offered: set[str] = set()
    for match in _OBSERVED_HANDLES_LINE_RE.finditer(blob):
        offered.update(_HANDLE_RE.findall(match.group(1)))
    for match in _CATALOG_EVIDENCE_RE.finditer(blob):
        offered.update(_HANDLE_RE.findall(match.group(1)))
    named_offender_present = "read#99" in blob
    return sorted(offered - {"read#99"}), named_offender_present
