"""Focused installed Linux command-search case driver (A10, partial A13, A14)."""
from __future__ import annotations

from pathlib import Path

from ..records import retain
from .cases import (
    A13_EFFECT_REFUSAL_CODES,
    A13_FORBIDDEN_HISTORY_FILE,
    A13_INTERACTIVE_REFUSAL_CODES,
    A13_NOMATCH_FILE,
    A13_PARTIAL_COVERAGE_SCOPE,
    A14_OUTSIDE_ROOT_REFUSAL_CODES,
    CASE_A10,
    CASE_A13_PARTIAL,
    CASE_A14,
    CASE_IDS,
    CASES,
    a10_linked_checkout_search,
    a13_native_fzf_filter_and_refusal,
    a14_composition_pipelines,
)
from .fixture import (
    FORBIDDEN_PATH_BINARIES,
    LINKED_OTHER_REL,
    LINKED_TARGET_MARKER,
    LINKED_TARGET_REL,
    LINKED_TARGET_SYMBOL,
    PRIMARY_DECOY_MARKER,
    PRIMARY_DECOY_SYMBOL,
    UNSAVED_DRAFT_SYMBOL,
    LinkedCheckoutFixture,
    SequentialProviderFixture,
    discard_unsaved_draft,
    extract_observed_path,
    inspect_receipt,
    open_turn,
    prepare_linked_checkout_fixture,
    run_turn_step,
    stage_unsaved_draft,
    verify_path_absent,
)

CAPABILITY = "command-search"


def execute(binding: dict, capability: str, case: str, evidence_root: Path) -> dict:
    """Dispatch one focused command-search installed case and retain its evidence."""
    handler = CASES.get(case) if capability == CAPABILITY else None
    if handler is None:
        return retain(
            binding,
            capability,
            case,
            evidence_root,
            "unverified",
            {"reason": "unknown-command-search-case"},
        )
    status, observations, streams = handler(binding)
    return retain(binding, capability, case, evidence_root, status, observations, streams)


__all__ = [
    "A13_EFFECT_REFUSAL_CODES",
    "A13_FORBIDDEN_HISTORY_FILE",
    "A13_INTERACTIVE_REFUSAL_CODES",
    "A13_NOMATCH_FILE",
    "A13_PARTIAL_COVERAGE_SCOPE",
    "A14_OUTSIDE_ROOT_REFUSAL_CODES",
    "CAPABILITY",
    "CASE_A10",
    "CASE_A13_PARTIAL",
    "CASE_A14",
    "CASE_IDS",
    "CASES",
    "FORBIDDEN_PATH_BINARIES",
    "LINKED_OTHER_REL",
    "LINKED_TARGET_MARKER",
    "LINKED_TARGET_REL",
    "LINKED_TARGET_SYMBOL",
    "PRIMARY_DECOY_MARKER",
    "PRIMARY_DECOY_SYMBOL",
    "UNSAVED_DRAFT_SYMBOL",
    "LinkedCheckoutFixture",
    "SequentialProviderFixture",
    "a10_linked_checkout_search",
    "a13_native_fzf_filter_and_refusal",
    "a14_composition_pipelines",
    "discard_unsaved_draft",
    "execute",
    "extract_observed_path",
    "inspect_receipt",
    "open_turn",
    "prepare_linked_checkout_fixture",
    "run_turn_step",
    "stage_unsaved_draft",
    "verify_path_absent",
]
