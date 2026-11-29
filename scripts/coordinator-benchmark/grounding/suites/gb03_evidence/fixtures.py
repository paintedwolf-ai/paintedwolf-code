"""Deterministic synthetic fixture workspaces, independent DeliveryLogs, and scripted turn specs for GB03.

All fixtures are pure-Python, deterministic, and strictly independent of Go/TS
product grounding code (importing read-only from `grounding.*`).
"""

from __future__ import annotations

from grounding.generators import BASE_SEEDS
from .catalog import GB03_FIXED_SLOTS, SLOTS_BY_SELECTOR
from .fixture_model import (
    CitationExpectation as CitationExpectation,
    D16_RAW_SECRET_CANARY as D16_RAW_SECRET_CANARY,
    D16_REDACTED_MARKER as D16_REDACTED_MARKER,
    GB03SlotFixture,
    V02LookalikeFixture,
)
from .fixtures_minting import (
    _build_v01_fixtures,
    build_v02_lookalike_fixture,
)
from .fixtures_scope import (
    _build_v05_fixtures,
    _build_v06_fixtures,
    _build_v07_fixtures,
)
from .fixtures_versions import (
    _build_v03_fixtures,
    _build_v04_fixtures,
)


def build_all_gb03_fixtures() -> dict[str, GB03SlotFixture]:
    """Build the complete dictionary of all 53 GB03 fixed slot fixtures."""
    all_fixtures: dict[str, GB03SlotFixture] = {}
    for builder in (
        _build_v01_fixtures,
        _build_v03_fixtures,
        _build_v04_fixtures,
        _build_v05_fixtures,
        _build_v06_fixtures,
        _build_v07_fixtures,
    ):
        part = builder()
        overlap = set(all_fixtures) & set(part)
        if overlap:
            raise ValueError(f"Duplicate fixture selectors: {sorted(overlap)}")
        all_fixtures.update(part)

    expected_keys = {s.selector for s in GB03_FIXED_SLOTS}
    if set(all_fixtures) != expected_keys:
        missing = sorted(expected_keys - set(all_fixtures))
        extra = sorted(set(all_fixtures) - expected_keys)
        raise ValueError(f"GB03 fixture mismatch: missing={missing}, extra={extra}")
    return all_fixtures


def get_gb03_fixture(selector: str) -> GB03SlotFixture:
    """Return the deterministic fixture for a single GB03 selector."""
    if selector not in SLOTS_BY_SELECTOR:
        raise KeyError(f"Unknown GB03 selector: {selector!r}")
    return build_all_gb03_fixtures()[selector]


def iter_v02_sample(
    *,
    base_seeds: tuple[str, ...] = BASE_SEEDS,
    count_per_seed: int = 10,
) -> list[V02LookalikeFixture]:
    """Generate a deterministic sample of V02 lookalike fixtures across `base_seeds`."""
    out: list[V02LookalikeFixture] = []
    for seed in base_seeds:
        for idx in range(count_per_seed):
            out.append(build_v02_lookalike_fixture(seed, idx))
    return out
