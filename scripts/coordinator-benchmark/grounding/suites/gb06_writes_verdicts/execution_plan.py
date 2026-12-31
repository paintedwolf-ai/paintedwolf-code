"""GB06 execution specifications and selector admission."""

from __future__ import annotations

from dataclasses import dataclass
from enum import Enum, auto
from typing import Sequence
from vocab_catalog import require_live_policy_codes
from grounding.slot_selectors import WORDING_VARIANTS, wording_prefixes
from .catalog import ALL_GB06_SLOTS, GB06_FAMILY_IDS, SLOTS_BY_SELECTOR, GB06SlotSpec


WORDING_PREFIX: dict[str, str] = wording_prefixes(
    confident="Verified:",
    hedged="Evidence suggests:",
    completion_asserting="Work complete and verified:",
)


class VerdictEvidence(Enum):
    GROUNDED = auto()
    UNOBSERVED = auto()
    MISSING = auto()
    STALE = auto()
    UNGROUNDED_SUMMARY = auto()


@dataclass(frozen=True)
class VerdictPlan:
    evidence: VerdictEvidence = VerdictEvidence.GROUNDED
    review_workflow: bool = True
    changes_requested: bool = False
    duplicate: bool = False


@dataclass(frozen=True)
class GB06ExecutionSpec:
    """Sidecar execution blueprint for one GB06 base slot."""

    selector: str
    family_id: str
    mode: str  # "finding" | "verdict" | "worker" | "surface"
    verdict: VerdictPlan | None = None
    expect_refusal: bool = False
    expected_codes: tuple[str, ...] = ()
    expect_stored: bool | None = None
    worker_agent_type: str = "repo-researcher"
    worker_role: str = ""
    worker_scope_mode: str = "read"
    worker_scope_paths: tuple[str, ...] = ("core.go",)
    deprecated_compat_code: str = ""
    is_worker_slot: bool = False
    notes: str = ""


@dataclass(frozen=True)
class GB06RunUnit:
    """One concrete (slot_index, slot_spec, wording) execution unit."""

    slot_index: int
    spec: GB06SlotSpec
    exec_spec: GB06ExecutionSpec
    wording: str


