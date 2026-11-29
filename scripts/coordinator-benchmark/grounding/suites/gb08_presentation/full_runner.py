"""Full GB08 headless sidecar execution runner and native Den scenario planner.

Covers:
- All 17 headless/sidecar GB08 slots in `catalog.py` (families P01..P04):
  - P01: Presentation wire payload (`cited_evidence`, `openable`, `evidence_optional`,
         `host_assembled`, refused partial state, withheld mid-turn note absence)
  - P02: Markdown & copy-text presentation rendering (pathless handle stripping,
         control directive removal / code-span preservation, link rewriting without new
         Markdown structure, raw HTML & broken link neutralization)
  - P03: Serialized refusal feedback readback audit (unknown handle, uncovered range,
         excerpt mismatch, wrong path)
  - P04: Opt-in dev diagnostic parity & contradiction detection
- Clean separation of the 5 native Den desktop UI slots (family DEN, released on both
  hosts by Decision 050: staged D1 `Painted Wolf Code.app` on macOS and Xvfb on Linux),
  exposed via `--list-native-slots` and included as `native_plan` in output manifests.

Outputs:
- `gb08-sidecar-summary.json`
- `gb08-sidecar-divergences.jsonl`
- `gb08-native-plan.json`
"""

from __future__ import annotations

import argparse
import json
import pathlib
import subprocess
import sys
from typing import Any, Sequence
from grounding.sidecar_driver import IsolatedSidecarProcess
from .catalog import GB08_FAMILY_IDS, GB08_HEADLESS_FAMILY_IDS, NATIVE_GB08_SLOTS
from .execution_plan import (
    DEN_SCENARIOS_BY_SELECTOR,
    GB08RunUnit as GB08RunUnit,
    GB08_HEADLESS_EXECUTION_SPECS as GB08_HEADLESS_EXECUTION_SPECS,
    GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR as GB08_HEADLESS_EXECUTION_SPECS_BY_SELECTOR,
    select_gb08_runs,
    validate_gb08_execution_map,
)
from .headless_slots import (
    _run_diagnostic_slot,
    _run_feedback_slot,
    _run_markdown_slot,
    _run_wire_slot,
)


def build_native_den_plan(
    *,
    families: Sequence[str] | None = None,
    run_id: str = "",
    product_root: str = "",
) -> dict[str, Any]:
    """Build the Decision 050 native Den scenario manifest for macOS and Linux desktop runs."""
    validate_gb08_execution_map()
    selected_families = tuple(families) if families else GB08_FAMILY_IDS
    unknown_fams = [f for f in selected_families if f not in GB08_FAMILY_IDS]
    if unknown_fams:
        raise ValueError(f"Unknown GB08 families: {unknown_fams}")

    include_den = "DEN" in selected_families or families is None
    scenarios = []
    if include_den:
        for idx, spec in enumerate(NATIVE_GB08_SLOTS):
            sc = DEN_SCENARIOS_BY_SELECTOR[spec.selector]
            scenarios.append(
                {
                    "slot_index": idx,
                    "selector": sc.selector,
                    "family_id": spec.family_id,
                    "lane": spec.lane,
                    "state": sc.state,
                    "expect_navigable_link": sc.expect_navigable_link,
                    "expect_evidence_badge": sc.expect_evidence_badge,
                    "expect_host_added_label": sc.expect_host_added_label,
                    "expect_visible_in_feed": sc.expect_visible_in_feed,
                    "assertion": sc.assertion,
                    "contract_refs": list(spec.contract_refs),
                }
            )

    return {
        "card": "GB08",
        "lane": "native_den",
        "decision_ref": "Decision 050 (native Den scenarios released on macOS and Linux)",
        "run_id": run_id,
        "product_root": product_root,
        "native_slot_count": len(scenarios),
        "hosts": {
            "macos": {
                "app": "Campaign-owned Painted Wolf Code.app at the selected product commit",
                "driver": "Scripted Accessibility keyboard probe + API readback + screenshot",
                "seat_rule": "Claim serial macOS native seat in STATUS.md before launch and release promptly.",
            },
            "linux": {
                "app": "Den desktop at the selected product commit, under Xvfb",
                "driver": "Desktop-target Playwright specs in Docker (docker-01..docker-03) or Pop!_OS",
                "seat_rule": "Run under Xvfb; a browser page never satisfies a native Den slot (D15).",
            },
        },
        "scenarios": scenarios,
        "additional_checks": ["GB08-DEN-empty-destination"] if include_den else [],
    }


