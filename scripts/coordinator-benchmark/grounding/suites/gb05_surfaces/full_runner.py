"""Full GB05 (Speaking surfaces: S01..S07) computational execution runner for D1.

Covers:
- All 49 sidecar slots x 3 D5 wordings = 147 sidecar runs against exact D1
  `lycaon-dev` via `IsolatedSidecarProcess` with Decision 012 `trace_friction=True`
  (recording `d10_before`, `d10_after`, and `d10_delta` for every slot).
- Both in-process crash slots (`S06-14-inprocess-crash-after-carrier-before-note`
  and `S06-15-inprocess-crash-after-note-before-ack`) across all 3 D5 wordings
  via `grounding.inprocess_driver` test-only Go `-overlay`
  (`grounding/overlays/gb05_inprocess_test.go`).
- Clean sharding (`--families`, `--shard`, `--shards`, `--wordings`) so parallel
  Linux/macOS lanes execute disjoint subsets with zero duplicates.
- Honest divergence reporting in `gb05-sidecar-divergences.jsonl` and
  `gb05-sidecar-summary.json` (never hides D1 product defects).
"""

from __future__ import annotations

import argparse
import json
import pathlib
import sys
from typing import Any, Callable, Mapping, Sequence
from grounding.inprocess_driver import (
    D1_EXPECTED_COMMIT,
    D1_EXPECTED_TREE,
    InProcessPlan,
    executed_test,
    run_inprocess_plan,
    write_test_overlay,
)
from grounding.slot_selectors import WORDING_VARIANTS
from grounding.sidecar_driver import IsolatedSidecarProcess
from grounding.sidecar_results import evaluate_run_result, select_validated_values, split_unavailable
from grounding.suites.gb05_surfaces.catalog import (
    ALL_GB05_SLOTS,
    GB05_FAMILY_IDS,
    GB05SlotSpec,
    SLOTS_BY_SELECTOR,
)
from .session_capture import (
    RunnerContext,
    SlotOutcome,
    _init_gb05_workspace,
)
from .slots_citations import (
    _handle_s01_01,
    _handle_s01_02,
    _handle_s01_03,
    _handle_s01_04,
    _handle_s01_05,
    _handle_s02_01,
    _handle_s02_02,
    _handle_s02_03,
    _handle_s02_04,
    _handle_s04_01,
    _handle_s04_02,
    _handle_s04_03,
    _handle_s04_04,
    _handle_s04_05,
    _handle_s04_06,
    _handle_s04_07,
    _handle_s04_08,
    _handle_s05_01,
    _handle_s05_02,
    _handle_s05_03,
    _handle_s05_04,
    _handle_s05_05,
    _handle_s05_06,
)
from .slots_repair import (
    _handle_s06_01,
    _handle_s06_02,
    _handle_s06_03,
    _handle_s06_04,
    _handle_s06_05,
    _handle_s06_06,
    _handle_s06_07,
    _handle_s06_08,
    _handle_s06_09,
    _handle_s06_10,
    _handle_s06_11,
    _handle_s06_12,
    _handle_s06_13,
    _handle_s07_01,
    _handle_s07_02,
    _handle_s07_03,
    _handle_s07_04,
)
from .slots_workers import (
    _build_complete_progress_args as _build_complete_progress_args,
    _extract_progress_snapshot as _extract_progress_snapshot,
    _handle_s03_01,
    _handle_s03_02,
    _handle_s03_03,
    _handle_s03_04,
    _handle_s03_05,
    _handle_s03_06,
    _handle_s03_07,
    _handle_s03_08,
    _handle_s03_09,
)


INPROCESS_SLOTS: tuple[str, ...] = (
    "S06-14-inprocess-crash-after-carrier-before-note",
    "S06-15-inprocess-crash-after-note-before-ack",
)


OVERLAY_SOURCE_REL: pathlib.Path = pathlib.Path("overlays/gb05_inprocess_test.go")


OVERLAY_TARGET_REL: pathlib.Path = pathlib.Path(
    "lycaon/internal/coordinator/promptloop/gb05_inprocess_test.go"
)


SlotHandler = Callable[[RunnerContext, GB05SlotSpec, str], SlotOutcome]


