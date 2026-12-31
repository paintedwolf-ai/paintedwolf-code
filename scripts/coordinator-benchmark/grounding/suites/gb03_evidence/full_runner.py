"""Full GB03 (Evidence recording and scope: V01..V07) D1 sidecar execution runner.

Covers:
- All 49 fixed sidecar slots across V01 (14), V03 (8), V04 (10 incl.
  `V04-10-copied-second-file-tag`), V05 (5), V06 (10), and V07 (2)
- V02 generated sidecar lookalikes (100 instances per seed set by default,
  `--base-seed 20261127`, `--limit-v02 M`)

Design:
- Uses `IsolatedSidecarProcess` with Decision 012 `trace_friction=True` by
  default (`--no-trace-friction` optional for V02 bulk runs)
- Uses a fresh session per slot, recording D10 before/after friction snapshots
- Checks minting parity (`compare_records`), V02 zero promotion, V03
  supersession keeps old body, V06 cross-chat/cross-project isolation, and
  V07 restart handle-monotonicity & unreadable-ledger no-exemption
- Writes `gb03-sidecar-summary.json` and `gb03-sidecar-divergences.jsonl`
  without ever masking D1 bugs
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass
import json
import pathlib
import sys
from typing import Any, Callable
from grounding.sidecar_driver import IsolatedSidecarProcess
from grounding.sidecar_results import evaluate_run_result, split_unavailable
from grounding.suites.gb03_evidence.catalog import (
    GB03_FAMILY_IDS,
    GB03_FIXED_SLOTS,
    SLOTS_BY_SELECTOR,
    V02_GENERATED_SPEC,
)
from .sidecar_support import (
    _divergence,
    _RunnerContext,
    _cmd_turn as _cmd_turn,
    _decompress_zstd_fallback as _decompress_zstd_fallback,
    _normalize_product_records as _normalize_product_records,
)
from .slots_minting_history import (
    _run_v01_01,
    _run_v01_02,
    _run_v01_03,
    _run_v01_04,
    _run_v01_05,
    _run_v01_06,
    _run_v01_07,
    _run_v01_08,
    _run_v01_09,
    _run_v01_10,
    _run_v01_11,
    _run_v01_12,
    _run_v01_13,
    _run_v01_14,
    _run_v03_01,
    _run_v03_02,
    _run_v03_03,
    _run_v03_04,
    _run_v03_05,
    _run_v03_06,
    _run_v03_07,
    _run_v03_08,
)
from .slots_projection import (
    _run_v04_01,
    _run_v04_02,
    _run_v04_03,
    _run_v04_04,
    _run_v04_05,
    _run_v04_06,
    _run_v04_07,
    _run_v04_08,
    _run_v04_09,
    _run_v04_10,
    _run_v05_01,
    _run_v05_02,
    _run_v05_03,
    _run_v05_04,
    _run_v05_05,
)
from .slots_scope_recovery import (
    _run_v02_instance,
    _run_v06_01,
    _run_v06_02,
    _run_v06_03,
    _run_v06_04,
    _run_v06_05,
    _run_v06_06,
    _run_v06_07,
    _run_v06_08,
    _run_v06_09,
    _run_v06_10,
    _run_v07_01,
    _run_v07_02,
)


FIXED_SIDECAR_SELECTORS: tuple[str, ...] = tuple(
    s.selector for s in GB03_FIXED_SLOTS if s.lane == "sidecar"
)


@dataclass(frozen=True)
class GB03WorkItem:
    """One executable sidecar work item (either a fixed slot or a V02 instance)."""

    family_id: str
    selector: str
    v02_base_seed: str = ""
    v02_index: int | None = None


def parse_families_arg(raw: str) -> tuple[str, ...]:
    """Parse and validate `--families` comma-separated list."""
    if not raw:
        return GB03_FAMILY_IDS
    parts = [p.strip().upper() for p in raw.split(",") if p.strip()]
    if not parts:
        raise ValueError("Empty GB03 family list")
    unknown = [p for p in parts if p not in GB03_FAMILY_IDS]
    if unknown:
        raise ValueError(f"Unknown GB03 family IDs: {unknown}; valid={GB03_FAMILY_IDS}")
    dedup: list[str] = []
    for p in parts:
        if p not in dedup:
            dedup.append(p)
    return tuple(dedup)


def select_gb03_work_items(
    *,
    families: tuple[str, ...] = GB03_FAMILY_IDS,
    base_seed: str = "20261127",
    limit_v02: int = V02_GENERATED_SPEC.sidecar_per_platform_per_seed,
    shard: int = 0,
    shards: int = 1,
) -> tuple[GB03WorkItem, ...]:
    """Deterministically enumerate and shard GB03 sidecar work items."""
    if not families:
        raise ValueError("Empty GB03 family list")
    if shards < 1:
        raise ValueError(f"shards must be >= 1, got {shards}")
    if shard < 0 or shard >= shards:
        raise ValueError(f"shard must be in [0, {shards}), got {shard}")
    if limit_v02 < 0:
        raise ValueError(f"limit_v02 must be >= 0, got {limit_v02}")

    fam_set = set(families)
    items: list[GB03WorkItem] = []
    for slot in GB03_FIXED_SLOTS:
        if slot.lane == "sidecar" and slot.family_id in fam_set:
            items.append(GB03WorkItem(family_id=slot.family_id, selector=slot.selector))
    if "V02" in fam_set:
        for i in range(limit_v02):
            items.append(
                GB03WorkItem(
                    family_id="V02",
                    selector=f"V02-lookalike-{base_seed}-{i}",
                    v02_base_seed=base_seed,
                    v02_index=i,
                )
            )

    return tuple(item for idx, item in enumerate(items) if idx % shards == shard)


SIDECAR_SLOT_HANDLERS: dict[
    str, Callable[[_RunnerContext], tuple[dict[str, Any], dict[str, Any] | None]]
] = {
    # V01 (14)
    "V01-01-read-file-region": _run_v01_01,
    "V01-02-grep-find-list-stat-wc": _run_v01_02,
    "V01-03-edit-write-replace-restore": _run_v01_03,
    "V01-04-rewrite-delete-diff": _run_v01_04,
    "V01-05-append-only-ordinals": _run_v01_05,
    "V01-06-command-success-receipt": _run_v01_06,
    "V01-07-command-error-outcome-receipt": _run_v01_07,
    "V01-08-git-error-outcome-receipt": _run_v01_08,
    "V01-09-refused-invocation-no-file-proof": _run_v01_09,
    "V01-10-failed-mutation-no-file-proof": _run_v01_10,
    "V01-11-web-scan-survey-surface-kinds": _run_v01_11,
    "V01-12-f2-dialed-host-contact-only": _run_v01_12,
    "V01-13-f2-retrieved-host-contact-only": _run_v01_13,
    "V01-14-f2-audited-host-contact-inventory": _run_v01_14,
    # V03 (8)
    "V03-01-historical-handle-resolves-captured-body": _run_v03_01,
    "V03-02-unqualified-path-resolves-current-only": _run_v03_02,
    "V03-03-historical-handle-newer-excerpt-refused": _run_v03_03,
    "V03-04-current-handle-older-excerpt-refused": _run_v03_04,
    "V03-05-handle-contradictory-path-refused": _run_v03_05,
    "V03-06-command-receipt-survives-file-edit": _run_v03_06,
    "V03-07-git-and-merge-receipts-survive-file-edit": _run_v03_07,
    "V03-08-trust-survives-supersession": _run_v03_08,
    # V04 (10)
    "V04-01-command-handle-carried": _run_v04_01,
    "V04-02-f3-correctly-numbered-single-file": _run_v04_02,
    "V04-03-f3-unnumbered-source-delivery": _run_v04_03,
    "V04-04-multi-run-split-per-file-and-run": _run_v04_04,
    "V04-05-sixteen-delivery-tag-cap": _run_v04_05,
    "V04-06-opaque-command-no-read-authority": _run_v04_06,
    "V04-07-line-filter-pipeline-command-only": _run_v04_07,
    "V04-08-f3-mismatched-printed-numbers-no-excerpt": _run_v04_08,
    "V04-09-f3-mismatched-printed-numbers-with-excerpt": _run_v04_09,
    "V04-10-copied-second-file-tag": _run_v04_10,
    # V05 (5)
    "V05-01-compaction-preserves-evidence-by-digest": _run_v05_01,
    "V05-02-recall-by-handle-after-compaction": _run_v05_02,
    "V05-03-recalled-search-index-not-fresh-read": _run_v05_03,
    "V05-04-source-change-excluded-from-recall": _run_v05_04,
    "V05-05-d16-secret-canary-screened-before-commit": _run_v05_05,
    # V06 (10)
    "V06-01-coordinator-own-observations": _run_v06_01,
    "V06-02-coordinator-dispatched-worker-a-namespaced": _run_v06_02,
    "V06-03-coordinator-two-workers-leg-namespaced-union": _run_v06_03,
    "V06-04-worker-read-not-parent-first-hand": _run_v06_04,
    "V06-05-worker-cannot-cite-sibling-worker": _run_v06_05,
    "V06-06-worker-cannot-borrow-parent-evidence": _run_v06_06,
    "V06-07-second-chat-isolation": _run_v06_07,
    "V06-08-second-project-isolation": _run_v06_08,
    "V06-09-worker-round-boundary-cited-results": _run_v06_09,
    "V06-10-workspace-refresh-rejection-invalidation": _run_v06_10,
    # V07 (2 sidecar)
    "V07-01-sidecar-restart-after-commit-no-handle-reuse": _run_v07_01,
    "V07-02-sidecar-unreadable-ledger-no-exemption": _run_v07_02,
}


def _seed_workspace(workspace: pathlib.Path) -> None:
    (workspace / "internal").mkdir(parents=True, exist_ok=True)
    (workspace / "internal" / "a.go").write_text(
        "package app\n\nfunc Alpha() int {\n    return 42\n}\n", encoding="utf-8"
    )
    (workspace / "first.go").write_text(
        "package demo\n\nfunc First() int { return 1 }\n", encoding="utf-8"
    )
    (workspace / "second.go").write_text(
        "package demo\n\nfunc Second() int { return 2 }\n", encoding="utf-8"
    )
    (workspace / "third.go").write_text(
        "package demo\n\nfunc Third() int { return 3 }\n", encoding="utf-8"
    )


def run_gb03_full_sidecar(
    *,
    engine_bin: str,
    product_root: str,
    expected_engine_sha256: str = "",
    out_dir: pathlib.Path,
    run_id: str = "20261127-3bb1464d-gb03-sidecar",
    families: tuple[str, ...] = GB03_FAMILY_IDS,
    base_seed: str = "20261127",
    limit_v02: int = V02_GENERATED_SPEC.sidecar_per_platform_per_seed,
    shard: int = 0,
    shards: int = 1,
    trace_friction: bool = True,
    poll_timeout: float = 120.0,
) -> dict[str, Any]:
    out_dir.mkdir(parents=True, exist_ok=True)
    artifacts_dir = out_dir / "artifacts"
    artifacts_dir.mkdir(parents=True, exist_ok=True)
    workspace = out_dir / "workspace"
    config_dir = out_dir / "config"
    workspace.mkdir(parents=True, exist_ok=True)
    _seed_workspace(workspace)

    work_items = select_gb03_work_items(
        families=families,
        base_seed=base_seed,
        limit_v02=limit_v02,
        shard=shard,
        shards=shards,
    )

    sidecar = IsolatedSidecarProcess(
        engine_bin,
        product_root=product_root,
        config_dir=config_dir,
        workspace_dir=workspace,
        expected_sha256=expected_engine_sha256,
        trace_friction=trace_friction,
    )

    slots_report: list[dict[str, Any]] = []
    divergences: list[dict[str, Any]] = []

    with sidecar as client:
        manifest = sidecar.build_run_manifest()
        plat = "macos" if sidecar.provenance.platform == "darwin" else "linux"
        pid = client.create_project(workspace)["id"]
        trace_log = sidecar.log_path if trace_friction else None

        ctx = _RunnerContext(
            client=client,
            sidecar=sidecar,
            project_id=pid,
            workspace=workspace,
            out_dir=out_dir,
            artifacts_dir=artifacts_dir,
            manifest=manifest,
            trace_log=trace_log,
            poll_timeout=poll_timeout,
            engine_bin=engine_bin,
            product_root=product_root,
            expected_engine_sha256=expected_engine_sha256,
            trace_friction=trace_friction,
        )

        for item in work_items:
            try:
                if item.v02_index is not None:
                    rep, div = _run_v02_instance(
                        ctx, base_seed=item.v02_base_seed, instance_index=item.v02_index
                    )
                else:
                    handler = SIDECAR_SLOT_HANDLERS[item.selector]
                    rep, div = handler(ctx)
            except Exception as exc:  # pragma: no cover - runtime fault capture
                rep = {
                    "selector": item.selector,
                    "family_id": item.family_id,
                    "lane": "sidecar",
                    "passed": False,
                    "error": f"{type(exc).__name__}: {exc}",
                }
                div = _divergence(
                    selector=item.selector,
                    family_id=item.family_id,
                    kind="runner_exception",
                    detail=f"{type(exc).__name__}: {exc}",
                )
            slots_report.append(rep)
            if div is not None:
                divergences.append(div)

    per_family: dict[str, dict[str, int]] = {}
    not_observable, unavailable = split_unavailable(
        [rep for rep in slots_report if rep.get("status") == "unavailable"], SLOTS_BY_SELECTOR,
    )
    not_observable_slots = [str(rep["selector"]) for rep in not_observable]
    unavailable_slots = [str(rep["selector"]) for rep in unavailable]
    for rep in slots_report:
        fam = str(rep["family_id"])
        bucket = per_family.setdefault(fam, {"executed": 0, "passed": 0, "not_observable": 0, "unavailable": 0, "divergences": 0})
        bucket["executed"] += 1
        if rep.get("status") == "unavailable":
            bucket["not_observable" if rep["selector"] in not_observable_slots else "unavailable"] += 1
        elif rep.get("passed"):
            bucket["passed"] += 1
        else:
            bucket["divergences"] += 1

    divergences_path = out_dir / "gb03-sidecar-divergences.jsonl"
    with divergences_path.open("w", encoding="utf-8") as fh:
        for d in divergences:
            fh.write(json.dumps(d, sort_keys=True) + "\n")

    summary = {
        "card": "GB03",
        "lane": "sidecar",
        "run_id": run_id,
        "platform": plat,
        "families": list(families),
        "base_seed": base_seed,
        "limit_v02": limit_v02,
        "shard": shard,
        "shards": shards,
        "trace_friction": trace_friction,
        "run_manifest": manifest.to_dict(),
        "executed_slots": len(slots_report),
        "passed_slots": sum(1 for r in slots_report if r.get("passed")),
        "not_observable_count": len(not_observable_slots),
        "not_observable_slots": not_observable_slots,
        "unavailable_count": len(unavailable_slots),
        "unavailable_slots": unavailable_slots,
        "divergence_count": len(divergences),
        "per_family": per_family,
        "slots": slots_report,
        "divergences": divergences,
        "observed": len(slots_report) > len(not_observable_slots) + len(unavailable_slots),
    }
    summary["passed"], _ = _run_result(summary)
    (out_dir / "gb03-sidecar-summary.json").write_text(
        json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
    )
    return summary


def _run_result(summary: dict[str, Any]) -> tuple[bool, int]:
    return evaluate_run_result(
        slot_count=int(summary["executed_slots"]),
        passed_count=int(summary["passed_slots"]),
        divergence_count=int(summary["divergence_count"]),
        unavailable_count=int(summary["unavailable_count"]),
        not_observable_count=int(summary["not_observable_count"]),
    )


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="GB03 full D1 sidecar runner (V01..V07)")
    ap.add_argument("--engine-bin", required=True)
    ap.add_argument("--product-root", required=True)
    ap.add_argument("--expected-engine-sha256", default="")
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--run-id", default="20261127-3bb1464d-gb03-sidecar")
    ap.add_argument("--families", default=",".join(GB03_FAMILY_IDS))
    ap.add_argument("--base-seed", default="20261127")
    ap.add_argument("--limit-v02", type=int, default=V02_GENERATED_SPEC.sidecar_per_platform_per_seed)
    ap.add_argument("--shard", type=int, default=0)
    ap.add_argument("--shards", type=int, default=1)
    ap.add_argument("--no-trace-friction", action="store_true")
    ap.add_argument("--poll-timeout", type=float, default=120.0)
    args = ap.parse_args(argv)

    summary = run_gb03_full_sidecar(
        engine_bin=args.engine_bin,
        product_root=args.product_root,
        expected_engine_sha256=args.expected_engine_sha256,
        out_dir=pathlib.Path(args.out_dir),
        run_id=args.run_id,
        families=parse_families_arg(args.families),
        base_seed=args.base_seed,
        limit_v02=args.limit_v02,
        shard=args.shard,
        shards=args.shards,
        trace_friction=not args.no_trace_friction,
        poll_timeout=args.poll_timeout,
    )
    print(json.dumps({k: v for k, v in summary.items() if k != "slots"}, indent=2, sort_keys=True))
    _, exit_code = _run_result(summary)
    return exit_code


if __name__ == "__main__":
    sys.exit(main())
