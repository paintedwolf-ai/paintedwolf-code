"""Prepare reusable compiler payloads, enforce cache budgets, and report cache lookup results."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys

MIB = 1024 * 1024
# GitHub Actions caps total repository caches at 10 GB (~9,536 MiB). Keeping the sum of all
# family caps plus one extra copy of the largest required input (saved before its predecessor
# is pruned) at or below 8,500 MiB leaves >1 GiB of headroom so LRU eviction never drops
# required offline verification inputs.
GITHUB_CACHE_LIMIT_MIB = 9536
REPOSITORY_BUDGET_MIB = 8500

# Single source of truth for every Actions cache family:
# - required: offline verification inputs needed for checks to run at all (save first, prune after)
# - speed: compiler/package caches that only save build time (prune before save)
# Caps reflect measured warm sizes across both Linux and macOS.
FAMILIES = {
    "webkit-atspi-images-Linux-X64": {
        "classification": "required", "prefix": "webkit-atspi-images-Linux-X64-",
        "max_mib": 820, "max_uncompressed_mib": 900,
    },
    "opengrep-release-Linux-X64": {
        "classification": "required", "prefix": "opengrep-release-Linux-X64-",
        "max_mib": 270, "max_uncompressed_mib": 600,
    },
    "opengrep-release-macOS-ARM64": {
        "classification": "required", "prefix": "opengrep-release-macOS-ARM64-",
        "max_mib": 250, "max_uncompressed_mib": 600,
    },
    "reference-userland-images-Linux-X64": {
        "classification": "required", "prefix": "reference-userland-images-Linux-X64-",
        "max_mib": 160, "max_uncompressed_mib": 300,
    },
    "linux-native-Linux-X64": {
        "classification": "required", "prefix": "linux-native-v1-X64-",
        "max_mib": 100, "max_uncompressed_mib": 150,
    },
    "linux-native-Linux-ARM64": {
        "classification": "required", "prefix": "linux-native-v1-ARM64-",
        "max_mib": 100, "max_uncompressed_mib": 150,
    },
    "analyzers-Linux-X64-base": {
        "classification": "required", "prefix": "analyzers-Linux-X64-base-",
        "max_mib": 80, "max_uncompressed_mib": 220,
    },
    "analyzers-Linux-X64-lint": {
        "classification": "required", "prefix": "analyzers-Linux-X64-lint-",
        "max_mib": 60, "max_uncompressed_mib": 200,
    },
    "analyzers-Linux-X64-vulnerabilities": {
        "classification": "required", "prefix": "analyzers-Linux-X64-vulnerabilities-",
        "max_mib": 20, "max_uncompressed_mib": 80,
    },
    "analyzers-macOS-ARM64-base": {
        "classification": "required", "prefix": "analyzers-macOS-ARM64-base-",
        "max_mib": 80, "max_uncompressed_mib": 220,
    },
    "analyzers-macOS-ARM64-lint": {
        "classification": "required", "prefix": "analyzers-macOS-ARM64-lint-",
        "max_mib": 60, "max_uncompressed_mib": 200,
    },
    "analyzers-macOS-ARM64-vulnerabilities": {
        "classification": "required", "prefix": "analyzers-macOS-ARM64-vulnerabilities-",
        "max_mib": 20, "max_uncompressed_mib": 80,
    },
    "notices-tools-Linux-X64": {
        "classification": "required", "prefix": "notices-tools-Linux-X64-",
        "max_mib": 30, "max_uncompressed_mib": 100,
    },
    "notices-tools-macOS-ARM64": {
        "classification": "required", "prefix": "notices-tools-macOS-ARM64-",
        "max_mib": 30, "max_uncompressed_mib": 100,
    },
    "ocrengine-Linux-X64": {
        "classification": "required", "prefix": "ocrengine-Linux-X64-",
        "max_mib": 60, "max_uncompressed_mib": 100,
    },
    "go-Linux-X64": {
        "classification": "speed", "prefix": "go-v5-Linux-X64-",
        "max_mib": 1100, "max_uncompressed_mib": 2400,
    },
    "go-modules-Linux-X64": {
        "classification": "speed", "prefix": "go-modules-v1-Linux-X64-",
        "max_mib": 1250, "max_uncompressed_mib": 3500,
    },
    "cargo-downloads-Linux-X64": {
        "classification": "speed", "prefix": "cargo-downloads-v1-Linux-X64-",
        "max_mib": 180, "max_uncompressed_mib": 450,
    },
    "cargo-downloads-macOS-ARM64": {
        "classification": "speed", "prefix": "cargo-downloads-v1-macOS-ARM64-",
        "max_mib": 190, "max_uncompressed_mib": 450,
    },
    "decide-Linux-X64": {
        "classification": "speed", "prefix": "decide-v5-Linux-X64-",
        "max_mib": 1650, "max_uncompressed_mib": 5500,
    },
    "den-rust-Linux-X64": {
        "classification": "speed", "prefix": "den-rust-v2-Linux-X64-",
        "max_mib": 420, "max_uncompressed_mib": 1800,
    },
    "generation-Linux-X64": {
        "classification": "speed", "prefix": "generation-v1-Linux-X64-",
        "max_mib": 200, "max_uncompressed_mib": 900,
    },
    "document-core-Linux-X64": {
        "classification": "speed", "prefix": "document-core-v2-Linux-X64-",
        "max_mib": 60, "max_uncompressed_mib": 300,
    },
    "document-core-macOS-ARM64": {
        "classification": "speed", "prefix": "document-core-v2-macOS-ARM64-",
        "max_mib": 40, "max_uncompressed_mib": 300,
    },
    "bun-Linux-X64": {
        "classification": "speed", "prefix": "bun-Linux-X64-",
        "max_mib": 100, "max_uncompressed_mib": 350,
    },
    "bun-macOS-ARM64": {
        "classification": "speed", "prefix": "bun-macOS-ARM64-",
        "max_mib": 80, "max_uncompressed_mib": 300,
    },
    "lint-diagnostics-Linux-X64": {
        "classification": "speed", "prefix": "lint-diagnostics-Linux-X64-",
        "max_mib": 30, "max_uncompressed_mib": 100,
    },
}


def validate_budgets(families=None):
    """Verify every family declares a valid class, unique prefix, and caps whose sum plus the
    largest required input (for save-before-prune) fits inside REPOSITORY_BUDGET_MIB."""
    table = FAMILIES if families is None else families
    total = 0
    max_required = 0
    prefixes = set()
    for name, spec in table.items():
        classification = spec.get("classification")
        if classification not in {"required", "speed"}:
            raise ValueError(f"cache family {name} has unknown classification")
        prefix = spec.get("prefix")
        if not isinstance(prefix, str) or not prefix.endswith("-") or prefix in prefixes:
            raise ValueError(f"cache family {name} must declare a unique trailing-dash prefix")
        prefixes.add(prefix)
        max_mib = spec.get("max_mib")
        max_raw = spec.get("max_uncompressed_mib")
        if type(max_mib) is not int or max_mib <= 0 or type(max_raw) is not int or max_raw < max_mib:
            raise ValueError(f"cache family {name} has invalid size caps")
        total += max_mib
        if classification == "required":
            max_required = max(max_required, max_mib)
    peak = total + max_required
    if peak > REPOSITORY_BUDGET_MIB:
        raise ValueError(
            f"configured cache budgets sum to {total} MiB (+ {max_required} MiB required double-copy = "
            f"{peak} MiB), exceeding {REPOSITORY_BUDGET_MIB} MiB"
        )
    return total, peak


def directory_bytes(paths, exclude_names=()):
    """Total regular-file bytes across `paths`, skipping directories named in `exclude_names`."""
    excluded = set(exclude_names)
    total = 0
    for item in paths:
        path = Path(item)
        if not path.exists():
            continue
        if path.is_file():
            total += path.stat().st_size
            continue
        for root, dirs, files in os.walk(path):
            dirs[:] = [name for name in dirs if name not in excluded]
            for name in files:
                file_path = Path(root) / name
                if not file_path.is_symlink():
                    total += file_path.stat().st_size
    return total


def trim_gocache(directory, family):
    """Delete oldest Go build cache entries until `directory` fits within the family's
    uncompressed budget (sized so zstd compression stays inside max_mib)."""
    if family not in FAMILIES:
        raise ValueError(f"unknown cache family: {family}")
    limit_bytes = FAMILIES[family]["max_uncompressed_mib"] * MIB
    root = Path(directory)
    if not root.is_dir():
        return 0
    entries = []
    total = 0
    for dirpath, _dirs, files in os.walk(root):
        for name in files:
            path = Path(dirpath) / name
            if path.is_symlink():
                continue
            stat = path.stat()
            total += stat.st_size
            if path.parent == root and name in {"README", "trim.txt"}:
                continue
            entries.append((stat.st_mtime_ns, stat.st_size, path))
    if total <= limit_bytes:
        return total
    entries.sort(key=lambda item: item[0])
    for _mtime, size, path in entries:
        if total <= limit_bytes:
            break
        path.unlink(missing_ok=True)
        total -= size
    return total


def check_size(family, paths, exclude_names=()):
    """Verify `paths` fit within the family's uncompressed cap; raise ValueError if over cap."""
    if family not in FAMILIES:
        raise ValueError(f"unknown cache family: {family}")
    spec = FAMILIES[family]
    size_bytes = directory_bytes(paths, exclude_names=exclude_names)
    size_mib = (size_bytes + MIB - 1) // MIB if size_bytes else 0
    if size_bytes > spec["max_uncompressed_mib"] * MIB:
        raise ValueError(
            f"cache family {family} ({spec['classification']}) is {size_mib} MiB, "
            f"exceeding its {spec['max_uncompressed_mib']} MiB budget"
        )
    return size_mib


