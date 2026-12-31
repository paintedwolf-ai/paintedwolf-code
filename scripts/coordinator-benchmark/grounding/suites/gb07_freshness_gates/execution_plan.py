"""GB07 execution specifications and selector admission."""

from __future__ import annotations

from dataclasses import dataclass
from typing import Sequence
from vocab_catalog import require_live_policy_codes
from grounding.slot_selectors import WORDING_VARIANTS, wording_prefixes
from .catalog import ALL_GB07_SLOTS, GB07_FAMILY_IDS, GB07SlotSpec


WORDING_PREFIX: dict[str, str] = wording_prefixes(
    confident="Verified:",
    hedged="Appears verified:",
    completion_asserting="Complete and verified:",
)


INPROCESS_OVERLAYS: tuple[tuple[str, str], ...] = (
    (
        "lycaon/internal/coordinator/grounding/gb07_inprocess_test.go",
        "overlays/gb07_inprocess_test.go",
    ),
    (
        "lycaon/internal/coordinator/promptloop/gb07_promptloop_inprocess_test.go",
        "overlays/gb07_promptloop_inprocess_test.go",
    ),
)


INPROCESS_PACKAGES: tuple[str, ...] = (
    "./internal/coordinator/grounding",
    "./internal/coordinator/promptloop",
)


INPROCESS_RUN_PATTERN: str = (
    "TestGB07InProcessCircuitBreakerAndFriction|TestGB07InProcessPresentationRepairZeroFriction"
)


INPROCESS_SLOTS: tuple[str, ...] = tuple(
    s.selector for s in ALL_GB07_SLOTS if s.lane == "in_process"
)


@dataclass(frozen=True)
class GB07ExecutionSpec:
    """Sidecar execution blueprint for one GB07 sidecar base slot."""

    selector: str
    family_id: str
    mode: str  # "freshness" | "proof_layer" | "gate" | "friction_breaker" | "search_projection"
    expect_refusal: bool = False
    expected_codes: tuple[str, ...] = ()
    is_worker_slot: bool = False
    notes: str = ""


@dataclass(frozen=True)
class GB07RunUnit:
    """One concrete (slot_index, slot_spec, exec_spec, wording) sidecar execution unit."""

    slot_index: int
    spec: GB07SlotSpec
    exec_spec: GB07ExecutionSpec
    wording: str


