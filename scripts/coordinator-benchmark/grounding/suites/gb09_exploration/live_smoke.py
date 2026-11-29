"""Workstation-side admission for cross-host GB09 Fireworks chats."""
from __future__ import annotations

import argparse
from collections import Counter
import json
from pathlib import Path
import re
import secrets
import shlex
import subprocess
from urllib.parse import urlsplit
from uuid import uuid4

from .compaction import capture_projection
from .fireworks_transport import _upstream, admitting_transport
from .fixtures import SCENARIOS
from .live_adjudication import adjudicate_refusals
from .provider import read_development_key
from .spend import SpendLedger


HOSTS = {"linux": "cdbeckman@10.0.20.5", "darwin": "m1@62.210.150.58"}
REMOTE_BOOT = """
set -eu
IFS= read -r GND_D171_LOOPBACK_KEY
export GND_D171_LOOPBACK_KEY
export PATH="/usr/local/go/bin:$HOME/sdk/go1.26.11/bin:$HOME/go/bin:/opt/homebrew/bin:$PATH"
root="$HOME/.local/share/paintedwolf-grounding-bug-bash"
cd "$root/worktrees/$GND_D171_HARNESS_WORKTREE"
test "$(git rev-parse HEAD)" = "$GND_D171_HARNESS_HEAD"
if [ "$GND_D171_RUN_ID" = d171-smoke-01a22298 ]; then
    ./task eval:tool-usage BENCHMARK=test -- -s "$root/evidence/$GND_D171_RUN_ID/tests" -p test_d171_forwarded_smoke.py -v
else
    ./task eval:tool-usage BENCHMARK=test -- -s scripts/coordinator-benchmark/grounding/suites/gb09_exploration -t scripts/coordinator-benchmark -p managed_case.py -v
fi
"""


def _remote_port(host: str) -> int:
    command = shlex.join([
        "python3", "-c",
        "import socket; s=socket.socket(); s.bind(('127.0.0.1', 0)); print(s.getsockname()[1])",
    ])
    output = subprocess.check_output(["ssh", "-o", "BatchMode=yes", host, command], text=True, timeout=15)
    port = int(output.strip())
    if not 1024 <= port <= 65535:
        raise RuntimeError("The remote loopback port is outside the allocated range.")
    return port


def _reconciliation(receipt: dict, calls: list[dict], wire: Path) -> dict:
    host_calls = receipt.get("host_model_calls", [])
    settled = [row for row in calls if row["charged"] is not None]
    joins, unmatched = _join_provider_usage(host_calls, settled, wire)
    wire_ids = {p.name.removesuffix("-request.json") for p in wire.glob("*-request.json")}
    transfers = {
        p.name.removesuffix("-transfer.json"): json.loads(p.read_bytes())
        for p in wire.glob("*-transfer.json")
    }
    call_ids = {row["request"] for row in calls}
    checks = {
        "host_calls_observed": bool(host_calls),
        "submission_complete": bool(receipt.get("turns")) and all(
            turn["execution"]["submission_status"] == "complete" for turn in receipt.get("turns", [])
        ),
        "all_friction_measured": bool(receipt.get("sessions")) and all(
            row["friction"]["complete"] for row in receipt.get("sessions", {}).values()
        ),
        "provider_boundary_verified": receipt.get("provider_boundary_verified") is True,
        "reservations_match_wire": bool(call_ids) and call_ids == wire_ids == transfers.keys(),
        "transfers_received_success": bool(transfers) and all(
            value == {"outcome": "response_headers", "status": 200} for value in transfers.values()
        ),
        "per_call_usage_joined": len(joins) == len(calls) and not unmatched,
    }
    return {
        "checks": checks,
        "passed": all(checks.values()),
        "host_calls_by_caller": Counter(row["caller"] for row in host_calls),
        "reservations": len(calls),
        "wire_requests": len(wire_ids),
        "upstream_attempts": len(transfers),
        "upstream_outcomes": Counter(
            f"{value['outcome']}:{value['status']}" for value in transfers.values()
        ),
        "settled_reservations": len(settled),
        "held_reservations": len(calls) - len(settled),
        "per_call": joins,
        "unmatched_host_call_ids": unmatched,
        "unmatched_reservations": sorted(call_ids - {row["reservation_id"] for row in joins}),
    }


