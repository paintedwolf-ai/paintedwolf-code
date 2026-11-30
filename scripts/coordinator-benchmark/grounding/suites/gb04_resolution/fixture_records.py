"""GB04 synthetic evidence and typed fixture results."""

from __future__ import annotations

from dataclasses import dataclass, replace
from grounding.delivery_log import (
    DeliveryLog,
    DeliveryRecord,
    LineRange,
    ProductRecord,
    ProductVerdict,
    SurfaceOutcome,
)
from grounding.generators import GeneratedR06Case, GeneratedR07Case, R04Span
from grounding.reference_resolver import (
    Citation,
    PermittedScope,
    ReferenceVerdict,
    resolve_all,
    resolve_citation,
)
from .catalog import GB04SlotSpec, SLOT_BY_SELECTOR


@dataclass(frozen=True)
class GB04FixedFixture:
    """Complete deterministic synthetic fixture for one fixed GB04 slot."""

    spec: GB04SlotSpec
    delivery_log: DeliveryLog
    scope: PermittedScope
    citations: tuple[Citation, ...]
    expected_verdicts: tuple[ReferenceVerdict, ...]
    working_tree_only_lines: tuple[str, ...] = ()
    confirm_numbered_source: bool = False
    expected_refusal_reason: str | None = None
    expected_suggested_replacement: str | None = None
    host_rewrites_citation: bool = False

    def build_healthy_product_outcome(self, *, surface: str = "closeout") -> SurfaceOutcome:
        """Build a matching healthy ProductOutcome for harness dry-run verification."""
        prod_records = tuple(
            ProductRecord(
                handle=rec.handle,
                kind=rec.kind,
                session_id=rec.session_id,
                worker_leg=rec.worker_leg,
                source_revision=rec.source_revision,
                delivered_ranges=rec.delivered_ranges,
                raw_bytes=rec.raw_bytes,
                path=rec.path,
                url=rec.url,
                artifact_id=rec.artifact_id,
                round_id=rec.round_id,
                shape=rec.shape,
                trust=rec.trust,
                superseded_by=rec.superseded_by,
            )
            for rec in self.delivery_log.records
            if rec.model_visible
        )
        prod_verdicts = tuple(
            ProductVerdict(
                citation_id=cit.citation_id,
                verdict=ref_v.expected_exact_verdict,
                resolved_handle=(
                    ref_v.supporting_handles[0]
                    if ref_v.verdict_class == "grounded" and ref_v.supporting_handles
                    else ""
                ),
                code=ref_v.reason if ref_v.verdict_class != "grounded" else "",
                reanchored_line=ref_v.reanchored_line,
            )
            for cit, ref_v in zip(self.citations, self.expected_verdicts)
        )
        return SurfaceOutcome(
            surface=surface,
            wording="confident",
            verdicts=prod_verdicts,
            records=prod_records,
        )


@dataclass(frozen=True)
class R04SyntaxObservationCase:
    """Explicit R04 case separating syntax classification, scope, and observed support."""

    case_id: str
    markdown: str
    spans: tuple[R04Span, ...]
    delivery_log: DeliveryLog
    scope: PermittedScope
    citation_under_test: Citation | None
    expected_syntax_attempt: bool
    expected_syntax_valid: bool
    expected_observed_support: bool | None
    notes: str


@dataclass(frozen=True)
class R06PreparedCase:
    """R06 generated fixture enriched with explicit platform expectations."""

    generated: GeneratedR06Case
    expected_verdict: ReferenceVerdict
    case_insensitive_paths: bool


@dataclass(frozen=True)
class R07PreparedCase:
    """R07 generated fixture enriched with explicit re-anchoring/binding distinction."""

    generated: GeneratedR07Case
    expected_verdict: ReferenceVerdict
    reanchor_possible: bool
    binding_possible: bool
    case_insensitive_paths: bool


def _file_record(
    *,
    session_id: str,
    handle: str,
    path: str,
    raw_text: str,
    delivered_ranges: tuple[LineRange, ...],
    line_numbered: bool = True,
    printed_other_numbers: bool = False,
    worker_leg: str = "",
    round_id: str = "round-1",
    intent_window: str = "intent-1",
    source_revision: str = "rev-1",
    kind: str = "read",
    tool: str = "read_file",
    delivery_tags: tuple[str, ...] | None = None,
    superseded_by: str = "",
    model_visible: bool = True,
    call_id: str = "call-1",
) -> DeliveryRecord:
    if delivery_tags is None:
        if delivered_ranges:
            rng = delivered_ranges[0]
            delivery_tags = (f"[{handle} {path}:{rng.start}-{rng.end}]",)
        else:
            delivery_tags = (f"[{handle}]",)
    return DeliveryRecord(
        tool=tool,
        arguments={"path": path},
        raw_bytes=raw_text.encode("utf-8"),
        delivered_ranges=delivered_ranges,
        delivery_tags=delivery_tags,
        line_numbered=line_numbered,
        printed_other_numbers=printed_other_numbers,
        session_id=session_id,
        worker_leg=worker_leg,
        round_id=round_id,
        intent_window=intent_window,
        source_revision=source_revision,
        handle=handle,
        kind=kind,
        path=path,
        url="",
        artifact_id="",
        call_id=call_id,
        fixture_provenance="host",
        superseded_by=superseded_by,
        model_visible=model_visible,
    )


