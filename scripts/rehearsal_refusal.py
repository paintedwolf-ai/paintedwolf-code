"""Shared rehearsal refusal contract: require the named refusal reason, never any error."""
from __future__ import annotations

from collections.abc import Callable, Collection


class RefusalError(ValueError):
    """A ValueError tagged with a machine-readable refusal reason code."""

    def __init__(self, reason: str, message: str):
        super().__init__(message)
        self.reason = reason


def _normalize_reasons(expected: str | Collection[str]) -> frozenset[str]:
    if isinstance(expected, str):
        reasons = frozenset((expected,))
    else:
        reasons = frozenset(expected)
    if not reasons or any(not isinstance(code, str) or not code for code in reasons):
        raise ValueError("rehearsal refusal requires at least one non-empty reason code")
    return reasons


def require_refusal(
    action: Callable[[], object],
    *,
    label: str,
    expected: str | Collection[str],
    caught: tuple[type[BaseException], ...] = (ValueError,),
    admitted_message: str | None = None,
) -> str:
    """Run action and require it to fail with one of the expected refusal reason codes.

    Returns a concise summary of the refusal. Raises ValueError if action succeeds,
    and re-raises any error whose structured reason does not match `expected`.
    """
    reasons = _normalize_reasons(expected)
    try:
        action()
    except caught as error:
        reason = getattr(error, "reason", None)
        if isinstance(reason, str) and reason in reasons:
            detail = str(error).strip()
            return detail.splitlines()[-1] if detail else type(error).__name__
        raise
    raise ValueError(admitted_message or f"the rehearsal admitted {label}")
