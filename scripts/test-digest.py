#!/usr/bin/env python3
"""Condense structured test and compiler output into a failure digest."""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from collections import defaultdict

from verification_results import (
    GO_EXECUTED_ACTIONS,
    GO_TERMINAL_ACTIONS,
    is_filtered_go_argv,
    missing_required_children,
)
from verification_timings import seconds, write_slowest


def _failure_lines(lines: list[str], limit: int) -> list[str]:
    """Keep assertion context and final child/cleanup errors within the line budget."""
    if limit <= 0:
        return []
    if len(lines) <= limit:
        return lines
    if limit == 1:
        return lines[-1:]
    if limit == 2:
        return [lines[0], lines[-1]]
    head = limit // 2
    tail = limit - head - 1
    return [*lines[:head], f"... {len(lines) - head - tail} lines omitted ...", *lines[-tail:]]


def _display_tests(
    out,
    pkg: str,
    tests: list[str],
    output: dict[tuple[str, str], list[str]],
    max_lines: int,
) -> None:
    """Print failing tests with subtest hierarchy (TestRoot/sub/name)."""
    by_root: dict[str, list[tuple[str, str]]] = defaultdict(list)
    standalone: list[str] = []

    for test in sorted(set(tests)):
        if "/" in test:
            root, rest = test.split("/", 1)
            by_root[root].append((test, rest))
        else:
            standalone.append(test)

    for test in standalone:
        out.write(f"      {test}\n")
        for ln in _failure_lines(output.get((pkg, test), []), max_lines):
            out.write(f"        {ln.strip()}\n")

    for root in sorted(by_root):
        subs = sorted(by_root[root], key=lambda item: item[1])
        if len(subs) == 1:
            full, sub = subs[0]
            out.write(f"      {root}\n")
            out.write(f"        {sub}\n")
            for ln in _failure_lines(output.get((pkg, full), []), max_lines):
                out.write(f"          {ln.strip()}\n")
            continue
        out.write(f"      {root}\n")
        for full, sub in subs:
            out.write(f"        {sub}\n")
            for ln in _failure_lines(output.get((pkg, full), []), max_lines):
                out.write(f"          {ln.strip()}\n")


def _write_failed_pkgs(last_run_dir: str | None, pkgs: set[str]) -> None:
    if not last_run_dir or not pkgs:
        return
    os.makedirs(last_run_dir, exist_ok=True)
    path = os.path.join(last_run_dir, "failed-go-pkgs.txt")
    with open(path, "w", encoding="utf-8") as fh:
        for pkg in sorted(pkgs):
            fh.write(f"{pkg}\n")


def _normalize_pkg(name: str) -> str:
    """Strip Go's test-binary suffixes ('pkg [pkg.test]', 'pkg.test') without truncating real '_test' package names."""
    base = name.split(" [", 1)[0].strip()
    if base.endswith(".test"):
        base = base[: -len(".test")]
    return base


def _leaf_failed_tests(failed_tests: list[tuple[str, str]]) -> list[dict[str, str]]:
    """Keep leaf failed tests so subtest failures are checked at subtest granularity."""
    by_pkg: dict[str, set[str]] = defaultdict(set)
    for pkg, test in failed_tests:
        if pkg and test:
            by_pkg[pkg].add(test)
    leaves: list[dict[str, str]] = []
    for pkg in sorted(by_pkg):
        tests = by_pkg[pkg]
        for test in sorted(tests):
            prefix = test + "/"
            if any(other.startswith(prefix) for other in tests):
                continue
            leaves.append({"package": pkg, "test": test})
    return leaves


def _write_failed_tests(
    last_run_dir: str | None,
    failed_tests: list[tuple[str, str]],
    pkg_only_failures: set[str],
) -> None:
    if not last_run_dir:
        return
    os.makedirs(last_run_dir, exist_ok=True)
    path = os.path.join(last_run_dir, "failed-go-tests.json")
    payload = {
        "failed_tests": _leaf_failed_tests(failed_tests),
        "failed_packages_without_tests": sorted(
            {_normalize_pkg(pkg) for pkg in pkg_only_failures if _normalize_pkg(pkg)}
        ),
    }
    with open(path, "w", encoding="utf-8") as fh:
        json.dump(payload, fh, indent=2, sort_keys=True)
        fh.write("\n")