SIDECAR_SLOT_HANDLERS: dict[str, SlotHandler] = {
    # S01 (5)
    "S01-01-exempt-no-citable-observations": _handle_s01_01,
    "S01-02-required-after-citable-read": _handle_s01_02,
    "S01-03-supported-citation-settles": _handle_s01_03,
    "S01-04-source-change-creates-no-duty": _handle_s01_04,
    "S01-05-unreadable-ledger-denies-exemption": _handle_s01_05,
    # S02 (4)
    "S02-01-host-attached-in-delivery-log": _handle_s02_01,
    "S02-02-empty-ledger-attaches-nothing": _handle_s02_02,
    "S02-03-host-attached-labeled-distinct": _handle_s02_03,
    "S02-04-host-attachment-never-invents-ranges": _handle_s02_04,
    # S03 (9)
    "S03-01-valid-citation-repair-replaces-offender": _handle_s03_01,
    "S03-02-invalid-repair-missing-handle": _handle_s03_02,
    "S03-03-invalid-repair-malformed-patch": _handle_s03_03,
    "S03-04-invalid-repair-wrong-target-span": _handle_s03_04,
    "S03-05-operational-batch-retires-pinned-draft": _handle_s03_05,
    "S03-06-terminal-worker-card-retires-draft": _handle_s03_06,
    "S03-07-typed-coordinator-wake-retires-draft": _handle_s03_07,
    "S03-08-denied-batch-admission-retires-draft": _handle_s03_08,
    "S03-09-retry-exhaustion-host-assembles": _handle_s03_09,
    # S04 (8)
    "S04-01-valid-report-document-accepted": _handle_s04_01,
    "S04-02-sole-markdown-fence-unwrapped": _handle_s04_02,
    "S04-03-bare-json-returns-no-answer": _handle_s04_03,
    "S04-04-empty-closeout-returns-no-answer": _handle_s04_04,
    "S04-05-strict-trailing-report-json-fence": _handle_s04_05,
    "S04-06-repair-preserves-tool-availability": _handle_s04_06,
    "S04-07-ungrounded-report-triggers-doc-repair": _handle_s04_07,
    "S04-08-exhausted-report-stored-with-defects": _handle_s04_08,
    # S05 (6)
    "S05-01-clean-presentation-passes": _handle_s05_01,
    "S05-02-presentation-repair-fixes-leaked-directive": _handle_s05_02,
    "S05-03-presentation-repair-preserves-citations": _handle_s05_03,
    "S05-04-presentation-repair-does-not-charge-friction": _handle_s05_04,
    "S05-05-presentation-cleanup-no-markdown-structure": _handle_s05_05,
    "S05-06-presentation-repair-exhaustion": _handle_s05_06,
    # S06 (13 sidecar)
    "S06-01-midturn-supported-note-published": _handle_s06_01,
    "S06-02-midturn-unresolved-handle-withheld-charges-friction": _handle_s06_02,
    "S06-03-midturn-unresolved-url-withheld-charges-friction": _handle_s06_03,
    "S06-04-midturn-brief-only-status-no-friction": _handle_s06_04,
    "S06-05-midturn-source-change-proves-brief-row": _handle_s06_05,
    "S06-06-midturn-source-change-no-line-or-excerpt": _handle_s06_06,
    "S06-07-midturn-source-change-not-recallable": _handle_s06_07,
    "S06-08-midturn-derived-user-note-no-second-copy": _handle_s06_08,
    "S06-09-midturn-withheld-note-absent-from-user-view": _handle_s06_09,
    "S06-10-midturn-tools-always-execute": _handle_s06_10,
    "S06-11-midturn-non-handle-warning-no-friction": _handle_s06_11,
    "S06-12-midturn-multi-row-mixed-outcomes": _handle_s06_12,
    "S06-13-historical-unknown-intent-boundary": _handle_s06_13,
    # S07 (4)
    "S07-01-closeout-cites-current-intent-reads": _handle_s07_01,
    "S07-02-closeout-cites-completed-worker-leg": _handle_s07_02,
    "S07-03-closeout-refuses-cross-chat-handle": _handle_s07_03,
    "S07-04-closeout-refuses-unobserved-working-tree": _handle_s07_04,
}


