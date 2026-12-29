"""Shared benchmark case selection, 4-state verdict summarization, and exit codes."""

from __future__ import annotations

from collections.abc import Callable, Iterable, Mapping, Sequence
from typing import TypeVar

PASS = "pass"
FAIL = "fail"
UNKNOWN = "unknown"
UNAVAILABLE = "unavailable"
VALID_VERDICTS: frozenset[str] = frozenset({PASS, FAIL, UNKNOWN, UNAVAILABLE})
CANONICAL_VERDICT_MAP: dict[object, str] = {v: v for v in VALID_VERDICTS}

T = TypeVar("T")


def map_verdict(raw: object, mapping: Mapping[object, str]) -> str:
    """Map one runner-specific verdict token through an explicit table.

    Unknown tokens raise ValueError rather than silently degrading to unknown.
    """
    if raw not in mapping:
        raise ValueError(f"unknown verdict value {raw!r}; expected one of {sorted(map(repr, mapping))}")
    verdict = mapping[raw]
    if verdict not in VALID_VERDICTS:
        raise ValueError(f"verdict mapping produced invalid state {verdict!r} for {raw!r}")
    return verdict


def select_cases(
    catalog: Sequence[T],
    *,
    wanted_groups: Sequence[str] | None = None,
    wanted_ids: Sequence[str] | None = None,
    group_key: Callable[[T], str] | None = None,
    id_key: Callable[[T], str],
) -> list[T]:
    """Select cases strictly by group and/or ID, rejecting unknown, duplicate, or empty selections."""
    items = list(catalog)
    known_ids = {id_key(item) for item in items}
    if len(known_ids) != len(items):
        raise ValueError("benchmark catalog contains duplicate case IDs")

    selected = items
    if wanted_groups is not None:
        if group_key is None:
            raise ValueError("group_key is required when wanted_groups is specified")
        seen_groups: set[str] = set()
        known_groups = {group_key(item) for item in items}
        for group in wanted_groups:
            if group in seen_groups:
                raise ValueError(f"duplicate requested group: {group!r}")
            if group not in known_groups:
                raise ValueError(f"unknown requested group: {group!r}")
            seen_groups.add(group)
        if not seen_groups:
            raise ValueError("group selection must not be empty")
        selected = [item for item in selected if group_key(item) in seen_groups]

    if wanted_ids is not None:
        seen_ids: set[str] = set()
        selected_ids = {id_key(item) for item in selected}
        for case_id in wanted_ids:
            if case_id in seen_ids:
                raise ValueError(f"duplicate requested case id: {case_id!r}")
            if case_id not in known_ids:
                raise ValueError(f"unknown requested case id: {case_id!r}")
            if case_id not in selected_ids:
                raise ValueError(f"requested case id {case_id!r} is outside the selected group(s)")
            seen_ids.add(case_id)
        if not seen_ids:
            raise ValueError("case selection must not be empty")
        selected = [item for item in selected if id_key(item) in seen_ids]

    if not selected:
        raise ValueError("benchmark selection matched zero cases")
    return selected


def summarize_verdicts(
    planned_ids: Sequence[str],
    results: Iterable[tuple[str, str]] | Mapping[str, str],
    *,
    batch_errors: Sequence[str] = (),
) -> dict[str, object]:
    """Summarize planned benchmark cases and their observed verdicts into one verdict record.

    Rules:
    - Every planned ID must appear once. A planned case without a result is counted as `unknown`.
    - An unplanned result ID, a duplicate result ID, or an invalid verdict token is a batch error.
    - A batch passes (exit_code == 0) iff at least one planned case passed, zero failed,
      zero are unknown/missing, and there are zero batch errors.
    - A batch where every planned case is `unavailable` fails and reports that nothing ran.
    """
    planned_list = list(planned_ids)
    planned_set: set[str] = set()
    for case_id in planned_list:
        if case_id in planned_set:
            raise ValueError(f"duplicate planned case id: {case_id!r}")
        planned_set.add(case_id)

    pairs = list(results.items()) if isinstance(results, Mapping) else list(results)
    errors = list(batch_errors)
    observed: dict[str, str] = {}

    for case_id, verdict in pairs:
        if case_id not in planned_set:
            errors.append(f"unplanned result id: {case_id}")
            continue
        if case_id in observed:
            errors.append(f"duplicate result id: {case_id}")
            continue
        if verdict not in VALID_VERDICTS:
            errors.append(f"invalid verdict {verdict!r} for {case_id}")
            continue
        observed[case_id] = verdict

    counts = {PASS: 0, FAIL: 0, UNKNOWN: 0, UNAVAILABLE: 0}
    missing_ids: list[str] = []
    failed_ids: list[str] = []
    unknown_ids: list[str] = []
    unavailable_ids: list[str] = []

    for case_id in planned_list:
        if case_id not in observed:
            counts[UNKNOWN] += 1
            missing_ids.append(case_id)
            unknown_ids.append(case_id)
            continue
        verdict = observed[case_id]
        counts[verdict] += 1
        if verdict == FAIL:
            failed_ids.append(case_id)
        elif verdict == UNKNOWN:
            unknown_ids.append(case_id)
        elif verdict == UNAVAILABLE:
            unavailable_ids.append(case_id)

    executed = counts[PASS] + counts[FAIL] + counts[UNKNOWN]
    passed = (
        len(planned_list) >= 1
        and len(errors) == 0
        and counts[FAIL] == 0
        and counts[UNKNOWN] == 0
        and counts[PASS] >= 1
    )
    if len(planned_list) == 0:
        reason = "nothing ran: no planned cases"
    elif counts[PASS] == 0 and counts[FAIL] == 0 and counts[UNKNOWN] == 0 and counts[UNAVAILABLE] == len(planned_list):
        reason = "nothing ran: all planned cases are unavailable"
    elif errors:
        reason = errors[0]
    elif counts[FAIL] > 0:
        reason = f"{counts[FAIL]} case(s) failed"
    elif counts[UNKNOWN] > 0:
        reason = f"{counts[UNKNOWN]} case(s) unknown"
    else:
        reason = "passed"

    return {
        "planned": len(planned_list),
        "executed": executed,
        "counts": counts,
        "pass": counts[PASS],
        "fail": counts[FAIL],
        "unknown": counts[UNKNOWN],
        "unavailable": counts[UNAVAILABLE],
        "missing_ids": missing_ids,
        "failed_ids": failed_ids,
        "unknown_ids": unknown_ids,
        "unavailable_ids": unavailable_ids,
        "batch_errors": errors,
        "passed": passed,
        "exit_code": 0 if passed else 1,
        "reason": reason,
    }


def exit_code_for_summary(summary: Mapping[str, object]) -> int:
    """Return 0 iff the summary passed, else 1."""
    return 0 if bool(summary.get("passed")) else 1


def format_summary_line(summary: Mapping[str, object]) -> str:
    """Render a compact summary line that states when nothing ran and lists unavailable IDs apart."""
    parts = [
        f"planned={summary['planned']}",
        f"pass={summary['pass']}",
        f"fail={summary['fail']}",
        f"unknown={summary['unknown']}",
        f"unavailable={summary['unavailable']}",
    ]
    unavailable_ids = summary.get("unavailable_ids") or []
    if unavailable_ids:
        parts.append("unavailable_ids=" + ",".join(str(item) for item in unavailable_ids))
    reason = str(summary.get("reason") or "")
    if reason and not summary.get("passed"):
        parts.append(f"reason={reason}")
    return " ".join(parts)
