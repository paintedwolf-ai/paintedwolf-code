"""Individual case records and aggregate verdict counts for CF05 feed runs."""

from __future__ import annotations

from collections import Counter
from dataclasses import dataclass


@dataclass
class CaseOutcome:
    case_id: str
    family: str
    is_edge: bool
    verdict: str  # PASS | PASS_DECLARED_GAP | DEFECT | UNKNOWN
    reason: str
    declared_gaps: list[str]
    elapsed_ms: int
    details: dict[str, object]

    def to_dict(self) -> dict[str, object]:
        return {
            "case_id": self.case_id,
            "family": self.family,
            "is_edge": self.is_edge,
            "verdict": self.verdict,
            "reason": self.reason,
            "declared_gaps": self.declared_gaps,
            "elapsed_ms": self.elapsed_ms,
            "details": self.details,
        }


def summarize_outcomes(outcomes: list[CaseOutcome]) -> dict[str, object]:
    by_verdict = Counter(o.verdict for o in outcomes)
    gap_counts = Counter(g for o in outcomes for g in o.declared_gaps)
    return {
        "total": len(outcomes),
        "generated": sum(1 for o in outcomes if not o.is_edge),
        "edges": sum(1 for o in outcomes if o.is_edge),
        "passed": by_verdict["PASS"] + by_verdict["PASS_DECLARED_GAP"],
        "pass_clean": by_verdict["PASS"],
        "pass_declared_gap": by_verdict["PASS_DECLARED_GAP"],
        "defects": by_verdict["DEFECT"],
        "unknown": by_verdict["UNKNOWN"],
        "declared_gap_counts": dict(sorted(gap_counts.items())),
        "defect_cases": [o.to_dict() for o in outcomes if o.verdict == "DEFECT"][:25],
        "unknown_cases": [o.to_dict() for o in outcomes if o.verdict == "UNKNOWN"][:25],
    }