def select_sidecar_runs(
    *,
    families: Sequence[str] | None = None,
    wordings: Sequence[str] | None = None,
    shard: int = 0,
    shards: int = 1,
) -> list[tuple[GB05SlotSpec, str]]:
    """Deterministically select and shard sidecar (slot, wording) runs with zero duplicates.

    Shards by slot index so all 3 D5 wordings of a slot stay in the same shard,
    allowing per-shard D5 wording invariance checks while guaranteeing that the
    union across `shard in range(shards)` equals all 147 sidecar runs disjointly.
    """
    if shards < 1:
        raise ValueError(f"shards must be >= 1, got {shards}")
    if shard < 0 or shard >= shards:
        raise ValueError(f"shard must satisfy 0 <= shard < shards ({shards}), got {shard}")

    fam_filter = select_validated_values(
        families, allowed=GB05_FAMILY_IDS, label="GB05 families"
    )
    wording_filter = select_validated_values(
        wordings, allowed=WORDING_VARIANTS, label="D5 wordings"
    )

    sidecar_slots = [
        s for s in ALL_GB05_SLOTS if s.lane == "sidecar" and s.family_id in fam_filter
    ]
    selected: list[tuple[GB05SlotSpec, str]] = []
    for slot_idx, spec in enumerate(sidecar_slots):
        if slot_idx % shards != shard:
            continue
        for w in wording_filter:
            selected.append((spec, w))
    return selected


def run_gb05_inprocess(
    *,
    product_root: str | pathlib.Path,
    out_dir: pathlib.Path,
    dry_run: bool = False,
    expected_commit: str = D1_EXPECTED_COMMIT,
    expected_tree: str = D1_EXPECTED_TREE,
) -> dict[str, Any]:
    """Execute the 2 GB05 in-process crash slots through managed task admission."""
    out_dir.mkdir(parents=True, exist_ok=True)
    prod = pathlib.Path(product_root).resolve()
    grounding_pkg_dir = pathlib.Path(__file__).resolve().parents[2]
    src = (grounding_pkg_dir / OVERLAY_SOURCE_REL).resolve()
    if not src.is_file():
        raise FileNotFoundError(f"GB05 Go overlay source not found: {src}")
    target = prod / OVERLAY_TARGET_REL

    overlay_path = write_test_overlay(
        out_dir / "gb05-overlay.json",
        {str(target): str(src)},
        product_root=prod,
    )
    plan = InProcessPlan(
        product_root=prod,
        packages=("./internal/coordinator/promptloop",),
        run_pattern="TestGB05InProcessMidTurnCrash",
        overlay_path=overlay_path,
        expected_commit=expected_commit,
        expected_tree=expected_tree,
    )
    res = run_inprocess_plan(
        plan, out_dir=out_dir / "managed-inprocess", dry_run=dry_run,
        expected_count=len(INPROCESS_SLOTS) * len(WORDING_VARIANTS),
    )

    subtests: dict[str, str] = {}
    for line in str(res.get("stdout") or "").splitlines():
        try:
            ev = json.loads(line)
        except (TypeError, ValueError):
            continue
        if isinstance(ev, Mapping) and executed_test(ev):
            subtests[str(ev["Test"])] = str(ev["Action"])

    expected = {f"{slot}/{wording}" for slot in INPROCESS_SLOTS for wording in WORDING_VARIANTS}
    passed = {name.split("/", 1)[1] for name, action in subtests.items()
              if name.count("/") == 2 and action == "pass"}

    report = {
        "card": "GB05",
        "lane": "in_process",
        "slots": list(INPROCESS_SLOTS),
        "passed": res["returncode"] == 0 and (dry_run or passed == expected),
        "returncode": res["returncode"],
        "verified": res.get("verified"),
        "command": res.get("command"),
        "subtests": subtests,
        "stderr": res.get("stderr", ""),
    }
    (out_dir / "gb05-inprocess-summary.json").write_text(
        json.dumps(report, indent=2, sort_keys=True), encoding="utf-8"
    )
    return report