# Subtest name patterns that indicate a value generated fresh on each run:
# UUIDs, timestamps with time-of-day (with optional fractional seconds and timezone),
# >=10-digit epochs/nanoseconds, 0x pointer addresses, >=8-char hex tokens containing
# both a digit and a hex letter (a-f), temp-dir suffixes, or host:port/pid markers.
# Fixed calendar dates such as 2025-01-01 or 20250101 are intentionally excluded and require exact matches.
_PER_RUN_SUBTEST_PATTERNS = (
    re.compile(r"(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"),
    re.compile(r"T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?"),
    re.compile(r"(?<!\d)\d{10,}(?!\d)"),
    re.compile(r"(?i)(?<![0-9a-z])0x[0-9a-f]{6,}(?![0-9a-z])"),
    re.compile(r"(?i)(?<![0-9a-z])(?=[0-9a-f]*\d)(?=[0-9a-f]*[a-f])[0-9a-f]{8,}(?![0-9a-z])"),
    re.compile(r"(?i)(?<![0-9a-z])(?:tmp|temp|tempdir)[_-]?(?=[0-9a-z]*\d)[0-9a-z]{6,}(?![0-9a-z])"),
    re.compile(r"(?i)(?<![0-9a-z])(?:pid=\d+|port=\d+|127\.0\.0\.1:\d+|localhost:\d+)(?![0-9a-z])"),
)


def _has_per_run_segment(subtest_suffix: str) -> bool:
    """Report whether a subtest suffix contains a per-run dynamic token."""
    return any(pattern.search(subtest_suffix) for pattern in _PER_RUN_SUBTEST_PATTERNS)


def _per_run_signature(name: str) -> str:
    sig = name
    for pattern in _PER_RUN_SUBTEST_PATTERNS:
        sig = pattern.sub("<DYNAMIC>", sig)
    return sig


def _check_replay_honesty(
    manifest_path: str,
    passed_tests: set[tuple[str, str]],
    skipped_reasons: dict[tuple[str, str], str],
    passed_pkgs: set[str],
) -> tuple[list[str], list[tuple[str, str]], set[str]]:
    """Verify every recorded failure from the prior run actually ran again and passed.

    Returns (violations, open_failed_tests, open_failed_pkgs) so unresolved failures are
    carried forward to subsequent repeats until they actually run and pass.
    """
    try:
        with open(manifest_path, encoding="utf-8") as handle:
            manifest = json.load(handle)
    except (OSError, json.JSONDecodeError) as error:
        return [f"could not read replay manifest {manifest_path}: {error}"], [], set()
    if not isinstance(manifest, dict):
        return [f"replay manifest {manifest_path} root must be an object"], [], set()

    recorded_tests = manifest.get("failed_tests")
    recorded_pkg_only = manifest.get("failed_packages_without_tests")
    recorded_pkgs = manifest.get("failed_packages")
    if recorded_tests is None or recorded_pkg_only is None:
        return [
            f"replay manifest {manifest_path} is missing required failed_tests/failed_packages_without_tests lists"
        ], [], set()
    if not isinstance(recorded_tests, list) or not isinstance(recorded_pkg_only, list):
        return [
            f"replay manifest {manifest_path} has damaged failed_tests/failed_packages_without_tests lists"
        ], [], set()
    if not recorded_tests and not recorded_pkg_only:
        if isinstance(recorded_pkgs, list) and recorded_pkgs:
            return [
                f"replay manifest {manifest_path} has failed_packages without recorded failure details"
            ], [], {p for p in recorded_pkgs if isinstance(p, str) and p}
        return [f"replay manifest {manifest_path} recorded no failures to verify"], [], set()

    violations: list[str] = []
    open_tests: list[tuple[str, str]] = []
    open_pkgs: set[str] = set()
    valid_entries: list[tuple[str, str]] = []

    for entry in recorded_tests:
        if (
            not isinstance(entry, dict)
            or not isinstance(entry.get("package"), str)
            or not isinstance(entry.get("test"), str)
            or not entry["package"]
            or not entry["test"]
        ):
            violations.append(f"replay manifest {manifest_path} contains a malformed failed_tests entry")
            continue
        valid_entries.append((entry["package"], entry["test"]))

    available_passed = set(passed_tests)
    remaining: list[tuple[str, str]] = []
    # Exact matches settle their own recorded failure first so a dynamic match cannot steal them.
    for key in valid_entries:
        if key in available_passed:
            available_passed.remove(key)
        else:
            remaining.append(key)

    for key in remaining:
        pkg, test = key
        if key in skipped_reasons:
            reason = skipped_reasons[key]
            detail = f": {reason}" if reason else ""
            violations.append(f"{pkg} {test}: skipped on repeat{detail}")
            open_tests.append(key)
            continue
        if "/" in test:
            parent, suffix = test.split("/", 1)
            parent_key = (pkg, parent)
            if parent_key in skipped_reasons:
                reason = skipped_reasons[parent_key]
                detail = f": {reason}" if reason else ""
                violations.append(f"{pkg} {test}: parent {parent} skipped on repeat{detail}")
                open_tests.append(key)
                continue
            if _has_per_run_segment(suffix):
                want_sig = _per_run_signature(test)
                prefix = parent + "/"
                matched_subtest = next(
                    (
                        candidate
                        for candidate in sorted(available_passed)
                        if candidate[0] == pkg
                        and candidate[1].startswith(prefix)
                        and _per_run_signature(candidate[1]) == want_sig
                    ),
                    None,
                )
                if matched_subtest is not None:
                    available_passed.remove(matched_subtest)
                    continue
                violations.append(f"{pkg} {test}: cannot be confirmed (no matching passed subtest on repeat)")
                open_tests.append(key)
                continue
        violations.append(f"{pkg} {test}: did not run on repeat")
        open_tests.append(key)

    for pkg in recorded_pkg_only:
        if not isinstance(pkg, str) or not pkg:
            violations.append(f"replay manifest {manifest_path} contains a malformed failed_packages_without_tests entry")
            continue
        normalized = _normalize_pkg(pkg)
        if normalized not in passed_pkgs:
            violations.append(f"{normalized}: package did not run and pass on repeat")
            open_pkgs.add(normalized)

    return violations, open_tests, open_pkgs


