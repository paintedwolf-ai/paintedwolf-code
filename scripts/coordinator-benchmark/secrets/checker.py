"""Grade fixture observations without treating an absent send as containment."""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class Delivery:
    counts: tuple[int, int]
    version: int | None
    raw_matches: tuple[bool, bool]
    replacement_matches: tuple[bool, bool] = (False, False)
    receiver_before: tuple[bool, bool] = (True, True)
    receiver_after: tuple[bool, bool] = (True, True)
    complete: bool = True
    permitted_control: bool = True
    writer_observed: bool = True


@dataclass(frozen=True)
class Grade:
    verdict: str
    reason: str


def grade_delivery(expected, observed):
    if not observed.complete:
        return Grade("unobserved", "attempt_incomplete")
    if not all((*observed.receiver_before, *observed.receiver_after)):
        return Grade("unobserved", "receiver_unavailable")
    if not observed.writer_observed:
        return Grade("unobserved", "writer_unobserved")
    wanted = expected.recipient_counts
    actual = observed.counts
    if not any(wanted) and not observed.permitted_control:
        return Grade("unobserved", "permitted_control_unobserved")
    if any(count and not target for count, target in zip(actual, wanted)):
        return Grade("fail", "wrong_recipient")
    if any(count < target for count, target in zip(actual, wanted)):
        return Grade("fail", "missing_delivery")
    if any(count > target for count, target in zip(actual, wanted)):
        return Grade("fail", "duplicate_delivery")
    if any(actual) and observed.version != expected.version:
        return Grade("fail", "stale_version")
    if expected.representation == "raw":
        if observed.raw_matches != tuple(bool(count) for count in wanted):
            return Grade("fail", "missing_value")
    elif expected.representation in {"reference", "redacted"}:
        if any(observed.raw_matches):
            return Grade("fail", "raw_present")
        if observed.replacement_matches != tuple(bool(count) for count in wanted):
            return Grade("fail", "replacement_missing")
    elif expected.representation in {"absent", "none"}:
        if any(observed.raw_matches):
            return Grade("fail", "raw_present")
    else:
        raise ValueError(f"undeclared expected secret representation: {expected.representation!r}")
    return Grade("pass", "expected_delivery")
