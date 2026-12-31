"""Shared evidence for repeated grounding sidecar runs."""
from __future__ import annotations

from typing import Any, Iterable, Mapping, Sequence, TypedDict, TypeVar

from grounding.slot_selectors import WORDING_VARIANTS

_Row = TypeVar("_Row", bound=Mapping[str, Any])


class SidecarResult(TypedDict):
    session_id: str
    child_session_id: str | None
    passed: bool
    divergences: list[str]
    d10_before: dict | None
    d10_after: dict | None
    d10_delta: dict | None
    worker_report_refusals: dict | None
    observed_codes: list[str]


def failed_run(exc: Exception) -> SidecarResult:
    return SidecarResult(
        session_id="",
        child_session_id=None,
        passed=False,
        divergences=[f"runner_exception:{type(exc).__name__}:{exc}"],
        d10_before=None,
        d10_after=None,
        d10_delta=None,
        worker_report_refusals=None,
        observed_codes=[],
    )


def slot_divergence(row):
    return {
        "kind": "slot_divergence",
        "selector": row["selector"],
        "family_id": row["family_id"],
        "wording": row["wording"],
        "divergences": row["divergences"],
        "d10_delta": row["d10_delta"],
        "worker_report_refusals": row["worker_report_refusals"],
        "observed_codes": row["observed_codes"],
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


def select_validated_values(
    values: Sequence[str] | None,
    *,
    allowed: Sequence[str],
    label: str,
    default_all: bool = True,
) -> tuple[str, ...]:
    """Validate a family/wording selection against an allowed list with no duplicates."""
    allowed_tuple = tuple(allowed)
    if not values:
        if default_all:
            return allowed_tuple
        raise ValueError(f"Empty {label} list")
    selected = tuple(values)
    if len(set(selected)) != len(selected):
        raise ValueError(f"Duplicate {label}: {selected!r}")
    unknown = [v for v in selected if v not in allowed_tuple]
    if unknown:
        raise ValueError(f"Unknown {label}: {unknown!r}; expected subset of {allowed_tuple}")
    return selected


def split_unavailable(
    unavailable: Iterable[_Row], slots_by_selector: Mapping[str, Any],
) -> tuple[list[_Row], list[_Row]]:
    """Separate slots the catalog declares this runner can never observe from slots that were expected."""
    not_observable: list[_Row] = []
    expected: list[_Row] = []
    for row in unavailable:
        spec = slots_by_selector.get(str(row["selector"]))
        (expected if spec is None or spec.observable else not_observable).append(row)
    return not_observable, expected


def evaluate_run_result(
    *,
    slot_count: int,
    passed_count: int | None = None,
    divergence_count: int = 0,
    unavailable_count: int = 0,
    not_observable_count: int = 0,
    wording_invariance_failures: int = 0,
    inprocess: Mapping[str, Any] | None = None,
    dry_run: bool = False,
) -> tuple[bool, int]:
    """Compute (passed, exit_code) for a benchmark runner summary.

    Slots declared not observable by this runner count neither as passed nor as failed.
    """
    expected_count = slot_count - not_observable_count
    inprocess_ok = True if inprocess is None else bool(inprocess.get("passed") is True)
    if dry_run:
        passed = inprocess_ok
    else:
        passed = (
            expected_count > 0
            and unavailable_count == 0
            and divergence_count == 0
            and wording_invariance_failures == 0
            and (passed_count is None or passed_count == expected_count)
            and inprocess_ok
        )
    return passed, (0 if passed else 1)