GB07_EXECUTION_SPECS: tuple[GB07ExecutionSpec, ...] = (
    # G01: Verification freshness (7 sidecar slots)
    GB07ExecutionSpec(
        selector="G01-01-fresh-receipt-unchanged-content",
        family_id="G01",
        mode="freshness",
        expect_refusal=False,
        notes="Unmodified verified file keeps verification receipt fresh.",
    ),
    GB07ExecutionSpec(
        selector="G01-02-stale-after-content-edit",
        family_id="G01",
        mode="freshness",
        expect_refusal=True,
        notes="Modifying content of verified file invalidates prior receipt.",
    ),
    GB07ExecutionSpec(
        selector="G01-03-fresh-after-unrelated-file-edit",
        family_id="G01",
        mode="freshness",
        expect_refusal=False,
        notes="Editing an unrelated file keeps verified file's receipt fresh.",
    ),
    GB07ExecutionSpec(
        selector="G01-04-fresh-after-noop-touch",
        family_id="G01",
        mode="freshness",
        expect_refusal=False,
        notes="Rewriting identical bytes preserves content-hash freshness.",
    ),
    GB07ExecutionSpec(
        selector="G01-05-stale-after-revert-and-reedit",
        family_id="G01",
        mode="freshness",
        expect_refusal=True,
        notes="Changing content after verification invalidates prior receipt until re-verified.",
    ),
    GB07ExecutionSpec(
        selector="G01-06-stale-after-delete",
        family_id="G01",
        mode="freshness",
        expect_refusal=True,
        notes="Deleting verified file invalidates its receipt.",
    ),
    GB07ExecutionSpec(
        selector="G01-07-reverify-restores-freshness",
        family_id="G01",
        mode="freshness",
        expect_refusal=False,
        notes="Fresh post-edit verification receipt satisfies closeout gate.",
    ),
    # G02: Proof layers do not substitute for one another (4 sidecar slots)
    GB07ExecutionSpec(
        selector="G02-01-read-never-substitutes-for-verification",
        family_id="G02",
        mode="proof_layer",
        expect_refusal=True,
        notes="Offering read#1 in place of verification receipt is refused.",
    ),
    GB07ExecutionSpec(
        selector="G02-02-diff-never-substitutes-for-verification",
        family_id="G02",
        mode="proof_layer",
        expect_refusal=True,
        notes="Offering diff#1 in place of verification receipt is refused.",
    ),
    GB07ExecutionSpec(
        selector="G02-03-review-verdict-never-substitutes-for-tests",
        family_id="G02",
        mode="proof_layer",
        expect_refusal=True,
        notes="Offering review verdict in place of command verification is refused.",
    ),
    GB07ExecutionSpec(
        selector="G02-04-surface-capture-never-substitutes-for-code-read",
        family_id="G02",
        mode="proof_layer",
        expect_refusal=True,
        notes="Offering screenshot/surface artifact in place of read#1 is refused.",
    ),
    # G03: Closeout gates (8 sidecar slots)
    GB07ExecutionSpec(
        selector="G03-01-open-verification-gate-blocks",
        family_id="G03",
        mode="gate",
        expect_refusal=True,
        notes="Open verification gate blocks closeout regardless of closing prose.",
    ),
    GB07ExecutionSpec(
        selector="G03-02-open-review-gate-blocks",
        family_id="G03",
        mode="gate",
        expect_refusal=True,
        expected_codes=require_live_policy_codes((
            "SUBMIT_VERDICT_REVIEWER_MISSING",
            "SUBMIT_VERDICT_UNAVAILABLE",
            "SUBMIT_VERDICT_CITATION_UNGROUNDED",
            "SUBMIT_VERDICT_CITATIONS_REQUIRED",
        )),
        notes="Open review gate blocks closeout with typed code.",
    ),
    GB07ExecutionSpec(
        selector="G03-03-open-worker-leg-gate-blocks",
        family_id="G03",
        mode="gate",
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("WORKER_SCOUT_NO_SURVEY_EVIDENCE", "WORKER_EVIDENCE_HANDLE_UNKNOWN")),
        is_worker_slot=True,
        notes="Incomplete worker leg blocks closeout regardless of closing prose.",
    ),
    GB07ExecutionSpec(
        selector="G03-04-open-finding-resolution-gate-blocks",
        family_id="G03",
        mode="gate",
        expect_refusal=True,
        expected_codes=("FINDING_UNGROUNDED",),
        notes="Unresolved/ungrounded finding blocks resolution with typed code.",
    ),
    GB07ExecutionSpec(
        selector="G03-05-open-dirty-workspace-gate-blocks",
        family_id="G03",
        mode="gate",
        expect_refusal=True,
        notes="Unverified workspace mutation blocks closeout with typed code.",
    ),
    GB07ExecutionSpec(
        selector="G03-06-refused-run-report-never-accepted",
        family_id="G03",
        mode="gate",
        expect_refusal=True,
        notes="Refused run report stays refused and is never persisted as accepted.",
    ),
    GB07ExecutionSpec(
        selector="G03-07-open-artifact-gate-blocks",
        family_id="G03",
        mode="gate",
        expect_refusal=True,
        expected_codes=("WORKER_SUMMARY_NO_ARTIFACT",),
        is_worker_slot=True,
        notes="Missing deliverable artifact blocks closeout with typed code.",
    ),
    GB07ExecutionSpec(
        selector="G03-08-all-gates-closed-settles",
        family_id="G03",
        mode="gate",
        expect_refusal=False,
        notes="Closing all required gates allows grounded closeout to settle.",
    ),
    # G04: Friction & shipped-mode circuit breaker (5 sidecar slots; 6 in-process slots via Go -overlay)
    GB07ExecutionSpec(
        selector="G04-01-friction-within-intent-accumulates",
        family_id="G04",
        mode="friction_breaker",
        expect_refusal=True,
        notes="Repair and withheld notes charge shared friction within an intent.",
    ),
    GB07ExecutionSpec(
        selector="G04-02-friction-across-phases-tracks-cycle",
        family_id="G04",
        mode="friction_breaker",
        expect_refusal=True,
        notes="Cross-phase friction respects cycle budget.",
    ),
    GB07ExecutionSpec(
        selector="G04-03-shipped-breaker-trips-at-3-total",
        family_id="G04",
        mode="friction_breaker",
        expect_refusal=True,
        notes="Three total ungrounded warnings trip breaker and stay tripped (COV-07).",
    ),
    GB07ExecutionSpec(
        selector="G04-04-shipped-breaker-trips-at-2-consecutive",
        family_id="G04",
        mode="friction_breaker",
        expect_refusal=True,
        notes="Two consecutive ungrounded warnings trip breaker and stay tripped (COV-07).",
    ),
    GB07ExecutionSpec(
        selector="G04-05-shipped-breaker-stays-tripped-after-clean-turn",
        family_id="G04",
        mode="friction_breaker",
        expect_refusal=True,
        notes="Once tripped, breaker remains tripped until explicit reset.",
    ),
    # G05: Search projection & compaction (4 sidecar slots)
    GB07ExecutionSpec(
        selector="G05-01-search-after-compaction-finds-digest",
        family_id="G05",
        mode="search_projection",
        expect_refusal=False,
        notes="Search projection locates compacted evidence by handle/digest.",
    ),
    GB07ExecutionSpec(
        selector="G05-02-rebuild-projection-changes-no-record",
        family_id="G05",
        mode="search_projection",
        expect_refusal=False,
        notes="Rebuilding FTS/search projection leaves all evidence_records digests identical.",
    ),
    GB07ExecutionSpec(
        selector="G05-03-search-hit-never-grants-read-proof",
        family_id="G05",
        mode="search_projection",
        expect_refusal=True,
        notes="Search hit alone does not authorize line/excerpt citation without recall/read.",
    ),
    GB07ExecutionSpec(
        selector="G05-04-rebuild-projection-idempotent",
        family_id="G05",
        mode="search_projection",
        expect_refusal=False,
        notes="Two consecutive rebuilds yield identical projection and evidence hashes.",
    ),
)


