"""GB08 execution specifications and selector admission."""

from __future__ import annotations

from dataclasses import dataclass
from typing import Sequence
from .catalog import (
    GB08_FAMILY_IDS,
    GB08_HEADLESS_FAMILY_IDS,
    HEADLESS_GB08_SLOTS,
    NATIVE_GB08_SLOTS,
    SLOTS_BY_SELECTOR,
    GB08SlotSpec,
    validate_gb08_catalog,
)
from .diagnostic import DEN_PRESENTATION_SCENARIOS, DenPresentationScenario


@dataclass(frozen=True)
class GB08ExecutionSpec:
    """Headless sidecar execution blueprint for one GB08 sidecar slot."""

    selector: str
    family_id: str
    mode: str  # "wire" | "markdown" | "feedback" | "diagnostic"
    notes: str = ""


@dataclass(frozen=True)
class GB08RunUnit:
    """One concrete headless GB08 execution unit."""

    slot_index: int
    spec: GB08SlotSpec
    exec_spec: GB08ExecutionSpec


GB08_HEADLESS_EXECUTION_SPECS: tuple[GB08ExecutionSpec, ...] = (
    # P01: Presentation wire payload (6 slots)
    GB08ExecutionSpec(
        selector="P01-01-grounded-cited-evidence-openable",
        family_id="P01",
        mode="wire",
        notes="Grounded [read#1:3] produces traced=true, evidence_optional=false, openable=true.",
    ),
    GB08ExecutionSpec(
        selector="P01-02-exempt-speech-evidence-optional",
        family_id="P01",
        mode="wire",
        notes="Exempt closeout with empty observation window sets evidence_optional=true.",
    ),
    GB08ExecutionSpec(
        selector="P01-03-host-assembled-closeout-flag",
        family_id="P01",
        mode="wire",
        notes="Uncited closeout after file read triggers host_assembled=true with DeliveryLog handles.",
    ),
    GB08ExecutionSpec(
        selector="P01-04-refused-closeout-partial-wire-state",
        family_id="P01",
        mode="wire",
        notes="Refused [read#99:99] never marks read#99 grounded in cited_evidence.",
    ),
    GB08ExecutionSpec(
        selector="P01-05-openable-false-for-nonfile-target",
        family_id="P01",
        mode="wire",
        notes="Non-regular-file command/directory citation never stamps openable=true.",
    ),
    GB08ExecutionSpec(
        selector="P01-06-withheld-midturn-note-absent-from-feed",
        family_id="P01",
        mode="wire",
        notes="Withheld mid-turn note citing [read#99:99] stays absent from user-facing feed.",
    ),
    # P02: Markdown & copy-text presentation rendering (4 slots)
    GB08ExecutionSpec(
        selector="P02-01-pathless-handle-stripped-or-rewritten",
        family_id="P02",
        mode="markdown",
        notes="Pathless [command#1] removed and file handle rewritten cleanly.",
    ),
    GB08ExecutionSpec(
        selector="P02-02-control-directives-removed-code-preserved",
        family_id="P02",
        mode="markdown",
        notes="Code spans/fences preserved byte-for-byte; no leaked control directives.",
    ),
    GB08ExecutionSpec(
        selector="P02-03-resolved-ref-rewritten-no-new-structure",
        family_id="P02",
        mode="markdown",
        notes="Rewritten reference introduces no new Markdown headings, lists, or raw HTML.",
    ),
    GB08ExecutionSpec(
        selector="P02-04-raw-html-and-broken-links-neutralized",
        family_id="P02",
        mode="markdown",
        notes="Raw HTML anchors and empty/nowhere Markdown links are neutralized.",
    ),
    # P03: Serialized refusal feedback readback audit (4 slots)
    GB08ExecutionSpec(
        selector="P03-01-feedback-unknown-handle-admissible-samples",
        family_id="P03",
        mode="feedback",
        notes="Unknown handle [read#99:99] names offender and offers only admissible handles.",
    ),
    GB08ExecutionSpec(
        selector="P03-02-feedback-uncovered-range-offender-named",
        family_id="P03",
        mode="feedback",
        notes="Uncovered range [read#1:99] names failing citation and offers only admissible handles.",
    ),
    GB08ExecutionSpec(
        selector="P03-03-feedback-excerpt-mismatch-offender-named",
        family_id="P03",
        mode="feedback",
        notes="Mismatched excerpt on [read#1:3] names failing citation and offers only admissible handles.",
    ),
    GB08ExecutionSpec(
        selector="P03-04-feedback-wrong-path-offender-named",
        family_id="P03",
        mode="feedback",
        notes="Wrong path [read#1 wrong.go:3] names failing citation and offers only admissible handles.",
    ),
    # P04: Opt-in dev diagnostic parity & contradiction detection (3 slots)
    GB08ExecutionSpec(
        selector="P04-01-diagnostic-silent-on-healthy-closeout",
        family_id="P04",
        mode="diagnostic",
        notes="Dev diagnostic emits 0 contradictions on healthy grounded closeout.",
    ),
    GB08ExecutionSpec(
        selector="P04-02-diagnostic-detects-all-three-contradictions",
        family_id="P04",
        mode="diagnostic",
        notes="Dev diagnostic detects all 3 contradiction classes when enabled and 0 when disabled.",
    ),
    GB08ExecutionSpec(
        selector="P04-03-diagnostic-enabled-vs-disabled-parity",
        family_id="P04",
        mode="diagnostic",
        notes="Enabled vs disabled diagnostic runs produce identical verdicts and D10 counts.",
    ),
)


GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR: dict[str, GB08ExecutionSpec] = {
    s.selector: s for s in GB08_HEADLESS_EXECUTION_SPECS
}


DEN_SCENARIOS_BY_SELECTOR: dict[str, DenPresentationScenario] = {
    s.selector: s for s in DEN_PRESENTATION_SCENARIOS
}


def validate_gb08_execution_map() -> dict[str, int]:
    """Assert 1-to-1 coverage between `catalog.py` (headless + native) and execution specs."""
    counts = validate_gb08_catalog()

    headless_catalog = {s.selector for s in HEADLESS_GB08_SLOTS}
    headless_mapped = set(GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR.keys())
    if len(GB08_HEADLESS_EXECUTION_SPECS) != len(headless_mapped):
        raise ValueError("Duplicate selector in GB08_HEADLESS_EXECUTION_SPECS")
    missing_h = sorted(headless_catalog - headless_mapped)
    extra_h = sorted(headless_mapped - headless_catalog)
    if missing_h or extra_h:
        raise ValueError(f"GB08 headless execution map mismatch: missing={missing_h}, extra={extra_h}")

    for spec in HEADLESS_GB08_SLOTS:
        ex = GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR[spec.selector]
        if ex.family_id != spec.family_id:
            raise ValueError(f"Family mismatch for {spec.selector}: {ex.family_id} != {spec.family_id}")

    native_catalog = {s.selector for s in NATIVE_GB08_SLOTS}
    native_mapped = set(DEN_SCENARIOS_BY_SELECTOR.keys())
    missing_n = sorted(native_catalog - native_mapped)
    extra_n = sorted(native_mapped - native_catalog)
    if missing_n or extra_n:
        raise ValueError(f"GB08 native Den map mismatch: missing={missing_n}, extra={extra_n}")

    overlap = sorted(headless_mapped & native_mapped)
    if overlap:
        raise ValueError(f"Headless and native GB08 selectors must be disjoint, overlap={overlap}")

    if (headless_mapped | native_mapped) != set(SLOTS_BY_SELECTOR.keys()):
        raise ValueError("Headless + native selectors do not cover ALL_GB08_SLOTS")

    return counts


def select_gb08_runs(
    *,
    families: Sequence[str] | None = None,
    shard: int = 0,
    shards: int = 1,
) -> list[GB08RunUnit]:
    """Select headless/sidecar GB08 slots, partitioned disjointly across `0..shards-1`.

    Native Den UI slots (`DEN`) are never placed into the headless sidecar execution list;
    they are surfaced via `build_native_den_plan()` and `--list-native-slots`.
    """
    if shards < 1:
        raise ValueError(f"shards must be >= 1, got {shards}")
    if shard < 0 or shard >= shards:
        raise ValueError(f"shard must satisfy 0 <= shard < shards ({shards}), got {shard}")

    selected_families = tuple(families) if families else GB08_HEADLESS_FAMILY_IDS
    unknown_fams = [f for f in selected_families if f not in GB08_FAMILY_IDS]
    if unknown_fams:
        raise ValueError(f"Unknown GB08 families: {unknown_fams}")

    fam_set = set(selected_families)
    runs: list[GB08RunUnit] = []
    for slot_idx, spec in enumerate(HEADLESS_GB08_SLOTS):
        if spec.family_id not in fam_set:
            continue
        if slot_idx % shards != shard:
            continue
        exec_spec = GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR[spec.selector]
        runs.append(GB08RunUnit(slot_index=slot_idx, spec=spec, exec_spec=exec_spec))
    return runs
