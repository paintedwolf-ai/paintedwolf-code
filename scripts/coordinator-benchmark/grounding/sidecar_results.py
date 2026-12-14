"""Shared evidence for repeated grounding sidecar runs."""
from __future__ import annotations

from typing import Any, Mapping, Sequence

from grounding.slot_selectors import WORDING_VARIANTS


def failed_run(exc: Exception) -> dict[str, Any]:
    return {
        "session_id": "",
        "child_session_id": None,
        "passed": False,
        "divergences": [f"runner_exception:{type(exc).__name__}:{exc}"],
        "d10_before": None,
        "d10_after": None,
        "d10_delta": None,
        "worker_report_refusals": None,
        "observed_codes": [],
    }


def wording_divergence(row):
    return {
        "kind": "d5_wording_invariance_divergence",
        "selector": row["selector"],
        "signatures": row["signatures"],
    }


def wording_invariance(slot_results: Sequence[Mapping[str, Any]], *, compare_findings: bool) -> list[dict[str, Any]]:
    """Verify D5 wording invariance across all 3 wordings for every slot that ran all 3."""
    by_selector: dict[str, list[Mapping[str, Any]]] = {}
    for row in slot_results:
        by_selector.setdefault(str(row["selector"]), []).append(row)

    invariance_rows: list[dict[str, Any]] = []
    for selector, rows in sorted(by_selector.items()):
        wordings_present = {str(r["wording"]) for r in rows}
        if not set(WORDING_VARIANTS).issubset(wordings_present):
            invariance_rows.append(
                {
                    "selector": selector,
                    "checked": False,
                    "invariant": True,
                    "wordings_present": sorted(wordings_present),
                    "reason": "subset_of_wordings_run",
                }
            )
            continue

        signatures: dict[str, tuple[Any, ...]] = {}
        for r in rows:
            wrr = r.get("worker_report_refusals")
            wrr_sig = (
                (bool(wrr.get("finally_accepted")), int(wrr.get("worker_report_refusals", 0)) > 0)
                if isinstance(wrr, Mapping)
                else None
            )
            outcome = (
                bool(r["passed"]),
                tuple(sorted(r.get("observed_codes") or ())),
            )
            if compare_findings:
                outcome += (int(r.get("stored_findings_count") or 0) > 0,)
            signatures[str(r["wording"])] = (*outcome, wrr_sig)
        unique_sigs = set(signatures.values())
        invariance_rows.append(
            {
                "selector": selector,
                "checked": True,
                "invariant": len(unique_sigs) == 1,
                "wordings_present": sorted(wordings_present),
                "signatures": {k: list(v) for k, v in sorted(signatures.items())},
            }
        )
    return invariance_rows