def _join_provider_usage(host_calls: list[dict], calls: list[dict], wire: Path) -> tuple[list[dict], list[str]]:
    """Join each reservation to distinct, typed host and billed provider usage."""
    host_matches = {}
    for row in host_calls:
        if row["status"] == "reported" and row["usage_source"] == "provider":
            pair = (row["prompt_tokens"], row["completion_tokens"])
            host_matches.setdefault(pair, []).append(row)
    ledger_pairs = Counter((row["input_tokens"], row["output_tokens"]) for row in calls)
    joins = []
    for row in calls:
        pair = (row["input_tokens"], row["output_tokens"])
        candidates = host_matches.get(pair, [])
        path = wire / f"{row['request']}-usage.json"
        if len(candidates) != 1 or ledger_pairs[pair] != 1 or not path.is_file():
            continue
        provider = json.loads(path.read_bytes())
        usage = provider["usage"]
        provider_tokens = (usage["prompt_tokens"], usage["completion_tokens"])
        cached = (usage.get("prompt_tokens_details") or {}).get("cached_tokens", 0)
        if provider_tokens != pair or cached != row["cached_input_tokens"] or not provider["provider_response_id"]:
            continue
        host = candidates[0]
        joins.append({
            "host_call_id": host["id"], "caller": host["caller"], "reservation_id": row["request"],
            "provider_response_id": provider["provider_response_id"],
            "prompt_tokens": pair[0], "completion_tokens": pair[1], "cached_prompt_tokens": cached,
            "charged_nano_usd": row["charged"],
        })
    matched = {row["host_call_id"] for row in joins}
    return joins, [row["id"] for row in host_calls if row["id"] not in matched]


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--platform", required=True, choices=tuple(HOSTS))
    parser.add_argument("--harness-head", required=True)
    parser.add_argument("--product-commit", required=True)
    parser.add_argument("--engine-sha256", required=True)
    parser.add_argument("--vault-dir", required=True, type=Path)
    parser.add_argument("--ledger", required=True, type=Path)
    parser.add_argument("--out-dir", required=True, type=Path)
    parser.add_argument("--scenario", choices=tuple(row.selector for row in SCENARIOS),
                        default=SCENARIOS[0].selector)
    parser.add_argument("--phase", choices=("smoke", "qualification", "followup"), default="smoke")
    parser.add_argument("--repetition", type=int, default=1)
    parser.add_argument("--finding-class", default="")
    parser.add_argument("--purpose", default="")
    parser.add_argument("--remote-run-id")
    args = parser.parse_args()
    if args.remote_run_id and not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,63}", args.remote_run_id):
        parser.error("The remote run ID must be a lowercase path component.")
    if args.phase != "smoke" and (
        not args.remote_run_id or args.remote_run_id == "d171-smoke-01a22298"
    ):
        parser.error("A final or follow-up chat requires a distinct staged remote run.")
    provider_key = read_development_key(args.vault_dir)
    return run_remote_case(args, provider_key=provider_key, upstream=_upstream)