def _init_git_workspace(workspace: pathlib.Path) -> None:
    workspace.mkdir(parents=True, exist_ok=True)
    (workspace / "app.go").write_text(
        'package app\n\nfunc Main() string { return "ready" }\n',
        encoding="utf-8",
    )
    (workspace / "subdir").mkdir(exist_ok=True)
    (workspace / "subdir" / "note.txt").write_text("hello from subdir\n", encoding="utf-8")
    for cmd in (
        ["git", "init", "-q"],
        ["git", "add", "."],
        [
            "git",
            "-c",
            "user.name=Grounding Fixture",
            "-c",
            "user.email=fixture@example.invalid",
            "commit",
            "-qm",
            "gb08 fixture",
        ],
    ):
        subprocess.run(cmd, cwd=workspace, check=True)


def run_gb08_full_sidecar(
    *,
    engine_bin: str = "",
    product_root: str = "",
    expected_engine_sha256: str = "",
    out_dir: pathlib.Path | None = None,
    run_id: str = "20261127-3bb1464d-gb08-full",
    families: Sequence[str] | None = None,
    shard: int = 0,
    shards: int = 1,
    trace_friction: bool = True,
    dry_run: bool = False,
) -> dict[str, Any]:
    counts = validate_gb08_execution_map()
    runs = select_gb08_runs(families=families, shard=shard, shards=shards)
    native_plan = build_native_den_plan(families=families, run_id=run_id, product_root=product_root)

    if dry_run:
        summary = {
            "card": "GB08",
            "run_id": run_id,
            "dry_run": True,
            "trace_friction": trace_friction,
            "families": list(families) if families else list(GB08_HEADLESS_FAMILY_IDS),
            "shard": shard,
            "shards": shards,
            "catalog_counts": counts,
            "headless_slot_count": len(runs),
            "native_slot_count": native_plan["native_slot_count"],
            "passed": True,
            "planned_headless_slots": [
                {
                    "slot_index": u.slot_index,
                    "selector": u.spec.selector,
                    "family_id": u.spec.family_id,
                    "lane": u.spec.lane,
                    "mode": u.exec_spec.mode,
                    "title": u.spec.title,
                }
                for u in runs
            ],
            "native_plan": native_plan,
        }
        if out_dir is not None:
            out_dir.mkdir(parents=True, exist_ok=True)
            (out_dir / "gb08-sidecar-summary.json").write_text(
                json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
            )
            (out_dir / "gb08-native-plan.json").write_text(
                json.dumps(native_plan, indent=2, sort_keys=True), encoding="utf-8"
            )
        return summary

    if not engine_bin or not product_root or out_dir is None:
        raise ValueError("--engine-bin, --product-root, and --out-dir are required unless --dry-run or --list-native-slots is set")

    out_dir.mkdir(parents=True, exist_ok=True)
    artifacts_dir = out_dir / "artifacts"
    artifacts_dir.mkdir(parents=True, exist_ok=True)

    slot_results: list[dict[str, Any]] = []
    divergences_records: list[dict[str, Any]] = []
    manifest_dict: dict[str, Any] | None = None
    plat = "unknown"

    for run_unit in runs:
        run_tag = run_unit.spec.selector
        case_dir = out_dir / "cases" / run_tag
        workspace = case_dir / "workspace"
        config_dir = case_dir / "config"
        _init_git_workspace(workspace)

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
                if run_unit.exec_spec.mode == "wire":
                    outcome = _run_wire_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest=manifest,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                elif run_unit.exec_spec.mode == "markdown":
                    outcome = _run_markdown_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest=manifest,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                elif run_unit.exec_spec.mode == "feedback":
                    outcome = _run_feedback_slot(
                        client,
                        project_id=pid,
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest=manifest,
                        unit=run_unit,
                        trace_log=trace_log,
                    )
                else:
                    outcome = _run_diagnostic_slot(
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
                    "passed": False,
                    "divergences": [f"runner_exception:{type(exc).__name__}:{exc}"],
                    "d10_before": None,
                    "d10_after": None,
                    "d10_delta": None,
                }

        artifact_path = artifacts_dir / f"{run_tag}.json"
        artifact_path.write_text(json.dumps(outcome, indent=2, sort_keys=True), encoding="utf-8")

        row = {
            "slot_index": run_unit.slot_index,
            "selector": run_unit.spec.selector,
            "family_id": run_unit.spec.family_id,
            "lane": run_unit.spec.lane,
            "mode": run_unit.exec_spec.mode,
            "passed": bool(outcome["passed"]),
            "divergences": list(outcome.get("divergences") or ()),
            "d10_before": outcome.get("d10_before"),
            "d10_after": outcome.get("d10_after"),
            "d10_delta": outcome.get("d10_delta"),
            "grounding": outcome.get("grounding"),
            "feedback_audit": outcome.get("feedback_audit"),
            "diagnostic": outcome.get("diagnostic"),
            "artifact_path": str(artifact_path),
        }
        slot_results.append(row)
        if not row["passed"]:
            divergences_records.append(
                {
                    "kind": "slot_divergence",
                    "selector": row["selector"],
                    "family_id": row["family_id"],
                    "mode": row["mode"],
                    "divergences": row["divergences"],
                    "d10_delta": row["d10_delta"],
                }
            )

    div_path = out_dir / "gb08-sidecar-divergences.jsonl"
    with div_path.open("w", encoding="utf-8") as fh:
        for rec in divergences_records:
            fh.write(json.dumps(rec, sort_keys=True) + "\n")

    native_plan_path = out_dir / "gb08-native-plan.json"
    native_plan_path.write_text(json.dumps(native_plan, indent=2, sort_keys=True), encoding="utf-8")

    passed_count = sum(1 for r in slot_results if r["passed"])
    summary = {
        "card": "GB08",
        "run_id": run_id,
        "dry_run": False,
        "platform": plat,
        "trace_friction": trace_friction,
        "families": list(families) if families else list(GB08_HEADLESS_FAMILY_IDS),
        "shard": shard,
        "shards": shards,
        "catalog_counts": counts,
        "headless_slot_count": len(slot_results),
        "native_slot_count": native_plan["native_slot_count"],
        "passed_count": passed_count,
        "failed_count": len(slot_results) - passed_count,
        "divergence_count": len(divergences_records),
        "passed": passed_count == len(slot_results),
        "run_manifest": manifest_dict,
        "native_plan_path": str(native_plan_path),
        "native_plan": native_plan,
        "slots": slot_results,
    }
    (out_dir / "gb08-sidecar-summary.json").write_text(
        json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
    )
    return summary


