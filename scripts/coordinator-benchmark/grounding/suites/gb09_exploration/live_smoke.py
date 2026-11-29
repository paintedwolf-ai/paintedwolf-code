"""Workstation-side admission for the two D171 current-main smoke chats."""
from __future__ import annotations

import argparse
from collections import Counter
import json
from pathlib import Path
import secrets
import shlex
import subprocess
from urllib.parse import urlsplit
from uuid import uuid4

from .fireworks_transport import _upstream, admitting_transport
from .fixtures import SCENARIOS
from .provider import read_development_key
from .spend import SpendLedger


HOSTS = {"linux": "cdbeckman@10.0.20.5", "darwin": "m1@62.210.150.58"}
REMOTE_BOOT = """
set -eu
IFS= read -r GND_D171_LOOPBACK_KEY
export GND_D171_LOOPBACK_KEY
export PATH="/usr/local/go/bin:$HOME/sdk/go1.26.11/bin:$HOME/go/bin:/opt/homebrew/bin:$PATH"
root="$HOME/.local/share/paintedwolf-grounding-bug-bash"
cd "$root/worktrees/verify-d171-smoke-harness-01a22298"
test "$(git rev-parse HEAD)" = "$GND_D171_HARNESS_HEAD"
./task eval:tool-usage BENCHMARK=test -- -s "$root/evidence/d171-smoke-01a22298/tests" -p test_d171_forwarded_smoke.py -v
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
    host_usage = Counter(
        (row["prompt_tokens"], row["completion_tokens"])
        for row in host_calls if row["status"] == "reported" and row["usage_source"] == "provider"
    )
    ledger_usage = Counter((row["input_tokens"], row["output_tokens"]) for row in settled)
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
        "host_calls_match_settled_usage": len(host_calls) == len(settled) and host_usage == ledger_usage,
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
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--platform", required=True, choices=tuple(HOSTS))
    parser.add_argument("--harness-head", required=True)
    parser.add_argument("--product-commit", required=True)
    parser.add_argument("--engine-sha256", required=True)
    parser.add_argument("--vault-dir", required=True, type=Path)
    parser.add_argument("--ledger", required=True, type=Path)
    parser.add_argument("--out-dir", required=True, type=Path)
    args = parser.parse_args()
    args.out_dir.mkdir(mode=0o700)
    host = HOSTS[args.platform]
    remote_port = _remote_port(host)
    ledger = SpendLedger(args.ledger)
    launch_id = uuid4().hex
    provider_key = read_development_key(args.vault_dir)
    disposable = secrets.token_urlsafe(32)
    ledger.admit_chat(args.platform, SCENARIOS[0].selector, launch_id, phase="smoke")

    def forward(_credential: str, path: str, body: bytes | None):
        return _upstream(provider_key, path, body)

    wire = args.out_dir / "wire"
    host_receipt = args.out_dir / "host-receipt.json"
    with admitting_transport(
        ledger, key=disposable, chat=launch_id, output_limit=2048, capture_dir=wire,
        upstream=forward, protected_values=(provider_key,),
    ) as local_base:
        local_port = urlsplit(local_base).port
        env = {
            "GND_D171_PROVIDER_BASE": f"http://127.0.0.1:{remote_port}/inference/v1",
            "GND_D171_ENGINE_SHA256": args.engine_sha256,
            "GND_D171_PRODUCT_COMMIT": args.product_commit,
            "GND_D171_HARNESS_HEAD": args.harness_head,
            "GND_D171_ADMISSION": launch_id,
        }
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
            f"d171-smoke-01a22298/{launch_id}/host-receipt.json"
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
    reconciled = _reconciliation(receipt, calls, wire)
    report = {
        "admission": ledger.admission_receipt(launch_id), "calls": calls, "spend": ledger.summary(),
        "managed_exit": managed_exit, "receipt_copy_exit": receipt_copy_exit,
        "reconciliation": reconciled,
    }
    (args.out_dir / "smoke-receipt.json").write_text(json.dumps(report, indent=2, sort_keys=True) + "\n",
                                                     encoding="utf-8")
    return 0 if managed_exit == 0 and reconciled["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