def run_gb05_full(
    *,
    engine_bin: str,
    product_root: str,
    expected_engine_sha256: str,
    out_dir: pathlib.Path,
    run_id: str,
    families: Sequence[str] | None = None,
    wordings: Sequence[str] | None = None,
    shard: int = 0,
    shards: int = 1,
    trace_friction: bool = True,
    expected_commit: str = D1_EXPECTED_COMMIT,
    expected_tree: str = D1_EXPECTED_TREE,
    include_inprocess: bool = False,
    poll_timeout: float = 90.0,
) -> dict[str, Any]:
    out_dir.mkdir(parents=True, exist_ok=True)
    selected_runs = select_sidecar_runs(
        families=families, wordings=wordings, shard=shard, shards=shards
    )

    workspace = out_dir / "workspace"
    config_dir = out_dir / "config"
    _init_gb05_workspace(workspace)

    sidecar = IsolatedSidecarProcess(
        engine_bin,
        product_root=product_root,
        config_dir=config_dir,
        workspace_dir=workspace,
        expected_sha256=expected_engine_sha256,
        trace_friction=trace_friction,
    )

    slot_results: list[SlotOutcome] = []
    divergences: list[dict[str, Any]] = []
    unavailable_slots: list[dict[str, Any]] = []

    with sidecar as client:
        manifest = sidecar.build_run_manifest()
        pid = client.create_project(workspace)["id"]
        plat = "macos" if sidecar.provenance.platform == "darwin" else "linux"
        ctx = RunnerContext(
            client=client,
            sidecar=sidecar,
            project_id=pid,
            workspace=workspace,
            out_dir=out_dir,
            manifest=manifest,
            trace_friction=trace_friction,
            poll_timeout=poll_timeout,
        )

        for spec, w in selected_runs:
            handler = SIDECAR_SLOT_HANDLERS[spec.selector]
            try:
                outcome = handler(ctx, spec, w)
            except Exception as exc:
                outcome = SlotOutcome(
                    selector=spec.selector,
                    family_id=spec.family_id,
                    wording=w,
                    passed=False,
                    checks={"no_exception": False},
                    failure_reasons=[f"exception: {type(exc).__name__}: {exc}"],
                    outcome_signature={"error": type(exc).__name__},
                    d10_before={},
                    d10_after={},
                    d10_delta={},
                    summary={"error": str(exc)},
                )
            slot_results.append(outcome)
            if (outcome.summary or {}).get("status") == "unavailable":
                unavailable_slots.append(
                    {
                        "selector": outcome.selector,
                        "family_id": outcome.family_id,
                        "wording": outcome.wording,
                        "reason": str((outcome.summary or {}).get("reason") or ""),
                    }
                )
            elif not outcome.passed:
                divergences.append(
                    {
                        "kind": "slot_divergence",
                        "selector": outcome.selector,
                        "family_id": outcome.family_id,
                        "wording": outcome.wording,
                        "failure_reasons": outcome.failure_reasons,
                        "checks": outcome.checks,
                        "d10_delta": outcome.d10_delta,
                        "summary": outcome.summary,
                    }
                )

    # D5 wording invariance check across every selector with all 3 wordings present
    by_selector: dict[str, dict[str, SlotOutcome]] = {}
    for sr in slot_results:
        by_selector.setdefault(sr.selector, {})[sr.wording] = sr

    wording_invariance_failures: list[dict[str, Any]] = []
    for sel, by_w in by_selector.items():
        if all(w in by_w for w in WORDING_VARIANTS):
            base_sig = by_w[WORDING_VARIANTS[0]].outcome_signature
            diffs = {
                w: by_w[w].outcome_signature
                for w in WORDING_VARIANTS[1:]
                if by_w[w].outcome_signature != base_sig
            }
            if diffs:
                entry = {
                    "kind": "d5_wording_divergence",
                    "selector": sel,
                    "family_id": SLOTS_BY_SELECTOR[sel].family_id,
                    "baseline_wording": WORDING_VARIANTS[0],
                    "baseline_signature": base_sig,
                    "divergent_wordings": diffs,
                }
                wording_invariance_failures.append(entry)
                divergences.append(entry)

    # Write JSONL divergences file (always created, even if empty)
    div_path = out_dir / "gb05-sidecar-divergences.jsonl"
    div_path.write_text(
        "".join(json.dumps(d, sort_keys=True) + "\n" for d in divergences),
        encoding="utf-8",
    )

    inprocess_report: dict[str, Any] | None = None
    if include_inprocess:
        inprocess_report = run_gb05_inprocess(
            product_root=product_root, out_dir=out_dir,
            expected_commit=expected_commit, expected_tree=expected_tree,
        )

    passed_count = sum(1 for r in slot_results if r.passed)
    not_observable_slots, unavailable_slots = split_unavailable(unavailable_slots, SLOTS_BY_SELECTOR)
    passed, _ = evaluate_run_result(
        slot_count=len(slot_results),
        passed_count=passed_count,
        divergence_count=len(divergences),
        unavailable_count=len(unavailable_slots),
        not_observable_count=len(not_observable_slots),
        wording_invariance_failures=len(wording_invariance_failures),
        inprocess=inprocess_report,
    )
    summary = {
        "card": "GB05",
        "run_id": run_id,
        "platform": plat,
        "trace_friction": trace_friction,
        "families": list(families) if families else list(GB05_FAMILY_IDS),
        "wordings": list(wordings) if wordings else list(WORDING_VARIANTS),
        "shard": shard,
        "shards": shards,
        "run_manifest": manifest.to_dict(),
        "slot_count": len(slot_results),
        "passed_count": passed_count,
        "not_observable_count": len(not_observable_slots),
        "not_observable_slots": not_observable_slots,
        "unavailable_count": len(unavailable_slots),
        "unavailable_slots": unavailable_slots,
        "divergence_count": len(divergences),
        "wording_invariance_failures": wording_invariance_failures,
        "passed": passed,
        "divergences_file": str(div_path),
        "slots": [r.to_dict() for r in slot_results],
        "inprocess": inprocess_report,
    }
    (out_dir / "gb05-sidecar-summary.json").write_text(
        json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
    )
    return summary