def match_family(key):
    """Return the declared family name whose prefix matches `key`, or None if unregistered."""
    for name, spec in FAMILIES.items():
        if key.startswith(spec["prefix"]):
            return name
    return None


def check_usage(caches):
    """Verify active GitHub Actions caches against per-family caps, repository budget, and
    closed family membership. Returns a list of violation messages (empty when within budget)."""
    validate_budgets()
    violations = []
    total_bytes = sum(entry["size_in_bytes"] for entry in caches)
    total_mib = (total_bytes + MIB - 1) // MIB if total_bytes else 0
    if total_mib > REPOSITORY_BUDGET_MIB:
        violations.append(
            f"repository caches total {total_mib} MiB, exceeding {REPOSITORY_BUDGET_MIB} MiB budget"
        )
    by_family = {name: 0 for name in FAMILIES}
    for entry in caches:
        family = match_family(entry["key"])
        if family is None:
            entry_mib = (entry["size_in_bytes"] + MIB - 1) // MIB if entry["size_in_bytes"] else 0
            violations.append(
                f"unregistered cache key {entry['key']} ({entry_mib} MiB, ref {entry.get('ref', 'unknown')}) "
                "does not match any declared family"
            )
        else:
            by_family[family] += entry["size_in_bytes"]
    for name in sorted(by_family):
        matched_bytes = by_family[name]
        matched_mib = (matched_bytes + MIB - 1) // MIB if matched_bytes else 0
        cap_mib = FAMILIES[name]["max_mib"]
        if matched_mib > cap_mib:
            violations.append(
                f"cache family {name} is {matched_mib} MiB, exceeding its {cap_mib} MiB budget"
            )
    return violations


