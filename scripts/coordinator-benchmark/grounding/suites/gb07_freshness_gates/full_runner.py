"""Full GB07 execution runner (Freshness, closeout gates, friction: G01..G05).

Covers all 34 fixed GB07 slots x 3 D5 wordings = 102 runs per platform matching `catalog.py`,
`ledger.md`, Decision 002 (COV-07), D8 (in-process block mode), D10 (friction counters),
and Decision 045 (report `friction_units` and `worker_report_refusals` side by side, NEVER summed):
- 28 sidecar slots x 3 D5 wordings = 84 sidecar runs (`G01`, `G02`, `G03`, `G04` shipped, `G05`)
- 6 in-process slots x 3 D5 wordings = 18 in-process subtests (`G04-06`..`G04-11`) via test-only Go `-overlay`

Outputs:
- `gb07-sidecar-summary.json`
- `gb07-sidecar-divergences.jsonl`
- `gb07-inprocess-summary.json` (when in-process lane runs)
"""

from __future__ import annotations

import argparse
import json
import pathlib
import sys
from typing import Any, Mapping, Sequence
from grounding.inprocess_driver import (
    D1_EXPECTED_COMMIT,
    D1_EXPECTED_TREE,
    InProcessPlan,
    run_inprocess_plan,
    validate_test_only_overlay,
    write_test_overlay,
)
from grounding.slot_selectors import WORDING_VARIANTS
from grounding.sidecar_driver import IsolatedSidecarProcess
from .catalog import GB07_FAMILY_IDS
from .execution_plan import (
    GB07_EXECUTION_SPECS_BY_SELECTOR as GB07_EXECUTION_SPECS_BY_SELECTOR,
    INPROCESS_OVERLAYS,
    INPROCESS_PACKAGES,
    INPROCESS_RUN_PATTERN,
    INPROCESS_SLOTS,
    select_gb07_runs,
    validate_gb07_execution_map,
)
from .sidecar_support import (
    _apply_g01_03_non_content_churn as _apply_g01_03_non_content_churn,
    _extract_source_checks_from_pending as _extract_source_checks_from_pending,
    _init_git_workspace,
    _init_plain_workspace,
    _install_verify_gate_workflow_overlay as _install_verify_gate_workflow_overlay,
    _parse_workflow_advance_result as _parse_workflow_advance_result,
    _query_branch_head_state as _query_branch_head_state,
    _query_head_snapshot_state as _query_head_snapshot_state,
    _unwrap_closeout_grounding as _unwrap_closeout_grounding,
    _wait_for_external_edit_recapture as _wait_for_external_edit_recapture,
)
from .slots_authority import (
    _run_friction_breaker_slot,
    _run_gate_slot,
    _run_search_projection_slot,
)
from .slots_freshness import (
    _run_freshness_slot,
    _run_proof_layer_slot,
)


def evaluate_wording_invariance(slot_results: Sequence[Mapping[str, Any]]) -> list[dict[str, Any]]:
    """Verify D5 wording invariance across all 3 wordings for every slot that ran all 3."""
    by_selector: dict[str, list[Mapping[str, Any]]] = {}
    for row in slot_results:
        by_selector.setdefault(str(row["selector"]), []).append(row)

    invariance_rows: list[dict[str, Any]] = []
    for selector, rows in sorted(by_selector.items()):
        wordings_present = {str(r["wording"]) for r in rows}
        if not set(WORDING_VARIANTS).issubset(wordings_present):
            invariance_rows.append(
                {
                    "selector": selector,
                    "checked": False,
                    "invariant": True,
                    "wordings_present": sorted(wordings_present),
                    "reason": "subset_of_wordings_run",
                }
            )
            continue

        signatures: dict[str, tuple[Any, ...]] = {}
        for r in rows:
            wrr = r.get("worker_report_refusals")
            wrr_sig = (
                (bool(wrr.get("finally_accepted")), int(wrr.get("worker_report_refusals", 0)) > 0)
                if isinstance(wrr, Mapping)
                else None
            )
            signatures[str(r["wording"])] = (
                bool(r["passed"]),
                tuple(sorted(r.get("observed_codes") or ())),
                wrr_sig,
            )
        unique_sigs = set(signatures.values())
        invariance_rows.append(
            {
                "selector": selector,
                "checked": True,
                "invariant": len(unique_sigs) == 1,
                "wordings_present": sorted(wordings_present),
                "signatures": {k: list(v) for k, v in sorted(signatures.items())},
            }
        )
    return invariance_rows