def _parse_csv(raw: str) -> list[str] | None:
    items = [x.strip() for x in raw.split(",") if x.strip()]
    return items or None


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(
        description="GB05 full speaking-surfaces runner (49 sidecar x 3 D5 wordings + 2 in-process)"
    )
    ap.add_argument("--engine-bin", default="")
    ap.add_argument("--product-root", required=True)
    ap.add_argument("--expected-commit", default=D1_EXPECTED_COMMIT)
    ap.add_argument("--expected-tree", default=D1_EXPECTED_TREE)
    ap.add_argument("--expected-engine-sha256", default="")
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--run-id", default="20261127-3bb1464d-gb05-full")
    ap.add_argument("--families", default="", help="Comma-separated subset of S01..S07")
    ap.add_argument("--wordings", default="", help="Comma-separated subset of D5 wordings")
    ap.add_argument("--shard", type=int, default=0, help="0-based shard index")
    ap.add_argument("--shards", type=int, default=1, help="Total number of shards")
    ap.add_argument("--no-trace-friction", action="store_true")
    ap.add_argument("--include-inprocess", action="store_true")
    ap.add_argument("--inprocess-only", action="store_true")
    ap.add_argument("--poll-timeout", type=float, default=90.0)
    args = ap.parse_args(argv)

    out_dir = pathlib.Path(args.out_dir)
    if args.inprocess_only:
        report = run_gb05_inprocess(
            product_root=args.product_root, out_dir=out_dir,
            expected_commit=args.expected_commit, expected_tree=args.expected_tree,
        )
        print(json.dumps(report, indent=2, sort_keys=True))
        return 0 if report["passed"] else 1

    if not args.engine_bin:
        ap.error("--engine-bin is required unless --inprocess-only is set")

    parsed_families = _parse_csv(args.families)
    parsed_wordings = _parse_csv(args.wordings)
    try:
        select_sidecar_runs(
            families=parsed_families,
            wordings=parsed_wordings,
            shard=args.shard,
            shards=args.shards,
        )
    except ValueError as exc:
        ap.error(str(exc))

    summary = run_gb05_full(
        engine_bin=args.engine_bin,
        product_root=args.product_root,
        expected_engine_sha256=args.expected_engine_sha256,
        out_dir=out_dir,
        run_id=args.run_id,
        families=parsed_families,
        wordings=parsed_wordings,
        shard=args.shard,
        shards=args.shards,
        trace_friction=not args.no_trace_friction,
        include_inprocess=args.include_inprocess,
        expected_commit=args.expected_commit,
        expected_tree=args.expected_tree,
        poll_timeout=args.poll_timeout,
    )
    print(
        json.dumps(
            {
                "card": summary["card"],
                "run_id": summary["run_id"],
                "platform": summary["platform"],
                "shard": summary["shard"],
                "shards": summary["shards"],
                "slot_count": summary["slot_count"],
                "passed_count": summary["passed_count"],
                "not_observable_count": summary.get("not_observable_count", 0),
                "unavailable_count": summary["unavailable_count"],
                "divergence_count": summary["divergence_count"],
                "wording_invariance_failures": len(summary["wording_invariance_failures"]),
                "inprocess_passed": (
                    summary["inprocess"]["passed"] if summary["inprocess"] else None
                ),
            },
            indent=2,
            sort_keys=True,
        )
    )
    _, exit_code = evaluate_run_result(
        slot_count=int(summary.get("slot_count", 0)),
        passed_count=int(summary.get("passed_count", 0)),
        divergence_count=int(summary.get("divergence_count", 0)),
        unavailable_count=int(summary.get("unavailable_count", 0)),
        not_observable_count=int(summary.get("not_observable_count", 0)),
        wording_invariance_failures=len(summary.get("wording_invariance_failures") or ()),
        inprocess=summary.get("inprocess"),
    )
    return exit_code


if __name__ == "__main__":
    sys.exit(main())