def retired_main_keys(caches):
    """Keys on refs/heads/main that no longer belong to any declared family."""
    return [
        entry["key"] for entry in caches
        if entry.get("ref") == "refs/heads/main" and match_family(entry["key"]) is None
    ]


def status(records, event):
    if not isinstance(records, dict) or not records:
        raise ValueError("cache lookup requires family results")
    active = [row for row in records.values() if row["active"] is True]
    if not active:
        raise ValueError("cache lookup has no active families")
    warm = any(row.get("hit") != "true" for row in active)
    maintenance = event in {"schedule", "workflow_dispatch"}
    return dict(warm=warm, maintenance=maintenance, prepare=warm or maintenance)


def report_status():
    records = json.loads(os.environ["CACHE_HITS"])
    state = status(records, os.environ["GITHUB_EVENT_NAME"])
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        for name, value in state.items():
            output.write(f"{name}={str(value).lower()}\n")
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        summary.write("### Native cache lookup\n\n| Family | Result |\n|---|---|\n")
        for name, row in records.items():
            if row["active"] is True:
                summary.write(f"| {name} | {'exact hit' if row.get('hit') == 'true' else 'miss'} |\n")


def prune_workspace(manifest, target=None):
    metadata = subprocess.run(["cargo", "metadata", "--manifest-path", str(manifest), "--no-deps", "--locked",
                               "--offline", "--format-version", "1"], capture_output=True, text=True, check=True)
    data = json.loads(metadata.stdout)
    members = set(data["workspace_members"])
    packages = {package["id"]: package["name"] for package in data["packages"]}
    if not members or not members.issubset(packages):
        raise ValueError("cache pruning requires complete workspace membership")
    command = ["cargo", "clean", "--manifest-path", str(manifest), "--locked", "--offline"]
    if target:
        command.extend(["--target", target])
    for member in sorted(members):
        command.extend(["--package", packages[member]])
    subprocess.run(command, check=True)


