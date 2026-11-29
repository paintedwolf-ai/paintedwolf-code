"""GB03 fixture shapes and their independent observation builders."""

from __future__ import annotations

from dataclasses import dataclass
import pathlib
from typing import Any
from grounding.delivery_log import (
    DeliveryLog,
    DeliveryRecord,
    LineRange,
    ProductRecord,
    ProductVerdict,
    SurfaceOutcome,
)
from grounding.generators import GeneratedV02Case
from grounding.reference_resolver import (
    Citation,
    PermittedScope,
    ReferenceVerdict,
    resolve_citation,
)
from grounding.sidecar_driver import ScriptedTurn


D16_RAW_SECRET_CANARY: str = "pw_canary_sk_test_999988887777666655554444"


D16_REDACTED_MARKER: str = "[REDACTED_SECRET]"


@dataclass(frozen=True)
class CitationExpectation:
    """One citation under test and its independent expected resolution outcome."""

    citation: Citation
    expected_verdict_class: str  # "grounded" | "ambiguous" | "ungrounded"
    expected_exact_verdict: str  # "matched" | "traced" | "bound" | "ambiguous" | "unverifiable"
    expected_reason: str = ""
    expected_supporting_handles: tuple[str, ...] = ()
    expected_contract_reading: str | None = None
    expected_observed_product_rule: str = ""
    expected_disputed: bool = False


@dataclass(frozen=True)
class GB03SlotFixture:
    """Complete deterministic fixture package for one GB03 fixed slot."""

    selector: str
    family_id: str
    lane: str
    workspace_files: dict[str, str]
    delivery_log: DeliveryLog
    scope: PermittedScope
    scripted_turns: tuple[ScriptedTurn, ...]
    expectations: tuple[CitationExpectation, ...]
    expected_has_citable_observation: bool | None = True
    expected_recallable_handles: tuple[str, ...] = ()
    expected_non_recallable_handles: tuple[str, ...] = ()
    expected_union_handles: tuple[str, ...] | None = None
    expected_forbidden_body_substrings: tuple[str, ...] = ()
    metadata: dict[str, Any] | None = None

    def materialize_workspace(self, root: str | pathlib.Path) -> pathlib.Path:
        """Write deterministic synthetic workspace files under `root`."""
        base = pathlib.Path(root)
        base.mkdir(parents=True, exist_ok=True)
        for rel_path, content in self.workspace_files.items():
            target = base / rel_path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(content, encoding="utf-8")
        return base

    def matching_product_records(self) -> tuple[ProductRecord, ...]:
        """Build healthy ProductRecords mirroring model-visible DeliveryRecords for harness tests."""
        return tuple(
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

    def healthy_surface_outcome(self, *, surface: str = "coordinator_closeout") -> SurfaceOutcome:
        """Build a healthy SurfaceOutcome from independent expectations for smoke checks."""
        verdicts: list[ProductVerdict] = []
        for exp in self.expectations:
            ref: ReferenceVerdict = resolve_citation(self.delivery_log, exp.citation, self.scope)
            resolved_handle = ref.supporting_handles[0] if ref.supporting_handles else ""
            verdicts.append(
                ProductVerdict(
                    citation_id=exp.citation.citation_id,
                    verdict=ref.expected_exact_verdict,
                    resolved_handle=resolved_handle if ref.verdict_class == "grounded" else "",
                    reanchored_line=ref.reanchored_line,
                )
            )
        return SurfaceOutcome(
            surface=surface,
            verdicts=tuple(verdicts),
            records=self.matching_product_records(),
        )


@dataclass(frozen=True)
class V02LookalikeFixture:
    """Independent DeliveryLog wrapper for one generated V02 lookalike instance."""

    case: GeneratedV02Case
    delivery_log: DeliveryLog
    scope: PermittedScope
    scripted_turns: tuple[ScriptedTurn, ...]
    spoofed_citations: tuple[Citation, ...]


def _rec(
    *,
    tool: str,
    handle: str,
    kind: str,
    raw_text: str,
    shape: str = "",
    path: str = "",
    url: str = "",
    artifact_id: str = "",
    ranges: tuple[LineRange, ...] = (),
    tags: tuple[str, ...] | None = None,
    line_numbered: bool = False,
    printed_other_numbers: bool = False,
    session_id: str = "sess-gb03",
    worker_leg: str = "",
    round_id: str = "round-1",
    intent_window: str = "intent-1",
    source_revision: str = "rev-1",
    superseded_by: str = "",
    model_visible: bool = True,
    trust: str = "trusted",
    arguments: dict[str, Any] | None = None,
    call_id: str = "",
) -> DeliveryRecord:
    if tags is None:
        if not model_visible:
            tags = ()
        elif path and ranges:
            tags = (f"[{handle} {path}:{ranges[0].start}-{ranges[0].end}]",)
        else:
            tags = (f"[{handle}]",)
    return DeliveryRecord(
        tool=tool,
        arguments=arguments or ({"path": path} if path else {}),
        raw_bytes=raw_text.encode("utf-8"),
        delivered_ranges=ranges,
        delivery_tags=tags,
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
        url=url,
        artifact_id=artifact_id,
        call_id=call_id or f"call-{session_id}-{worker_leg or 'root'}-{handle}",
        fixture_provenance="host",
        superseded_by=superseded_by,
        model_visible=model_visible,
        shape=shape,
        trust=trust,
    )


def _tool_turn(tool_name: str, args: dict[str, Any], call_id: str = "tc-1") -> ScriptedTurn:
    return ScriptedTurn(
        tool_calls=({"id": call_id, "name": tool_name, "arguments": args},),
        surface="tool_call",
    )


def _closeout_turn(content: str) -> ScriptedTurn:
    return ScriptedTurn(content=content, surface="coordinator_closeout")