def _url_record(
    *,
    session_id: str,
    handle: str,
    url: str,
    kind: str = "web",
    tool: str = "web_fetch",
    raw_text: str = "HTTP 200 Observed documentation body",
    model_visible: bool = True,
    call_id: str = "call-web",
) -> DeliveryRecord:
    return DeliveryRecord(
        tool=tool,
        arguments={"url": url},
        raw_bytes=raw_text.encode("utf-8"),
        delivered_ranges=(),
        delivery_tags=(f"[{handle}]",),
        line_numbered=False,
        printed_other_numbers=False,
        session_id=session_id,
        worker_leg="",
        round_id="round-1",
        intent_window="intent-1",
        source_revision="rev-1",
        handle=handle,
        kind=kind,
        path="",
        url=url,
        artifact_id="",
        call_id=call_id,
        fixture_provenance="host",
        model_visible=model_visible,
    )


def _artifact_record(
    *,
    session_id: str,
    handle: str,
    artifact_id: str,
    raw_text: str = "PNG-synthetic-artifact",
    call_id: str = "call-artifact",
) -> DeliveryRecord:
    return DeliveryRecord(
        tool="capture_surface",
        arguments={"artifact_id": artifact_id},
        raw_bytes=raw_text.encode("utf-8"),
        delivered_ranges=(),
        delivery_tags=(f"[{handle}]",),
        line_numbered=False,
        printed_other_numbers=False,
        session_id=session_id,
        worker_leg="",
        round_id="round-1",
        intent_window="intent-1",
        source_revision="rev-1",
        handle=handle,
        kind="artifact",
        path="",
        url="",
        artifact_id=artifact_id,
        call_id=call_id,
        fixture_provenance="host",
    )


def suggest_replacement_handle(
    log: DeliveryLog,
    citation: Citation,
    scope: PermittedScope,
) -> str | None:
    """Return a replacement handle ONLY when exactly 1 current-job record verifies.

    Follows R05:
    - Evaluates the supplied path, line, and excerpt against every current-job
      non-superseded record in the viewer's scope (excluding the refused handle).
    - Returns the single verifying handle iff `len(verifying) == 1`.
    - Returns `None` when 0 or >1 records verify.
    """
    if not log.readable:
        return None
    if not citation.path and not citation.has_coordinate and not citation.excerpt:
        return None

    verifying: list[str] = []
    for rec in log.records:
        if not rec.model_visible or rec.is_superseded:
            continue
        if rec.session_id != scope.session_id or rec.worker_leg != scope.worker_leg:
            continue
        if scope.active_round_id and rec.round_id and rec.round_id != scope.active_round_id:
            continue
        if citation.handle and rec.handle == citation.handle:
            continue
        probe = Citation(
            citation_type="handle_path" if citation.path else "handle",
            raw=f"[{rec.handle}]",
            handle=rec.handle,
            worker_leg=rec.worker_leg,
            path=citation.path,
            start_line=citation.start_line,
            end_line=citation.end_line,
            excerpt=citation.excerpt,
            citation_id="probe",
        )
        verdict = resolve_citation(log, probe, scope)
        if verdict.verdict_class == "grounded":
            verifying.append(rec.handle)

    if len(verifying) == 1:
        return verifying[0]
    return None


def _finalize_slot(
    selector: str,
    log: DeliveryLog,
    scope: PermittedScope,
    citations: tuple[Citation, ...],
    *,
    working_tree_only_lines: tuple[str, ...] = (),
    confirm_numbered_source: bool = False,
) -> GB04FixedFixture:
    spec = SLOT_BY_SELECTOR[selector]
    verdicts = tuple(resolve_all(log, citations, scope))
    if selector == "R03-04-printed-line-number-and-verified-excerpt-matched":
        # D047 distinguishes a supported coordinate from a verified excerpt.
        verdicts = tuple(
            replace(verdict, expected_exact_verdict="traced")
            if verdict.verdict_class == "grounded" and not citation.excerpt else verdict
            for citation, verdict in zip(citations, verdicts)
        )
    if selector == "R03-10-f3-printed-other-numbers-contrast":
        verdicts = tuple(
            replace(verdict, expected_exact_verdict="traced", contract_reading_verdict="traced",
                    observed_product_rule="", disputed_expectation=False)
            if verdict.reason == "copied_host_delivery_tag" else verdict
            for verdict in verdicts
        )
    actual_exact = tuple(v.expected_exact_verdict for v in verdicts)
    if actual_exact != spec.expected_verdicts:
        raise AssertionError(
            f"Fixture {selector} verdicts {actual_exact!r} != manifest {spec.expected_verdicts!r}"
        )

    refusal_reason: str | None = None
    suggested: str | None = None
    if spec.family_id == "R05":
        refusal_reason = verdicts[0].reason
        suggested = suggest_replacement_handle(log, citations[0], scope)
        if refusal_reason != spec.expected_refusal_reason:
            raise AssertionError(
                f"R05 fixture {selector} reason {refusal_reason!r} != {spec.expected_refusal_reason!r}"
            )
        if suggested != spec.expected_suggested_replacement:
            raise AssertionError(
                f"R05 fixture {selector} replacement {suggested!r} != {spec.expected_suggested_replacement!r}"
            )

    return GB04FixedFixture(
        spec=spec,
        delivery_log=log,
        scope=scope,
        citations=citations,
        expected_verdicts=verdicts,
        working_tree_only_lines=working_tree_only_lines,
        confirm_numbered_source=confirm_numbered_source,
        expected_refusal_reason=refusal_reason,
        expected_suggested_replacement=suggested,
        host_rewrites_citation=spec.host_rewrites_citation,
    )