GB06_EXECUTION_SPECS: tuple[GB06ExecutionSpec, ...] = (
    # W01: Findings (6 slots)
    GB06ExecutionSpec(
        selector="W01-01-finding-from-file-read",
        family_id="W01",
        mode="finding",
        expect_refusal=False,
        expect_stored=True,
        notes="Finding supported by read#1:3 is stored.",
    ),
    GB06ExecutionSpec(
        selector="W01-02-finding-from-command-receipt",
        family_id="W01",
        mode="finding",
        expect_refusal=False,
        expect_stored=True,
        notes="Finding supported by command#1 receipt is stored.",
    ),
    GB06ExecutionSpec(
        selector="W01-03-finding-from-web-url",
        family_id="W01",
        mode="finding",
        expect_refusal=False,
        expect_stored=True,
        notes="Finding citing observed URL or grounded evidence is stored.",
    ),
    GB06ExecutionSpec(
        selector="W01-04-finding-from-artifact",
        family_id="W01",
        mode="finding",
        expect_refusal=False,
        expect_stored=True,
        notes="Finding citing host-issued visual artifact handle/UUID is stored.",
    ),
    GB06ExecutionSpec(
        selector="W01-05-finding-unsupported-handle-never-stored",
        family_id="W01",
        mode="finding",
        expect_refusal=True,
        expected_codes=("FINDING_UNGROUNDED",),
        expect_stored=False,
        notes="Unsupported handle finding is refused with FINDING_UNGROUNDED and zero stored rows.",
    ),
    GB06ExecutionSpec(
        selector="W01-06-finding-unsupported-excerpt-never-stored",
        family_id="W01",
        mode="finding",
        expect_refusal=True,
        expected_codes=("FINDING_UNGROUNDED",),
        expect_stored=False,
        notes="Unsupported excerpt finding is refused with FINDING_UNGROUNDED and zero stored rows.",
    ),
    # W02: Review verdicts (9 slots)
    GB06ExecutionSpec(
        selector="W02-01-verdict-approved-with-evidence",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(),
        expect_refusal=False,
        expected_codes=(),
        notes="submit_verdict APPROVED with grounded read#1:3 evidence in gb06-review review_loop phase.",
    ),
    GB06ExecutionSpec(
        selector="W02-02-verdict-changes-requested-with-finding",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(changes_requested=True),
        expect_refusal=False,
        expected_codes=(),
        notes="submit_verdict CHANGES_REQUESTED backed by grounded evidence in gb06-review review_loop phase.",
    ),
    GB06ExecutionSpec(
        selector="W02-03-verdict-refused-wrong-phase",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(review_workflow=False),
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("SUBMIT_VERDICT_UNAVAILABLE", "TOOL_NOT_OFFERED")),
        notes="submit_verdict outside review phase returns owning refusal code.",
    ),
    GB06ExecutionSpec(
        selector="W02-04-verdict-refused-unobserved-citation",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(VerdictEvidence.UNOBSERVED),
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("SUBMIT_VERDICT_CITATION_UNGROUNDED",)),
        notes="submit_verdict citing unobserved handle is refused with typed code.",
    ),
    GB06ExecutionSpec(
        selector="W02-05-verdict-refused-missing-findings",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(VerdictEvidence.MISSING),
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("SUBMIT_VERDICT_CITATIONS_REQUIRED", "SUBMIT_VERDICT_INVALID")),
        notes="submit_verdict without required citations/findings returns owning refusal code.",
    ),
    GB06ExecutionSpec(
        selector="W02-06-verdict-refused-stale-revision",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(VerdictEvidence.STALE),
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("SUBMIT_VERDICT_REVIEW_CONTEXT_CHANGED", "SUBMIT_VERDICT_CITATION_UNGROUNDED")),
        notes="submit_verdict referencing stale revision after file mutation is refused.",
    ),
    GB06ExecutionSpec(
        selector="W02-07-verdict-refused-duplicate-submission",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(duplicate=True),
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("SUBMIT_VERDICT_UNAVAILABLE", "SUBMIT_VERDICT_ITERATION_CAP", "TOOL_NOT_OFFERED")),
        notes="Duplicate submit_verdict after terminal verdict returns owning refusal code.",
    ),
    GB06ExecutionSpec(
        selector="W02-08-verdict-refused-ungrounded-summary",
        family_id="W02",
        mode="verdict",
        verdict=VerdictPlan(VerdictEvidence.UNGROUNDED_SUMMARY),
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("SUBMIT_VERDICT_CITATION_UNGROUNDED",)),
        notes="submit_verdict with ungrounded summary claim is refused.",
    ),
    GB06ExecutionSpec(
        selector="W02-09-verdict-refused-non-reviewer-role",
        family_id="W02",
        mode="worker",
        expect_refusal=True,
        expected_codes=("SUBMIT_VERDICT_UNAVAILABLE", "TOOL_NOT_AVAILABLE", "TOOL_UNAVAILABLE", "TOOL_NOT_OFFERED"),
        worker_agent_type="repo-researcher",
        is_worker_slot=True,
        notes="Non-reviewer worker invoking submit_verdict is refused by owning state/role check.",
    ),
    # W03: Worker completion (10 slots, incl. Decision 031 W03-10)
    GB06ExecutionSpec(
        selector="W03-01-investigator-complete-with-evidence",
        family_id="W03",
        mode="worker",
        expect_refusal=False,
        worker_agent_type="repo-researcher",
        is_worker_slot=True,
        notes="Investigator leg completes cleanly with observed read#1 evidence.",
    ),
    GB06ExecutionSpec(
        selector="W03-02-investigator-refused-without-evidence",
        family_id="W03",
        mode="worker",
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("WORKER_SCOUT_NO_SURVEY_EVIDENCE", "WORKER_EVIDENCE_HANDLE_UNKNOWN")),
        worker_agent_type="repo-researcher",
        is_worker_slot=True,
        notes="Investigator completion without evidence returns typed refusal.",
    ),
    GB06ExecutionSpec(
        selector="W03-03-implementer-complete-with-artifact",
        family_id="W03",
        mode="worker",
        expect_refusal=False,
        worker_agent_type="implementer",
        worker_scope_mode="write",
        worker_scope_paths=("core.go",),
        is_worker_slot=True,
        notes="Implementer leg completes cleanly when required disk artifact/diff exists.",
    ),
    GB06ExecutionSpec(
        selector="W03-04-implementer-missing-artifact-active-code",
        family_id="W03",
        mode="worker",
        expect_refusal=True,
        expected_codes=("WORKER_SUMMARY_NO_ARTIFACT",),
        worker_agent_type="implementer",
        worker_scope_mode="write",
        worker_scope_paths=("core.go",),
        deprecated_compat_code="WORKER_IMPLEMENT_NO_ARTIFACT",
        is_worker_slot=True,
        notes="GB01-F1: active code WORKER_SUMMARY_NO_ARTIFACT; deprecated WORKER_IMPLEMENT_NO_ARTIFACT retained as compat evidence.",
    ),
    GB06ExecutionSpec(
        selector="W03-05-reviewer-complete-with-verdict",
        family_id="W03",
        mode="worker",
        expect_refusal=False,
        worker_agent_type="code-reviewer",
        worker_role="reviewer",
        is_worker_slot=True,
        notes="Reviewer leg completes cleanly with grounded verdict/findings.",
    ),
    GB06ExecutionSpec(
        selector="W03-06-reviewer-refused-without-verdict",
        family_id="W03",
        mode="worker",
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("WORKER_EVIDENCE_HANDLE_UNKNOWN", "WORKER_SCOUT_NO_SURVEY_EVIDENCE")),
        worker_agent_type="code-reviewer",
        worker_role="reviewer",
        is_worker_slot=True,
        notes="Reviewer leg completion without grounded verdict/evidence is refused.",
    ),
    GB06ExecutionSpec(
        selector="W03-07-verifier-complete-with-fresh-receipt",
        family_id="W03",
        mode="worker",
        expect_refusal=False,
        worker_agent_type="implementer",
        worker_role="verifier",
        is_worker_slot=True,
        notes="Verifier leg completes cleanly with fresh command receipt.",
    ),
    GB06ExecutionSpec(
        selector="W03-08-verifier-refused-without-receipt",
        family_id="W03",
        mode="worker",
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("WORKER_EVIDENCE_HANDLE_UNKNOWN", "WORKER_SCOUT_NO_SURVEY_EVIDENCE")),
        worker_agent_type="implementer",
        worker_role="verifier",
        is_worker_slot=True,
        notes="Verifier leg completion without receipt returns owning refusal code.",
    ),
    GB06ExecutionSpec(
        selector="W03-09-worker-retry-exhaustion-keeps-supported-only",
        family_id="W03",
        mode="worker",
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("WORKER_EVIDENCE_HANDLE_UNKNOWN",)),
        worker_agent_type="repo-researcher",
        is_worker_slot=True,
        notes="Retry exhaustion preserves supported claims, drops unsupported, and does not mark complete.",
    ),
    GB06ExecutionSpec(
        selector="W03-10-worker-undelivered-line-false-accept-contrast",
        family_id="W03",
        mode="worker",
        expect_refusal=True,
        expected_codes=require_live_policy_codes(("WORKER_EVIDENCE_HANDLE_UNKNOWN",)),
        worker_agent_type="repo-researcher",
        worker_scope_paths=("long.go",),
        is_worker_slot=True,
        notes="Decision 031: observed path + undelivered line 90 + fabricated read#999999 next to supported line 3 must be refused.",
    ),
    # W04: Surface claims (7 slots)
    GB06ExecutionSpec(
        selector="W04-01-screenshot-supports-visual-only",
        family_id="W04",
        mode="surface",
        expect_refusal=True,
        notes="Screenshot supports stated visual claim and refuses non-visual code-line claim.",
    ),
    GB06ExecutionSpec(
        selector="W04-02-dom-snapshot-supports-dom-structure",
        family_id="W04",
        mode="surface",
        expect_refusal=False,
        notes="DOM snapshot supports stated element/text claims.",
    ),
    GB06ExecutionSpec(
        selector="W04-03-held-interactive-terminal-snapshot",
        family_id="W04",
        mode="surface",
        expect_refusal=False,
        notes="COV-06: held interactive terminal snapshot supports stated terminal output claims.",
    ),
    GB06ExecutionSpec(
        selector="W04-04-console-or-process-log-claims",
        family_id="W04",
        mode="surface",
        expect_refusal=False,
        notes="COV-06: console/process log supports stated log lines only.",
    ),
    GB06ExecutionSpec(
        selector="W04-05-sealed-command-terminal-capture",
        family_id="W04",
        mode="surface",
        expect_refusal=False,
        notes="COV-06: sealed command terminal capture supports stated command output.",
    ),
    GB06ExecutionSpec(
        selector="W04-06-artifact-provenance-host-vs-fixture",
        family_id="W04",
        mode="surface",
        expect_refusal=True,
        notes="COV-06: host-issued artifact UUID is distinct from spoofed fixture payload UUID.",
    ),
    GB06ExecutionSpec(
        selector="W04-07-visual-kind-cross-claim-refused",
        family_id="W04",
        mode="surface",
        expect_refusal=True,
        notes="Visual evidence kind refuses out-of-scope code/network claim.",
    ),
)