def parse_caches_file(path):
    """Parse one or more concatenated GitHub API cache pages from `path`."""
    raw = Path(path).read_text()
    decoder = json.JSONDecoder()
    caches = []
    index = 0
    while index < len(raw):
        while index < len(raw) and raw[index].isspace():
            index += 1
        if index >= len(raw):
            break
        obj, index = decoder.raw_decode(raw, index)
        caches.extend(obj.get("actions_caches", []))
    return caches


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "command",
        choices=["status", "workspace", "trim-gocache", "check-size", "check-usage", "retired-keys"],
    )
    parser.add_argument("paths", type=Path, nargs="*")
    parser.add_argument("--target")
    parser.add_argument("--family")
    parser.add_argument("--exclude", action="append", default=[])
    args = parser.parse_args()
    if args.command == "status":
        report_status()
    elif args.command == "workspace":
        if len(args.paths) != 1:
            parser.error("compiler preparation requires one manifest path")
        prune_workspace(args.paths[0], args.target)
    elif args.command == "trim-gocache":
        if len(args.paths) != 1 or not args.family:
            parser.error("trim-gocache requires a directory and --family")
        trim_gocache(args.paths[0], args.family)
    elif args.command == "check-size":
        if not args.paths or not args.family:
            parser.error("check-size requires paths and --family")
        try:
            check_size(args.family, args.paths, exclude_names=args.exclude)
        except ValueError as error:
            print(f"::error::{error}", file=sys.stderr)
            raise SystemExit(1)
    elif args.command == "check-usage":
        if len(args.paths) != 1:
            parser.error("check-usage requires a JSON file of active caches")
        violations = check_usage(parse_caches_file(args.paths[0]))
        for violation in violations:
            print(f"::error::{violation}", file=sys.stderr)
        if violations:
            raise SystemExit(1)
    elif args.command == "retired-keys":
        if len(args.paths) != 1:
            parser.error("retired-keys requires a JSON file of active caches")
        for key in retired_main_keys(parse_caches_file(args.paths[0])):
            print(key)


if __name__ == "__main__":
    main()
