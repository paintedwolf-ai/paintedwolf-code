"""CF08 sidecar arguments and the replay command stored with the evidence."""

from __future__ import annotations

import argparse

from ..seeds import BASE_SEED_PRIMARY


def parse_args(argv: list[str] | None) -> tuple[argparse.Namespace, tuple[str, ...]]:
    parser = argparse.ArgumentParser(description="CF08 Replace across files (R01-R04) sidecar runner")
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--token", default="")
    parser.add_argument("--binary", required=True)
    parser.add_argument("--harness-repo", required=True)
    parser.add_argument("--d1-commit", default="3bb1464d22dd0a38a149d37610810e7a0324e8cf")
    parser.add_argument("--d1-tree", default="")
    parser.add_argument("--rg-bin", default="rg")
    parser.add_argument("--seed", default=BASE_SEED_PRIMARY)
    parser.add_argument("--families", default="R01,R02,R03,R04")
    parser.add_argument("--r01-count", type=int, default=60)
    parser.add_argument("--r02-count", type=int, default=100)
    parser.add_argument("--r03-count", type=int, default=200)
    parser.add_argument("--r04-count", type=int, default=40)
    parser.add_argument("--out-dir", required=True)
    parser.add_argument("--launch-receipt", default="")
    args = parser.parse_args(argv)
    valid_families = ("R01", "R02", "R03", "R04")
    requested = tuple(f.strip().upper() for f in args.families.split(","))
    if (
        not requested
        or any(not f for f in requested)
        or len(set(requested)) != len(requested)
        or not all(f in valid_families for f in requested)
    ):
        parser.error("--families must list distinct CF08 family IDs (R01,R02,R03,R04)")
    for flag, val in (
        ("--r01-count", args.r01_count),
        ("--r02-count", args.r02_count),
        ("--r03-count", args.r03_count),
        ("--r04-count", args.r04_count),
    ):
        if val < 1:
            parser.error(f"{flag} must be >= 1")
    return args, requested


def replay_command(args: argparse.Namespace, requested: tuple[str, ...]) -> list[str]:
    return [
        "python3",
        "-m",
        "catalog_feed_search.families.cf08_replace",
        "--base-url",
        args.base_url,
        "--binary",
        args.binary,
        "--harness-repo",
        args.harness_repo,
        "--d1-commit",
        args.d1_commit,
        "--d1-tree",
        args.d1_tree,
        "--rg-bin",
        args.rg_bin,
        "--seed",
        args.seed,
        "--families",
        ",".join(requested),
        "--r01-count",
        str(args.r01_count),
        "--r02-count",
        str(args.r02_count),
        "--r03-count",
        str(args.r03_count),
        "--r04-count",
        str(args.r04_count),
        "--out-dir",
        ".",
    ]