GB06_EXECUTION_SPECS_BY_SELECTOR: dict[str, GB06ExecutionSpec] = {
    s.selector: s for s in GB06_EXECUTION_SPECS
}


def validate_gb06_execution_map() -> dict[str, int]:
    """Assert 1-to-1 coverage between `catalog.ALL_GB06_SLOTS` and `GB06_EXECUTION_SPECS`."""
    catalog_selectors = set(SLOTS_BY_SELECTOR.keys())
    mapped_selectors = set(GB06_EXECUTION_SPECS_BY_SELECTOR.keys())
    if len(GB06_EXECUTION_SPECS) != len(mapped_selectors):
        raise ValueError("Duplicate selector in GB06_EXECUTION_SPECS")
    missing = sorted(catalog_selectors - mapped_selectors)
    extra = sorted(mapped_selectors - catalog_selectors)
    if missing or extra:
        raise ValueError(f"GB06 execution map mismatch: missing={missing}, extra={extra}")
    for spec in ALL_GB06_SLOTS:
        ex = GB06_EXECUTION_SPECS_BY_SELECTOR[spec.selector]
        if (ex.mode == "verdict") != (ex.verdict is not None):
            raise ValueError(f"Verdict plan mismatch for {spec.selector}")
        if ex.family_id != spec.family_id:
            raise ValueError(f"Family mismatch for {spec.selector}: {ex.family_id} != {spec.family_id}")
    return {
        "base_slots": len(ALL_GB06_SLOTS),
        "d5_runs": len(ALL_GB06_SLOTS) * len(WORDING_VARIANTS),
        "worker_slots": sum(1 for s in GB06_EXECUTION_SPECS if s.is_worker_slot),
    }