def run_remote_case(
    args: argparse.Namespace, *, provider_key: str, upstream, fixture_context_length: int | None = None,
) -> int:
    """Run a managed remote case through the supplied workstation transport."""
    args.out_dir.mkdir(mode=0o700)
    host = HOSTS[args.platform]
    remote_port = _remote_port(host)
    ledger = SpendLedger(args.ledger)
    launch_id = uuid4().hex
    prior = ledger.summary()
    if prior["unknown_calls"] or prior["transport_faults"] or prior["calls_outside_bound"]:
        raise RuntimeError("A prior GB09 call requires spend and transport review before proceeding.")
    disposable = secrets.token_urlsafe(32)
    ledger.admit_chat(
        args.platform, args.scenario, launch_id, phase=args.phase, repetition=args.repetition,
        finding_class=args.finding_class, purpose=args.purpose,
    )
    run_id = args.remote_run_id or "d171-smoke-01a22298"
    harness_worktree = (
        "verify-d171-smoke-harness-01a22298" if run_id == "d171-smoke-01a22298" else f"verify-{run_id}-harness"
    )

    def forward(_credential: str, path: str, body: bytes | None):
        return upstream(provider_key, path, body)

    wire = args.out_dir / "wire"
    host_receipt = args.out_dir / "host-receipt.json"
    with admitting_transport(
        ledger, key=disposable, chat=launch_id, output_limit=2048, capture_dir=wire,
        upstream=forward, protected_values=(provider_key,),
        projection=(lambda: capture_projection(wire)) if args.scenario == "answer-after-compaction" else None,
    ) as local_base:
        local_port = urlsplit(local_base).port
        env = {
            "GND_D171_PROVIDER_BASE": f"http://127.0.0.1:{remote_port}/inference/v1",
            "GND_D171_ENGINE_SHA256": args.engine_sha256,
            "GND_D171_PRODUCT_COMMIT": args.product_commit,
            "GND_D171_HARNESS_HEAD": args.harness_head,
            "GND_D171_ADMISSION": launch_id,
            "GND_D171_RUN_ID": run_id,
            "GND_D171_HARNESS_WORKTREE": harness_worktree,
            "GND_D171_SCENARIO": args.scenario,
        }
        if fixture_context_length is not None:
            env["GND_D171_FIXTURE_CONTEXT_LENGTH"] = str(fixture_context_length)
        command = shlex.join(["env", *(f"{k}={v}" for k, v in env.items()), "bash", "-c", REMOTE_BOOT])
        managed_exit = None
        with (args.out_dir / "managed-host.log").open("w", encoding="utf-8") as transcript:
            try:
                completed = subprocess.run([
                    "ssh", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
                    "-R", f"127.0.0.1:{remote_port}:127.0.0.1:{local_port}", host, command,
                ], input=disposable + "\n", text=True, stdout=transcript,
                    stderr=subprocess.STDOUT, timeout=360)
                managed_exit = completed.returncode
            except subprocess.TimeoutExpired:
                transcript.write("Managed host command exceeded 360 seconds.\n")
        remote_receipt = (
            f"{host}:.local/share/paintedwolf-grounding-bug-bash/evidence/"
            f"{run_id}/{launch_id}/host-receipt.json"
        )
        receipt_copy_exit = None
        try:
            copied = subprocess.run(
                ["scp", "-q", "-o", "BatchMode=yes", remote_receipt, str(host_receipt)],
                capture_output=True, timeout=30,
            )
            receipt_copy_exit = copied.returncode
        except subprocess.TimeoutExpired:
            pass
    receipt = json.loads(host_receipt.read_bytes()) if receipt_copy_exit == 0 else {}
    calls = ledger.call_receipts(launch_id)
    spend = ledger.summary()
    reconciled = _reconciliation(receipt, calls, wire)
    reconciled["checks"]["spend_complete"] = not (
        spend["unknown_calls"] or spend["transport_faults"] or spend["calls_outside_bound"]
    )
    reconciled["passed"] = all(reconciled["checks"].values())
    report = {
        "admission": ledger.admission_receipt(launch_id), "calls": calls, "spend": spend,
        "managed_exit": managed_exit, "receipt_copy_exit": receipt_copy_exit,
        "reconciliation": reconciled,
    }
    if args.phase != "smoke" and reconciled["passed"]:
        try:
            adjudication = adjudicate_refusals(receipt, reconciled["per_call"], wire)
        except (KeyError, TypeError, ValueError) as error:
            adjudication = [{
                "verdict": "unresolved", "reason": "incompatible_receipt_shape",
                "error_type": type(error).__name__,
            }]
        report["reference_adjudication"] = adjudication
    filename = "smoke-receipt.json" if args.phase == "smoke" else "chat-receipt.json"
    (args.out_dir / filename).write_text(json.dumps(report, indent=2, sort_keys=True) + "\n",
                                                     encoding="utf-8")
    return 0 if managed_exit == 0 and reconciled["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
