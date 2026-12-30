"""CLI parser and manifest builder for the TB08 sidecar runner."""

from __future__ import annotations

import argparse
from collections import Counter
import pathlib
from typing import Any


def build_tb08_manifest(
    *,
    run_id: str,
    catalog_titles: Any,
    host: dict[str, Any],
    provenance: dict[str, Any],
    receipts: list[dict[str, Any]],
    elapsed_seconds: float,
) -> dict[str, Any]:
    verdict_counts = Counter(r["verdict"] for r in receipts)
    family_counts = Counter(r["family"] for r in receipts)
    return {
        "schema": "wea-tb08-sidecar-manifest-v1",
        "run_id": run_id,
        "lane": "sidecar",
        "catalog_titles": catalog_titles,
        "host": host,
        "product_source": provenance.get("product_source"),
        "harness_source": provenance.get("harness_source"),
        "total_slots": len(receipts),
        "counts_by_family": dict(sorted(family_counts.items())),
        "counts_by_verdict": dict(sorted(verdict_counts.items())),
        "all_passed": verdict_counts.get("fail", 0) == 0 and verdict_counts.get("unknown", 0) == 0 and verdict_counts.get("blocked", 0) == 0 and len(receipts) > 0,
        "elapsed_seconds": round(elapsed_seconds, 3),
        "receipts": [
            {
                "slot_id": r["slot_id"],
                "family": r["family"],
                "name": r["name"],
                "verdict": r["verdict"],
                "refusal_code": r["typed_result"].get("refusal_code", ""),
                "path": f"receipts/{r['slot_id']}.json",
            }
            for r in receipts
        ],
    }


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="python3 -m wea.tb08_sidecar_runner",
        description="Run all 42 TB08 matching-lane sidecar slots (A05–A09) on a warmed lycaon-dev sidecar.",
    )
    p.add_argument("--engine", type=pathlib.Path, default=None, help="Path to pinned lycaon-dev binary.")
    p.add_argument("--engine-manifest", type=pathlib.Path, default=None, help="Path to engine build manifest JSON.")
    p.add_argument("--engine-root", type=pathlib.Path, default=None, help="Path to staged LYCAON_ENGINE_ROOT.")
    p.add_argument("--out", type=pathlib.Path, required=True, help="Output directory for receipts and manifest.json.")
    p.add_argument("--families", default=None, help="Optional comma-separated families (e.g. A05,A06).")
    p.add_argument("--slots", default=None, help="Optional comma-separated slot IDs (e.g. A05-01,A06-10).")
    return p