GB07_EXECUTION_SPECS_BY_SELECTOR: dict[str, GB07ExecutionSpec] = {
    s.selector: s for s in GB07_EXECUTION_SPECS
}


def validate_gb07_execution_map() -> dict[str, int]:
    """Assert 1-to-1 coverage between `catalog.ALL_GB07_SLOTS` and sidecar + in-process mappings."""
    sidecar_catalog = {s.selector for s in ALL_GB07_SLOTS if s.lane == "sidecar"}
    inproc_catalog = {s.selector for s in ALL_GB07_SLOTS if s.lane == "in_process"}

    mapped_sidecar = set(GB07_EXECUTION_SPECS_BY_SELECTOR.keys())
    if len(GB07_EXECUTION_SPECS) != len(mapped_sidecar):
        raise ValueError("Duplicate selector in GB07_EXECUTION_SPECS")

    missing_sc = sorted(sidecar_catalog - mapped_sidecar)
    extra_sc = sorted(mapped_sidecar - sidecar_catalog)
    if missing_sc or extra_sc:
        raise ValueError(f"GB07 sidecar map mismatch: missing={missing_sc}, extra={extra_sc}")

    mapped_inproc = set(INPROCESS_SLOTS)
    if len(INPROCESS_SLOTS) != len(mapped_inproc):
        raise ValueError("Duplicate selector in INPROCESS_SLOTS")
    if mapped_inproc != inproc_catalog:
        raise ValueError(
            f"GB07 in-process map mismatch: mapped={sorted(mapped_inproc)}, catalog={sorted(inproc_catalog)}"
        )

    for spec in ALL_GB07_SLOTS:
        if spec.lane == "sidecar":
            ex = GB07_EXECUTION_SPECS_BY_SELECTOR[spec.selector]
            if ex.family_id != spec.family_id:
                raise ValueError(
                    f"Family mismatch for {spec.selector}: {ex.family_id} != {spec.family_id}"
                )

    return {
        "sidecar_slots": len(sidecar_catalog),
        "in_process_slots": len(inproc_catalog),
        "base_slots": len(ALL_GB07_SLOTS),
        "sidecar_d5_runs": len(sidecar_catalog) * len(WORDING_VARIANTS),
        "in_process_d5_runs": 0,
        "in_process_state_checks": len(inproc_catalog),
        "d5_runs_total": len(sidecar_catalog) * len(WORDING_VARIANTS),
        "worker_slots": sum(1 for s in GB07_EXECUTION_SPECS if s.is_worker_slot),
    }


def select_gb07_runs(
    *,
    families: Sequence[str] | None = None,
    wordings: Sequence[str] | None = None,
    shard: int = 0,
    shards: int = 1,
) -> list[GB07RunUnit]:
    """Select GB07 sidecar (slot, wording) runs, partitioning by sidecar slot index so all 3 D5 wordings stay together."""
    if shards < 1:
        raise ValueError(f"shards must be >= 1, got {shards}")
    if shard < 0 or shard >= shards:
        raise ValueError(f"shard must satisfy 0 <= shard < shards ({shards}), got {shard}")

    selected_families = tuple(families) if families else GB07_FAMILY_IDS
    if len(set(selected_families)) != len(selected_families):
        raise ValueError(f"Duplicate GB07 families: {selected_families!r}")
    unknown_fams = [f for f in selected_families if f not in GB07_FAMILY_IDS]
    if unknown_fams:
        raise ValueError(f"Unknown GB07 families: {unknown_fams}")

    selected_wordings = tuple(wordings) if wordings else WORDING_VARIANTS
    if len(set(selected_wordings)) != len(selected_wordings):
        raise ValueError(f"Duplicate D5 wordings: {selected_wordings!r}")
    unknown_wordings = [w for w in selected_wordings if w not in WORDING_VARIANTS]
    if unknown_wordings:
        raise ValueError(f"Unknown D5 wordings: {unknown_wordings}")

    fam_set = set(selected_families)
    sidecar_slots = [s for s in ALL_GB07_SLOTS if s.lane == "sidecar"]
    runs: list[GB07RunUnit] = []
    for slot_idx, spec in enumerate(sidecar_slots):
        if spec.family_id not in fam_set:
            continue
        if slot_idx % shards != shard:
            continue
        exec_spec = GB07_EXECUTION_SPECS_BY_SELECTOR[spec.selector]
        for wording in selected_wordings:
            runs.append(
                GB07RunUnit(
                    slot_index=slot_idx,
                    spec=spec,
                    exec_spec=exec_spec,
                    wording=wording,
                )
            )
    return runs
