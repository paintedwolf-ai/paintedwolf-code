"""Exercise the GB09 entry point using only the in-process Fireworks fixture."""
from __future__ import annotations

import argparse
from pathlib import Path

from .fixtures import SCENARIOS
from .orchestration import run_chat
from .spend import SpendLedger
from .synthetic import FIXTURE_KEY, SyntheticFireworks, review_fixture


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--engine-bin", required=True, type=Path)
    parser.add_argument("--product-root", required=True, type=Path)
    parser.add_argument("--product-commit", required=True)
    parser.add_argument("--engine-sha256", required=True)
    parser.add_argument("--out-dir", required=True, type=Path)
    parser.add_argument("--trace-friction", action="store_true")
    parser.add_argument("--scenario", action="append", choices=tuple(item.selector for item in SCENARIOS))
    args = parser.parse_args()
    args.out_dir.mkdir(mode=0o700)
    ledger = SpendLedger(args.out_dir / "spend.db")

    for scenario in SCENARIOS:
        if args.scenario and scenario.selector not in args.scenario:
            continue
        if scenario.selector == "review-with-worker":
            synthetic = review_fixture()
        else:
            synthetic = SyntheticFireworks(
                tool=("inspect_source", {"operation": "read", "path": "shipping.go"})
                if scenario.selector == "answer-after-compaction" else None,
            )
        report = run_chat(
            scenario=scenario, engine_bin=args.engine_bin, product_root=args.product_root,
            expected_sha256=args.engine_sha256, expected_commit=args.product_commit,
            output=args.out_dir / scenario.selector, ledger=ledger, key=FIXTURE_KEY, upstream=synthetic,
            fixture_context_length=32000 if scenario.selector == "answer-after-compaction" else None,
            trace_friction=args.trace_friction,
        )
        if not report["calls"] or len(report["calls"]) != len(synthetic.sent):
            raise RuntimeError("The fixture did not observe one reservation per inference send.")
        if any(turn["execution"]["submission_status"] != "complete" for turn in report["turns"]):
            raise RuntimeError("A synthetic scenario failed to reach a completed submission.")
        if args.trace_friction and not all(session["friction"]["complete"] for session in report["sessions"].values()):
            raise RuntimeError("The traced fixture has an unobserved friction counter.")
        if report["spend"]["transport_faults"]:
            raise RuntimeError("The fixture failed spend reconciliation.")
        if scenario.selector == "answer-after-compaction" and not report["compaction"]["passed"]:
            raise RuntimeError("The compaction fixture did not prove its transport projection.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
