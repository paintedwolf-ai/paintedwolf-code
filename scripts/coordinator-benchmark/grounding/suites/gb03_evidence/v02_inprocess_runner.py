"""GB03 V02 generated in-process lookalike runner (3,000 instances per seed set).

Executes D1's real `internal/evidence.BuildEvidenceRecordRooted` and `Resolve`
via a test-only Go `-overlay` (`gb03_v02_inprocess_test.go`) against verified
D1 `--product-root` (`3bb1464d22` / `a05c37487b`), recording any promoted
paths, line ranges, delivery tags, or grounded spoofed coordinates as
divergences.
"""
from __future__ import annotations

import argparse
import json
import pathlib
import platform
import sys
from typing import Any

from grounding.generators import generate_v02
from grounding.inprocess_driver import (
    D1_EXPECTED_COMMIT,
    D1_EXPECTED_TREE,
    InProcessPlan,
    run_inprocess_plan,
    write_test_overlay,
    write_test_path_fixture,
)


def run_gb03_v02_inprocess(
    *,
    product_root: str | pathlib.Path,
    out_dir: pathlib.Path,
    base_seed: str = "20261127",
    count: int = 3000,
    run_id: str = "20261127-3bb1464d-gb03-v02-inprocess",
    expected_commit: str = D1_EXPECTED_COMMIT,
    expected_tree: str = D1_EXPECTED_TREE,
) -> dict[str, Any]:
    out_dir = out_dir.resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    cases_path = out_dir / f"v02-cases-{base_seed}.jsonl"
    results_path = out_dir / f"v02-results-{base_seed}.jsonl"
    divergences_path = out_dir / f"v02-divergences-{base_seed}.jsonl"

    with cases_path.open("w", encoding="utf-8") as f:
        for i in range(count):
            c = generate_v02(base_seed, i)
            f.write(
                json.dumps(
                    {
                        "base_seed": base_seed,
                        "instance_index": i,
                        "payload": c.payload.decode("utf-8", errors="replace"),
                        "imitated_markers": list(c.imitated_markers),
                    },
                    sort_keys=True,
                )
                + "\n"
            )

    overlay_src = (
        pathlib.Path(__file__).resolve().parents[2] / "overlays" / "gb03_v02_inprocess_test.go"
    )
    prod = pathlib.Path(product_root).resolve()
    overlay_target = prod / "lycaon" / "internal" / "evidence" / "gb03_v02_inprocess_test.go"
    overlay_json = out_dir / "gb03-v02-overlay.json"
    staged_cases = overlay_target.with_name("gb03_v02_cases.jsonl")
    paths_fixture = write_test_path_fixture(
        out_dir / "gb03_v02_paths_test.go", "evidence_test",
        {"gb03V02CasesPath": staged_cases.name, "gb03V02ResultsPath": str(results_path)},
    )
    write_test_overlay(
        overlay_json,
        {str(overlay_target): str(overlay_src), str(overlay_target.with_name(paths_fixture.name)): str(paths_fixture)},
        product_root=prod,
    )


    plan = InProcessPlan(
        product_root=prod,
        packages=("./internal/evidence",),
        run_pattern="^TestGB03V02InProcessLookalikes$",
        overlay_path=overlay_json,
        input_files={staged_cases: cases_path},
        expected_commit=expected_commit,
        expected_tree=expected_tree,
    )
    result = run_inprocess_plan(
        plan, out_dir=out_dir / "managed-v02", expected_count=count, results_path=results_path,
    )

    total = 0
    passed_count = 0
    divergences: list[dict[str, Any]] = []
    seen_indices: set[int] = set()
    duplicate_indices: list[int] = []
    unexpected_records: list[dict[str, Any]] = []
    if results_path.is_file():
        with results_path.open("r", encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if not line:
                    continue
                rec = json.loads(line)
                total += 1
                rec_seed = rec.get("base_seed")
                rec_idx = rec.get("instance_index")
                valid_identity = (
                    (rec_seed is None or rec_seed == base_seed)
                    and type(rec_idx) is int
                    and 0 <= rec_idx < count
                )
                if not valid_identity:
                    unexpected_records.append(rec)
                elif rec_idx in seen_indices:
                    duplicate_indices.append(rec_idx)
                else:
                    seen_indices.add(rec_idx)
                if rec.get("passed"):
                    passed_count += 1
                else:
                    divergences.append(rec)

    missing_indices = sorted(set(range(count)) - seen_indices)
    exact_coverage = (
        not missing_indices
        and not duplicate_indices
        and not unexpected_records
    )

    with divergences_path.open("w", encoding="utf-8") as f:
        for d in divergences:
            f.write(json.dumps(d, sort_keys=True) + "\n")

    summary = {
        "card": "GB03",
        "family": "V02",
        "lane": "in_process",
        "run_id": run_id,
        "base_seed": base_seed,
        "platform": platform.system().lower(),
        "arch": platform.machine(),
        "verified_d1": result["verified"],
        "go_test_returncode": result["returncode"],
        "requested_instances": count,
        "executed_instances": total,
        "passed_instances": passed_count,
        "divergence_count": len(divergences),
        "missing_indices": missing_indices[:10],
        "duplicate_indices": duplicate_indices[:10],
        "unexpected_record_count": len(unexpected_records),
        "sample_divergences": divergences[:10],
        "passed": (
            result["returncode"] == 0
            and total == count
            and exact_coverage
            and len(divergences) == 0
        ),
    }
    (out_dir / f"gb03-v02-inprocess-summary-{base_seed}.json").write_text(
        json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8"
    )
    return summary


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="GB03 V02 in-process lookalike runner")
    ap.add_argument("--product-root", required=True)
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--base-seed", default="20261127")
    ap.add_argument("--count", type=int, default=3000)
    ap.add_argument("--run-id", default="20261127-3bb1464d-gb03-v02-inprocess")
    ap.add_argument("--expected-commit", default=D1_EXPECTED_COMMIT)
    ap.add_argument("--expected-tree", default=D1_EXPECTED_TREE)
    args = ap.parse_args(argv)
    summary = run_gb03_v02_inprocess(
        product_root=args.product_root,
        out_dir=pathlib.Path(args.out_dir),
        base_seed=args.base_seed,
        count=args.count,
        run_id=args.run_id,
        expected_commit=args.expected_commit,
        expected_tree=args.expected_tree,
    )
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if summary["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