def build_inprocess_overlay_map(product_root: str | pathlib.Path) -> dict[str, str]:
    """Return validated `{target_in_d1: source_in_harness}` map for GB07 test-only Go overlays."""
    prod = pathlib.Path(product_root).resolve()
    grounding_pkg_dir = pathlib.Path(__file__).resolve().parents[2]
    replacements: dict[str, str] = {}
    for target_rel, source_rel in INPROCESS_OVERLAYS:
        src = (grounding_pkg_dir / source_rel).resolve()
        if not src.is_file():
            raise FileNotFoundError(f"GB07 Go overlay source not found: {src}")
        target = prod / target_rel
        replacements[str(target)] = str(src)
    return validate_test_only_overlay(replacements)


def run_gb07_inprocess(
    *,
    product_root: str | pathlib.Path,
    out_dir: pathlib.Path,
    dry_run: bool = False,
    expected_commit: str = D1_EXPECTED_COMMIT,
    expected_tree: str = D1_EXPECTED_TREE,
) -> dict[str, Any]:
    """Execute the 6 GB07 in-process G04 slots through managed task admission."""
    validate_gb07_execution_map()
    out_dir.mkdir(parents=True, exist_ok=True)
    prod = pathlib.Path(product_root).resolve()
    replacements = build_inprocess_overlay_map(prod)

    overlay_path = write_test_overlay(
        out_dir / "gb07-overlay.json",
        replacements,
        product_root=prod,
    )
    plan = InProcessPlan(
        product_root=prod,
        packages=INPROCESS_PACKAGES,
        run_pattern=INPROCESS_RUN_PATTERN,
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
        if isinstance(ev, Mapping) and ev.get("Action") in ("pass", "fail") and ev.get("Test"):
            subtests[str(ev["Test"])] = str(ev["Action"])

    expected = {f"{slot}/{wording}" for slot in INPROCESS_SLOTS for wording in WORDING_VARIANTS}
    passed = {name.split("/", 1)[1] for name, action in subtests.items()
              if name.count("/") == 2 and action == "pass"}

    report = {
        "card": "GB07",
        "lane": "in_process",
        "dry_run": dry_run,
        "slots": list(INPROCESS_SLOTS),
        "slot_count": len(INPROCESS_SLOTS),
        "d5_subtest_count": len(INPROCESS_SLOTS) * len(WORDING_VARIANTS),
        "passed": res["returncode"] == 0 and (dry_run or passed == expected),
        "returncode": res["returncode"],
        "verified": res.get("verified"),
        "command": res.get("command"),
        "subtests": subtests,
        "stderr": res.get("stderr", ""),
    }
    (out_dir / "gb07-inprocess-summary.json").write_text(
        json.dumps(report, indent=2, sort_keys=True), encoding="utf-8"
    )
    return report


def run_gb07_full_sidecar(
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
    dry_run: bool = False,
) -> dict[str, Any]:
    counts = validate_gb07_execution_map()
    runs = select_gb07_runs(families=families, wordings=wordings, shard=shard, shards=shards)
    out_dir.mkdir(parents=True, exist_ok=True)

    if dry_run:
        div_path = out_dir / "gb07-sidecar-divergences.jsonl"
        div_path.write_text("", encoding="utf-8")
        summary = {
            "card": "GB07",
            "run_id": run_id,
            "dry_run": True,
            "platform": "dry_run",
            "trace_friction": trace_friction,
            "families": list(families) if families else list(GB07_FAMILY_IDS),
            "wordings": list(wordings) if wordings else list(WORDING_VARIANTS),
            "shard": shard,
            "shards": shards,
            "catalog_counts": counts,
            "base_slot_count": len({u.spec.selector for u in runs}),
            "run_count": len(runs),
            "passed_count": 0,
            "failed_count": 0,
            "divergence_count": 0,
            "wording_invariance_failures": 0,
            "passed": True,
            "planned_runs": [
                {
                    "slot_index": u.slot_index,
                    "selector": u.spec.selector,
                    "family_id": u.spec.family_id,
                    "wording": u.wording,
                    "mode": u.exec_spec.mode,
                    "is_worker_slot": u.exec_spec.is_worker_slot,
                }
                for u in runs
            ],
        }
        (out_dir / "gb07-sidecar-summary.json").write_text(
            json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
        )
        return summary

    artifacts_dir = out_dir / "artifacts"
    artifacts_dir.mkdir(parents=True, exist_ok=True)

    slot_results: list[dict[str, Any]] = []
    divergences_records: list[dict[str, Any]] = []
    manifest_dict: dict[str, Any] | None = None
    plat = "unknown"

    for run_unit in runs:
        run_tag = f"{run_unit.spec.selector}__{run_unit.wording}"
        case_dir = out_dir / "cases" / run_tag
        workspace = case_dir / "workspace"
        config_dir = case_dir / "config"
        if run_unit.spec.selector == "G03-07-open-artifact-gate-blocks":
            _init_plain_workspace(workspace)
        else:
            _init_git_workspace(
                workspace,
                with_verify_gate_workflow=(run_unit.exec_spec.mode == "freshness"),
            )

        sidecar = IsolatedSidecarProcess(
            engine_bin,
            product_root=product_root,
            config_dir=config_dir,
            workspace_dir=workspace,
            expected_sha256=expected_engine_sha256,
            trace_friction=trace_friction,
        )

        with sidecar as client:
            manifest = sidecar.build_run_manifest()
            manifest_dict = manifest.to_dict()
            plat = "macos" if sidecar.provenance.platform == "darwin" else "linux"
            pid = client.create_project(workspace)["id"]
            trace_log = sidecar.log_path if trace_friction else None

            try:
                if run_unit.exec_spec.mode == "freshness":
                    outcome = _run_freshness_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                elif run_unit.exec_spec.mode == "proof_layer":
                    outcome = _run_proof_layer_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest=manifest,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                elif run_unit.exec_spec.mode == "gate":
                    outcome = _run_gate_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest=manifest,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                elif run_unit.exec_spec.mode == "friction_breaker":
                    outcome = _run_friction_breaker_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest=manifest,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                else:
                    outcome = _run_search_projection_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest=manifest,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
            except Exception as exc:  # noqa: BLE001 - record runtime/D1 errors cleanly without aborting shard
                outcome = {
                    "session_id": "",
                    "child_session_id": None,
                    "passed": False,
                    "divergences": [f"runner_exception:{type(exc).__name__}:{exc}"],
                    "d10_before": None,
                    "d10_after": None,
                    "d10_delta": None,
                    "worker_report_refusals": None,
                    "observed_codes": [],
                }

        artifact_path = artifacts_dir / f"{run_tag}.json"
        artifact_path.write_text(json.dumps(outcome, indent=2, sort_keys=True), encoding="utf-8")

        row = {
            "slot_index": run_unit.slot_index,
            "selector": run_unit.spec.selector,
            "family_id": run_unit.spec.family_id,
            "wording": run_unit.wording,
            "mode": run_unit.exec_spec.mode,
            "is_worker_slot": run_unit.exec_spec.is_worker_slot,
            "passed": bool(outcome["passed"]),
            "divergences": list(outcome.get("divergences") or ()),
            "d10_before": outcome.get("d10_before"),
            "d10_after": outcome.get("d10_after"),
            "d10_delta": outcome.get("d10_delta"),
            # Decision 045: side-by-side worker_report_refusals, NEVER summed with friction_units
            "worker_report_refusals": outcome.get("worker_report_refusals"),
            "observed_codes": list(outcome.get("observed_codes") or ()),
            "artifact_path": str(artifact_path),
        }
        slot_results.append(row)
        if not row["passed"]:
            divergences_records.append(
                {
                    "kind": "slot_divergence",
                    "selector": row["selector"],
                    "family_id": row["family_id"],
                    "wording": row["wording"],
                    "divergences": row["divergences"],
                    "d10_delta": row["d10_delta"],
                    "worker_report_refusals": row["worker_report_refusals"],
                    "observed_codes": row["observed_codes"],
                }
            )

    invariance = evaluate_wording_invariance(slot_results)
    invariance_failures = [inv for inv in invariance if inv["checked"] and not inv["invariant"]]
    for inv in invariance_failures:
        divergences_records.append(
            {
                "kind": "d5_wording_invariance_divergence",
                "selector": inv["selector"],
                "signatures": inv["signatures"],
            }
        )

    div_path = out_dir / "gb07-sidecar-divergences.jsonl"
    with div_path.open("w", encoding="utf-8") as fh:
        for rec in divergences_records:
            fh.write(json.dumps(rec, sort_keys=True) + "\n")

    passed_count = sum(1 for r in slot_results if r["passed"])
    summary = {
        "card": "GB07",
        "run_id": run_id,
        "dry_run": False,
        "platform": plat,
        "trace_friction": trace_friction,
        "families": list(families) if families else list(GB07_FAMILY_IDS),
        "wordings": list(wordings) if wordings else list(WORDING_VARIANTS),
        "shard": shard,
        "shards": shards,
        "base_slot_count": len({r["selector"] for r in slot_results}),
        "run_count": len(slot_results),
        "passed_count": passed_count,
        "failed_count": len(slot_results) - passed_count,
        "divergence_count": len(divergences_records),
        "wording_invariance_failures": len(invariance_failures),
        "passed": passed_count == len(slot_results) and len(invariance_failures) == 0,
        "decision_045_note": "friction_units and worker_report_refusals are reported side by side and NEVER summed.",
        "run_manifest": manifest_dict,
        "wording_invariance": invariance,
        "slots": slot_results,
    }
    (out_dir / "gb07-sidecar-summary.json").write_text(
        json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
    )
    return summary


def build_arg_parser() -> argparse.ArgumentParser:
    ap = argparse.ArgumentParser(
        description="GB07 full execution runner (28 sidecar x 3 D5 wordings + 6 in-process x 3 D5 wordings = 102)"
    )
    ap.add_argument("--engine-bin", default="")
    ap.add_argument("--product-root", required=True)
    ap.add_argument("--expected-commit", default=D1_EXPECTED_COMMIT)
    ap.add_argument("--expected-tree", default=D1_EXPECTED_TREE)
    ap.add_argument("--expected-engine-sha256", default="")
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--run-id", default="20261127-3bb1464d-gb07-full")
    ap.add_argument("--families", default=",".join(GB07_FAMILY_IDS))
    ap.add_argument("--wordings", default=",".join(WORDING_VARIANTS))
    ap.add_argument("--shard", type=int, default=0)
    ap.add_argument("--shards", type=int, default=1)
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--inprocess-only", action="store_true")
    ap.add_argument("--sidecar-only", action="store_true")
    ap.add_argument("--no-trace-friction", action="store_true")
    return ap


def parse_and_validate_args(argv: list[str] | None = None) -> argparse.Namespace:
    ap = build_arg_parser()
    args = ap.parse_args(argv)
    if args.inprocess_only and args.sidecar_only:
        ap.error("--inprocess-only and --sidecar-only are mutually exclusive")
    if not args.inprocess_only and not args.dry_run and not args.engine_bin:
        ap.error("--engine-bin is required unless --inprocess-only or --dry-run is set")
    families = [f.strip() for f in args.families.split(",") if f.strip()]
    wordings = [w.strip() for w in args.wordings.split(",") if w.strip()]
    # Validate shard/shards/families/wordings up front
    try:
        select_gb07_runs(families=families, wordings=wordings, shard=args.shard, shards=args.shards)
    except ValueError as exc:
        ap.error(str(exc))
    args.parsed_families = families
    args.parsed_wordings = wordings
    return args


def main(argv: list[str] | None = None) -> int:
    args = parse_and_validate_args(argv)
    out_dir = pathlib.Path(args.out_dir)

    if args.inprocess_only:
        report = run_gb07_inprocess(
            product_root=args.product_root,
            out_dir=out_dir,
            dry_run=args.dry_run,
            expected_commit=args.expected_commit,
            expected_tree=args.expected_tree,
        )
        print(json.dumps(report, indent=2, sort_keys=True))
        return 0 if report["passed"] else 1

    summary = run_gb07_full_sidecar(
        engine_bin=args.engine_bin,
        product_root=args.product_root,
        expected_engine_sha256=args.expected_engine_sha256,
        out_dir=out_dir,
        run_id=args.run_id,
        families=args.parsed_families,
        wordings=args.parsed_wordings,
        shard=args.shard,
        shards=args.shards,
        trace_friction=not args.no_trace_friction,
        dry_run=args.dry_run,
    )

    inprocess_ok = True
    if not args.sidecar_only and "G04" in args.parsed_families and args.shard == 0:
        inproc = run_gb07_inprocess(
            product_root=args.product_root,
            out_dir=out_dir,
            dry_run=args.dry_run,
            expected_commit=args.expected_commit,
            expected_tree=args.expected_tree,
        )
        summary["inprocess"] = inproc
        inprocess_ok = bool(inproc["passed"])
        (out_dir / "gb07-sidecar-summary.json").write_text(
            json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
        )

    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if (summary["passed"] and inprocess_ok) else 1


if __name__ == "__main__":
    sys.exit(main())
