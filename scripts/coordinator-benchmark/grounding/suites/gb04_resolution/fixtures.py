"""Deterministic synthetic fixture builders for GB04 (Citation resolution).

Imports read-only from `grounding.*` and constructs:
- Independent `DeliveryLog` observations, `PermittedScope` boundaries, and `Citation` inputs
  for all 34 fixed GB04 slots (R01=10, R02=8, R03=10, R05=6).
- Independent expected `ReferenceVerdict`s via `grounding.reference_resolver.resolve_all`,
  strictly separating syntax, scope, and observed support.
- R05 replacement-handle oracle (suggests a replacement ONLY when exactly 1 current-job
  record verifies the supplied path, line, and excerpt; never rewrites).
- Seeded R04, R06, and R07 fixture adapters with explicit COV-02 syntax-vs-observation
  cases, darwin/linux path-case contrasts, and re-anchoring/binding annotations.
"""

from __future__ import annotations

from grounding.reference_resolver import PermittedScope
from .catalog import ALL_GB04_FIXED_SLOTS, SLOT_BY_SELECTOR
from .fixture_records import (
    GB04FixedFixture,
    R04SyntaxObservationCase as R04SyntaxObservationCase,
    R06PreparedCase as R06PreparedCase,
    R07PreparedCase as R07PreparedCase,
    suggest_replacement_handle as suggest_replacement_handle,
)
from .fixtures_coordinates import (
    build_r01_fixture,
    build_r02_fixture,
)
from .fixtures_generated import (
    build_platform_path_case_contrast as build_platform_path_case_contrast,
    build_r04_instance as build_r04_instance,
    build_r04_syntax_vs_observation_cases as build_r04_syntax_vs_observation_cases,
    build_r06_instance as build_r06_instance,
    build_r07_instance as build_r07_instance,
)
from .fixtures_refusals import (
    build_r03_fixture,
    build_r05_fixture,
)


def build_fixed_fixture(selector: str) -> GB04FixedFixture:
    """Build the deterministic synthetic fixture for any of the 34 GB04 fixed slots."""
    if selector not in SLOT_BY_SELECTOR:
        raise KeyError(f"Unknown GB04 selector: {selector!r}")

    sess = f"sess-{selector.lower()}"
    base_scope = PermittedScope(
        session_id=sess,
        worker_leg="",
        round_id="round-1",
        intent_window="intent-1",
        platform="linux",
    )

    family = selector.split("-", 1)[0]
    if family == "R01":
        return build_r01_fixture(selector, sess, base_scope)
    if family == "R02":
        return build_r02_fixture(selector, sess, base_scope)
    if family == "R03":
        return build_r03_fixture(selector, sess, base_scope)
    if family == "R05":
        return build_r05_fixture(selector, sess, base_scope)
    raise KeyError(f"Unhandled GB04 selector: {selector!r}")


def build_all_fixed_fixtures() -> dict[str, GB04FixedFixture]:
    """Build all 34 fixed GB04 fixtures keyed by selector."""
    return {slot.selector: build_fixed_fixture(slot.selector) for slot in ALL_GB04_FIXED_SLOTS}