def build_arg_parser() -> argparse.ArgumentParser:
    ap = argparse.ArgumentParser(
        description="GB08 full headless sidecar execution runner and native Den scenario planner"
    )
    ap.add_argument("--engine-bin", default="")
    ap.add_argument("--product-root", default="")
    ap.add_argument("--expected-engine-sha256", default="")
    ap.add_argument("--out-dir", default="")
    ap.add_argument("--run-id", default="20261127-3bb1464d-gb08-full")
    ap.add_argument("--families", default=",".join(GB08_HEADLESS_FAMILY_IDS))
    ap.add_argument("--shard", type=int, default=0)
    ap.add_argument("--shards", type=int, default=1)
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--list-native-slots", action="store_true")
    ap.add_argument("--no-trace-friction", action="store_true")
    return ap


def main(argv: list[str] | None = None) -> int:
    ap = build_arg_parser()
    args = ap.parse_args(argv)

    families = [f.strip() for f in args.families.split(",") if f.strip()]
    out_dir = pathlib.Path(args.out_dir) if args.out_dir else None

    if args.list_native_slots:
        plan = build_native_den_plan(
            families=None,
            run_id=args.run_id,
            product_root=args.product_root,
        )
        if out_dir is not None:
            out_dir.mkdir(parents=True, exist_ok=True)
            (out_dir / "gb08-native-plan.json").write_text(
                json.dumps(plan, indent=2, sort_keys=True), encoding="utf-8"
            )
        print(json.dumps(plan, indent=2, sort_keys=True))
        return 0

    if not args.dry_run:
        missing = [
            flag
            for flag, val in (
                ("--engine-bin", args.engine_bin),
                ("--product-root", args.product_root),
                ("--out-dir", args.out_dir),
            )
            if not val
        ]
        if missing:
            ap.error(f"the following arguments are required for live execution: {', '.join(missing)}")

    summary = run_gb08_full_sidecar(
        engine_bin=args.engine_bin,
        product_root=args.product_root,
        expected_engine_sha256=args.expected_engine_sha256,
        out_dir=out_dir,
        run_id=args.run_id,
        families=families,
        shard=args.shard,
        shards=args.shards,
        trace_friction=not args.no_trace_friction,
        dry_run=args.dry_run,
    )
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if summary["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
