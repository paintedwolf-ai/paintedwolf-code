"""Exercise the GB09 entry point using only the in-process Fireworks fixture."""
from __future__ import annotations

import argparse
from collections import Counter
import json
from pathlib import Path

from .fixtures import SCENARIOS
from .orchestration import run_chat
from .spend import SpendLedger
from .synthetic import FIXTURE_KEY, SyntheticFireworks, review_fixture


def reconcile_calls(report: dict, synthetic: SyntheticFireworks) -> dict:
    """Join counted host calls to uniquely distinguishable synthetic usage receipts."""
    calls = report["calls"]
    attributed = report["host_model_calls"]
    settled = [call for call in calls if call["charged"] is not None]
    held = len(calls) - len(settled)
    host_usage = Counter(
        (call["prompt_tokens"], call["completion_tokens"]) for call in attributed
        if call["status"] == "reported" and call["usage_source"] == "provider"
    )
    ledger_usage = Counter((call["input_tokens"], call["output_tokens"]) for call in settled)
    statuses = Counter(synthetic.status_codes)
    checks = {
        "one_reservation_per_send": len(calls) == len(synthetic.sent) == sum(statuses.values()),
        "one_proved_reservation_per_host_call": len(attributed) == len(settled) == statuses[200]
        and host_usage == ledger_usage,
        "one_held_reservation_per_unsuccessful_send": held == sum(
            count for status, count in statuses.items() if status != 200
        ),
    }
    return {
        "passed": all(checks.values()),
        "checks": checks,
        "host_calls_by_caller": Counter(call["caller"] for call in attributed),
        "reservations": len(calls),
        "settled_reservations": len(settled),
        "held_reservations": held,
        "synthetic_upstream_sends": len(synthetic.sent),
        "synthetic_upstream_statuses": statuses,
        "unmatched_host_usage": [(*usage, count) for usage, count in sorted((host_usage - ledger_usage).items())],
        "unmatched_ledger_usage": [(*usage, count) for usage, count in sorted((ledger_usage - host_usage).items())],
    }


def _validate_offline_scenario(
    selector: str,
    report: dict,
    reconciliation: dict,
    synthetic: SyntheticFireworks,
    *,
    trace_friction: bool = False,
) -> None:
    """Validate that a synthetic offline scenario completed every scripted step and worker."""
    if not report.get("calls") or not reconciliation.get("passed"):
        raise RuntimeError("The host, ledger and synthetic inference sends do not reconcile.")
    if synthetic.coordinator_steps or synthetic.worker_steps:
        raise RuntimeError(
            f"Unused scripted fixture steps remain for {selector}: "
            f"coordinator={len(synthetic.coordinator_steps)}, worker={len(synthetic.worker_steps)}"
        )
    if selector == "review-with-worker":
        root_sid = report.get("session_id")
        worker_sessions = [
            sess for sid, sess in (report.get("sessions") or {}).items()
            if sid != root_sid
        ]
        worker_accepted = any(
            bool((sess.get("worker_report") or {}).get("finally_accepted"))
            for sess in worker_sessions
        )
        if not worker_sessions or not worker_accepted:
            raise RuntimeError("The review-with-worker fixture did not record an accepted worker completion.")
    if any(turn["execution"]["submission_status"] != "complete" for turn in report.get("turns") or ()):
        raise RuntimeError("A synthetic scenario failed to reach a completed submission.")
    if trace_friction and not all(session["friction"]["complete"] for session in (report.get("sessions") or {}).values()):
        raise RuntimeError("The traced fixture has an unobserved friction counter.")
    if (report.get("spend") or {}).get("transport_faults"):
        raise RuntimeError("The fixture failed spend reconciliation.")
    if selector == "answer-after-compaction" and not (report.get("compaction") or {}).get("passed"):
        raise RuntimeError("The compaction fixture did not prove its transport projection.")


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
    all_receipts = {}

    for scenario in SCENARIOS:
        if args.scenario and scenario.selector not in args.scenario:
            continue
        if scenario.selector == "review-with-worker":
            synthetic = review_fixture()
        else:
            synthetic = SyntheticFireworks(
                tool=("inspect_source", {"operation": "read", "path": "shipping.go"})
                if scenario.selector == "answer-after-compaction" else None,
                retry_once=scenario.selector == "explain-four-files",
            )
        report = run_chat(
            scenario=scenario, engine_bin=args.engine_bin, product_root=args.product_root,
            expected_sha256=args.engine_sha256, expected_commit=args.product_commit,
            output=args.out_dir / scenario.selector, ledger=ledger, key=FIXTURE_KEY, upstream=synthetic,
            fixture_context_length=32000 if scenario.selector == "answer-after-compaction" else None,
            trace_friction=args.trace_friction,
        )
        reconciliation = reconcile_calls(report, synthetic)
        all_receipts[scenario.selector] = reconciliation
        path = args.out_dir / scenario.selector / "admission-reconciliation.json"
        path.write_text(json.dumps(reconciliation, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        _validate_offline_scenario(
            scenario.selector, report, reconciliation, synthetic, trace_friction=args.trace_friction,
        )
    (args.out_dir / "campaign-summary.json").write_text(
        json.dumps({"lane": "synthetic_offline", "scenarios": all_receipts, "spend": ledger.summary()},
                   indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
