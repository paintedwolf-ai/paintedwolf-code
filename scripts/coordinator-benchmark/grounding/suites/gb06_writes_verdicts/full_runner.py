"""Full GB06 sidecar execution runner (Findings, verdicts, worker results: W01..W04).

Covers all 32 fixed sidecar slots x 3 D5 wordings = 96 sidecar runs matching `catalog.py`,
`ledger.md`, `issues/GB06.md`, Decision 031 (`W03-10-worker-undelivered-line-false-accept-contrast`),
and Decision 045 (report `friction_units` AND `worker_report_refusals` side by side, NEVER summed).

Outputs:
- `gb06-sidecar-summary.json`
- `gb06-sidecar-divergences.jsonl`
"""

from __future__ import annotations

import argparse
import json
import pathlib
import sys
from typing import Any, Mapping, Sequence
from grounding.slot_selectors import WORDING_VARIANTS
from grounding.sidecar_driver import IsolatedSidecarProcess
from .catalog import GB06_FAMILY_IDS
from .execution_plan import (
    GB06_EXECUTION_SPECS_BY_SELECTOR as GB06_EXECUTION_SPECS_BY_SELECTOR,
    select_gb06_runs,
    validate_gb06_execution_map,
)
from .sidecar_support import (
    _build_gb06_review_workflow_manifest as _build_gb06_review_workflow_manifest,
    _init_git_workspace,
)
from .slots_submissions import (
    _run_finding_slot,
    _run_verdict_slot,
)
from .slots_workers import (
    _dispatch_worker_and_get_child as _dispatch_worker_and_get_child,
    _run_surface_slot,
    _run_worker_slot,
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
                int(r.get("stored_findings_count") or 0) > 0,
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


def run_gb06_full_sidecar(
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
) -> dict[str, Any]:
    validate_gb06_execution_map()
    runs = select_gb06_runs(families=families, wordings=wordings, shard=shard, shards=shards)
    out_dir.mkdir(parents=True, exist_ok=True)
    artifacts_dir = out_dir / "artifacts"
    artifacts_dir.mkdir(parents=True, exist_ok=True)

    slot_results: list[dict[str, Any]] = []
    divergences_records: list[dict[str, Any]] = []
    manifest_dict: dict[str, Any] | None = None
    plat = "unknown"

    bundled_git_present = (
        (pathlib.Path(product_root) / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine" / "bin" / "git").is_file()
        or (pathlib.Path(product_root) / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine" / "cmd" / "git.exe").is_file()
    )

    for run_unit in runs:
        run_tag = f"{run_unit.spec.selector}__{run_unit.wording}"
        case_dir = out_dir / "cases" / run_tag
        workspace = case_dir / "workspace"
        config_dir = case_dir / "config"
        # Write-scoped workers trigger privategit seeded-index refresh when the
        # workspace contains a .git repo; skip git init when bundled gitengine
        # is not staged in product_root so overlay write-worker tests can run.
        init_git = bundled_git_present or run_unit.exec_spec.worker_scope_mode != "write"
        _init_git_workspace(workspace, init_git=init_git)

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
                if run_unit.exec_spec.mode == "finding":
                    outcome = _run_finding_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                elif run_unit.exec_spec.mode == "verdict":
                    outcome = _run_verdict_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                elif run_unit.exec_spec.mode == "worker":
                    outcome = _run_worker_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                else:
                    outcome = _run_surface_slot(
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
                    "stored_findings_count": 0,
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
            "stored_findings_count": int(outcome.get("stored_findings_count") or 0),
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

    div_path = out_dir / "gb06-sidecar-divergences.jsonl"
    with div_path.open("w", encoding="utf-8") as fh:
        for rec in divergences_records:
            fh.write(json.dumps(rec, sort_keys=True) + "\n")

    passed_count = sum(1 for r in slot_results if r["passed"])
    summary = {
        "card": "GB06",
        "run_id": run_id,
        "platform": plat,
        "trace_friction": trace_friction,
        "families": list(families) if families else list(GB06_FAMILY_IDS),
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
    (out_dir / "gb06-sidecar-summary.json").write_text(
        json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
    )
    return summary


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="GB06 full sidecar execution runner (W01..W04, D5 tripled)")
    ap.add_argument("--engine-bin", required=True)
    ap.add_argument("--product-root", required=True)
    ap.add_argument("--expected-engine-sha256", default="")
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--run-id", default="20261127-3bb1464d-gb06-full")
    ap.add_argument("--families", default=",".join(GB06_FAMILY_IDS))
    ap.add_argument("--wordings", default=",".join(WORDING_VARIANTS))
    ap.add_argument("--shard", type=int, default=0)
    ap.add_argument("--shards", type=int, default=1)
    ap.add_argument("--no-trace-friction", action="store_true")
    args = ap.parse_args(argv)

    families = [f.strip() for f in args.families.split(",") if f.strip()]
    wordings = [w.strip() for w in args.wordings.split(",") if w.strip()]

    summary = run_gb06_full_sidecar(
        engine_bin=args.engine_bin,
        product_root=args.product_root,
        expected_engine_sha256=args.expected_engine_sha256,
        out_dir=pathlib.Path(args.out_dir),
        run_id=args.run_id,
        families=families,
        wordings=wordings,
        shard=args.shard,
        shards=args.shards,
        trace_friction=not args.no_trace_friction,
    )
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if summary["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