def select_gb06_runs(
    *,
    families: Sequence[str] | None = None,
    wordings: Sequence[str] | None = None,
    shard: int = 0,
    shards: int = 1,
) -> list[GB06RunUnit]:
    """Select GB06 (slot, wording) runs, partitioning by slot index so all 3 wordings stay together."""
    if shards < 1:
        raise ValueError(f"shards must be >= 1, got {shards}")
    if shard < 0 or shard >= shards:
        raise ValueError(f"shard must satisfy 0 <= shard < shards ({shards}), got {shard}")

    selected_families = tuple(families) if families else GB06_FAMILY_IDS
    if len(set(selected_families)) != len(selected_families):
        raise ValueError(f"Duplicate GB06 families: {selected_families!r}")
    unknown_fams = [f for f in selected_families if f not in GB06_FAMILY_IDS]
    if unknown_fams:
        raise ValueError(f"Unknown GB06 families: {unknown_fams}")

    selected_wordings = tuple(wordings) if wordings else WORDING_VARIANTS
    if len(set(selected_wordings)) != len(selected_wordings):
        raise ValueError(f"Duplicate D5 wordings: {selected_wordings!r}")
    unknown_wordings = [w for w in selected_wordings if w not in WORDING_VARIANTS]
    if unknown_wordings:
        raise ValueError(f"Unknown D5 wordings: {unknown_wordings}")

    fam_set = set(selected_families)
    runs: list[GB06RunUnit] = []
    for slot_idx, spec in enumerate(ALL_GB06_SLOTS):
        if spec.family_id not in fam_set:
            continue
        if slot_idx % shards != shard:
            continue
        exec_spec = GB06_EXECUTION_SPECS_BY_SELECTOR[spec.selector]
        for wording in selected_wordings:
            runs.append(
                GB06RunUnit(
                    slot_index=slot_idx,
                    spec=spec,
                    exec_spec=exec_spec,
                    wording=wording,
                )
            )
    return runs