def _test_timings(timings, cached):
    families = {}
    for (pkg, test), elapsed in timings.items():
        if not test or pkg in cached:
            continue
        key = (pkg, test.split("/", 1)[0])
        previous = families.get(key)
        if previous is None or elapsed > previous[1] or (elapsed == previous[1] and len(test) < len(previous[0])):
            families[key] = (test, elapsed)
    return ((f"{pkg} {test}", elapsed) for (pkg, _), (test, elapsed) in families.items())


def skip_reason(lines: list[str]) -> str:
    """The message a test logged before it skipped, without go test's own SKIP line."""
    for line in reversed(lines):
        stripped = line.strip()
        if stripped and not stripped.startswith("--- SKIP"):
            return stripped
    return ""


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--name", default="go test", help="label for this run in the digest header")
    parser.add_argument("--process-rc", type=int, default=0, help="Go process exit code")
    parser.add_argument(
        "--raw-log",
        help="repo-relative path to the captured JSON log (shown on failure)",
    )
    parser.add_argument(
        "--lines",
        type=int,
        default=12,
        help="max assertion lines per failing test, retaining beginning and end (default: 12)",
    )
    parser.add_argument(
        "--replay-manifest",
        help="path to the prior failed run manifest.json to verify every recorded failure ran and passed",
    )
    parser.add_argument(
        "--manifest",
        help="path to the current run manifest.json for required full-run child verification",
    )
    args = parser.parse_args(argv)

    raw_path = args.raw_log
    last_run_dir = os.environ.get("LAST_RUN_DIR")
    filtered_run = False
    if args.manifest and os.path.isfile(args.manifest):
        try:
            with open(args.manifest, encoding="utf-8") as fh:
                manifest_data = json.load(fh)
            if isinstance(manifest_data, dict):
                filtered_run = is_filtered_go_argv(manifest_data.get("go_argv"))
        except (OSError, ValueError):
            filtered_run = False
    events: list[dict] = []

    output: dict[tuple[str, str], list[str]] = defaultdict(list)
    failed_output: dict[tuple[str, str], list[str]] = defaultdict(list)
    failed_tests: list[tuple[str, str]] = []
    passed_tests: set[tuple[str, str]] = set()
    passed_pkgs: set[str] = set()
    failed_pkgs: set[str] = set()
    build_failed_pkgs: set[str] = set()
    build_errors: list[str] = []
    pending_waits: dict[str, list[str]] = defaultdict(list)
    packages_seen: set[str] = set()
    packages_finished: set[str] = set()
    started_tests: set[tuple[str, str]] = set()
    finished_tests: set[tuple[str, str]] = set()
    timings: dict[tuple[str, str], float] = {}
    cached: set[str] = set()
    test_results = {action: 0 for action in GO_TERMINAL_ACTIONS}
    skipped: list[tuple[str, str, str]] = []
    skipped_reasons: dict[tuple[str, str], str] = {}
    packages_with_tests: set[str] = set()

    for line in sys.stdin:
        line = line.strip()
        # Module fetches on a cold cache report progress on the merged stream.
        if not line or line.startswith("go: downloading "):
            continue
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            build_errors.append(line)
            continue
        if not isinstance(ev, dict) or any(
            not isinstance(ev.get(field, ""), str)
            for field in ("Package", "Test", "Action", "ImportPath", "Output")
        ):
            build_errors.append("Invalid test event: " + line)
            continue

        events.append(ev)
        pkg = ev.get("Package", "")
        test = ev.get("Test", "")
        action = ev.get("Action", "")
        if pkg:
            packages_seen.add(pkg)
            if not test and action in GO_TERMINAL_ACTIONS:
                packages_finished.add(pkg)
        key = (pkg, test)
        if pkg and test:
            packages_with_tests.add(pkg)
            if action == "run":
                started_tests.add(key)
            if action in GO_TERMINAL_ACTIONS:
                finished_tests.add(key)
                test_results[action] += 1
            if action == "skip":
                reason = skip_reason(output.get(key, []))
                skipped.append((pkg, test, reason))
                skipped_reasons[key] = reason
        elapsed = seconds(ev.get("Elapsed"))
        if action in GO_EXECUTED_ACTIONS and pkg and elapsed is not None:
            timings[key] = max(timings.get(key, 0), elapsed)
        if action == "output" and not test and "(cached)" in ev.get("Output", ""):
            cached.add(pkg)

        if action == "build-output":
            output[(ev.get("ImportPath", ""), "")].append(ev.get("Output", "").rstrip("\n"))
        elif action == "build-fail":
            build_failed_pkgs.add(ev.get("ImportPath", ""))
        elif action == "output":
            text = ev.get("Output", "")
            stripped = text.strip()
            if stripped in ("PASS", "FAIL") or stripped.startswith(
                ("ok  ", "=== RUN", "=== PAUSE", "=== CONT", "--- PASS", "wait advisory: ")
            ):
                continue
            # Printed when the run's watchdog asks a test binary where it is waiting.
            if stripped.startswith("pending wait: ") and stripped not in pending_waits[pkg]:
                pending_waits[pkg].append(stripped)
            output[key].append(text.rstrip("\n"))
        elif action == "pass":
            output.pop(key, None)
            if pkg and test:
                passed_tests.add(key)
            elif pkg:
                passed_pkgs.add(_normalize_pkg(pkg))
        elif action == "fail":
            if test:
                failed_tests.append((pkg, test))
                failed_output[key].extend(output.pop(key, []))
            else:
                failed_pkgs.add(pkg)

    for pkg, children in missing_required_children(events, filtered=filtered_run).items():
        for child in children:
            failed_tests.append((pkg, child))
            failed_output[(pkg, child)].append(f"required child subtest {child} did not pass")

    if not packages_seen:
        build_errors.append("No package results were captured; verification is incomplete")
    for pkg in sorted(packages_seen - packages_finished):
        build_errors.append(f"{pkg}: no terminal package result; verification is incomplete")
    if args.process_rc:
        build_errors.append(f"Go exited with status {args.process_rc}")

    unfinished_tests = sorted(started_tests - finished_tests)
    failed_test_set = set(failed_tests)
    for key in unfinished_tests:
        if key not in failed_test_set:
            failed_tests.append(key)
            failed_test_set.add(key)
            failed_output[key].extend(output.pop(key, []))

    out = sys.stdout
    by_pkg: dict[str, list[str]] = defaultdict(list)
    for pkg, test in failed_tests:
        by_pkg[pkg].append(test)

    unfinished_pkgs = (packages_seen - packages_finished) | {pkg for pkg, _ in unfinished_tests}
    all_failed_pkgs = set(by_pkg) | failed_pkgs | build_failed_pkgs | unfinished_pkgs
    pkg_only_failures = ((failed_pkgs | build_failed_pkgs) - set(by_pkg)) | unfinished_pkgs
    replay_failures, open_failed_tests, open_failed_pkgs = (
        _check_replay_honesty(args.replay_manifest, passed_tests, skipped_reasons, passed_pkgs)
        if args.replay_manifest
        else ([], [], set())
    )
    has_failures = bool(all_failed_pkgs or build_errors or replay_failures)

    def write_coverage():
        out.write(f"    test and subtest results: {test_results['pass']} passed, "
                  f"{test_results['fail']} failed, {test_results['skip']} skipped\n")
        empty = len(packages_finished - packages_with_tests)
        out.write(f"    {empty} package{'s' if empty != 1 else ''} with no captured test results\n")

    def write_skipped():
        for pkg, test, reason in sorted(skipped):
            out.write(f"      skipped {pkg} {test}{': ' + reason if reason else ''}\n")

    def write_timings():
        write_slowest(out, "packages", ((pkg, elapsed) for (pkg, test), elapsed in timings.items()
                                       if not test and pkg not in cached))
        write_slowest(out, "tests", _test_timings(timings, cached))

    if not has_failures:
        n = len(packages_seen)
        label = f"{n} package{'s' if n != 1 else ''}" if n else "no packages"
        out.write(f"\n  ✓ {args.name} — {label}, no failures\n")
        write_coverage()
        write_skipped()
        write_timings()
        if last_run_dir:
            for name in ("failed-go-pkgs.txt", "failed-go-tests.json"):
                stale = os.path.join(last_run_dir, name)
                if os.path.isfile(stale):
                    os.remove(stale)
        return 0

    out.write(f"\n  ✗ {args.name}\n")
    write_coverage()

    if build_errors:
        out.write("    build/setup errors:\n")
        for line in build_errors[:20]:
            out.write(f"      {line}\n")

    if replay_failures:
        out.write("    repeat verification failures (recorded failed tests must run and pass):\n")
        for line in replay_failures:
            out.write(f"      {line}\n")

    for pkg in sorted(by_pkg):
        out.write(f"    {pkg}\n")
        _display_tests(out, pkg, by_pkg[pkg], failed_output, args.lines)

    bare = sorted((failed_pkgs | build_failed_pkgs) - set(by_pkg))
    for pkg in bare:
        status = "build failed" if pkg in build_failed_pkgs else "FAIL (no test-level detail; see log)"
        out.write(f"    {pkg}: {status}\n")
        for ln in pending_waits.get(pkg, []):
            out.write(f"        {ln}\n")
        for ln in output.get((pkg, ""), [])[: args.lines]:
            out.write(f"        {ln.strip()}\n")

    n = len(failed_tests)
    out.write(
        f"    → {n} failing test{'s' if n != 1 else ''} "
        f"across {len(all_failed_pkgs)} package{'s' if len(all_failed_pkgs) != 1 else ''}\n"
    )
    if raw_path:
        out.write(f"    full log: {raw_path}\n")
    out.write("    re-run failures: ./task test:failed\n")

    carried_failed_tests = list(failed_tests) + list(open_failed_tests)
    carried_pkg_only = pkg_only_failures | open_failed_pkgs
    carried_all_pkgs = all_failed_pkgs | {pkg for pkg, _ in open_failed_tests} | open_failed_pkgs
    _write_failed_pkgs(last_run_dir, carried_all_pkgs)
    _write_failed_tests(last_run_dir, carried_failed_tests, carried_pkg_only)
    write_skipped()
    write_timings()
    return 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
