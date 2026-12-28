"""Discover Snib invariant test binaries and merge their Go execution coverage by source block."""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

from artifact_paths import artifact_root
import verification_plan

ROOT = Path(__file__).resolve().parent.parent
GO_DIR = ROOT / "lycaon"
SNIB_MODULE = "github.com/paintedwolf-ai/snib"
PROFILE_HEADER = re.compile(r"^mode:\s*(set|count|atomic)\s*$")
PROFILE_LINE = re.compile(r"^(.+):(\d+\.\d+),(\d+\.\d+)\s+(\d+)\s+(\d+)$")


def go_linked(packages, tested):
    """Packages linked by the test binaries of `tested`: themselves, test imports, and transitive production imports."""
    reached, frontier = set(), set(tested)
    for path in tested:
        frontier |= packages.get(path, {}).get("test_imports", set())
    while frontier:
        reached |= frontier
        frontier = {dep for path in frontier for dep in packages.get(path, {}).get("imports", set())} - reached
    return reached


def _contract_prefixes(recipe, module):
    prefixes = []
    for pattern in recipe.get("packages", []):
        cleaned = pattern.removeprefix("./").removesuffix("/...").rstrip("/")
        prefixes.append(f"{module}/{cleaned}" if cleaned else module)
    return tuple(prefixes)


def _matches_contract_scope(import_path, prefixes, exclude_re):
    if exclude_re is not None and exclude_re.search(import_path):
        return False
    return any(import_path == prefix or import_path.startswith(prefix + "/") for prefix in prefixes)


def _links_snib(linked):
    return any(dep == SNIB_MODULE or dep.startswith(SNIB_MODULE + "/") for dep in linked)


def snib_contract_binaries(packages, *, plan=None, module=None):
    """Tested contract binaries (from verification-plan.json) that link github.com/paintedwolf-ai/snib."""
    catalog = plan if plan is not None else verification_plan.catalog()
    mod = module or verification_plan.module_path()
    recipe = catalog["go"]["test:contract"]
    prefixes = _contract_prefixes(recipe, mod)
    exclude_re = re.compile(recipe["exclude"]) if recipe.get("exclude") else None
    binaries = []
    for path, info in sorted(packages.items()):
        if not info.get("tested"):
            continue
        if not _matches_contract_scope(path, prefixes, exclude_re):
            continue
        if _links_snib(go_linked(packages, {path})):
            binaries.append(path)
    return binaries


def select_snib_binaries_for_targets(packages, targets, *, plan=None, module=None):
    """Select only Snib test binaries that link at least one target, and return (binaries, linked_targets)."""
    target_set = set(targets)
    if not target_set:
        return [], set()
    selected = []
    covered_targets = set()
    for binary in snib_contract_binaries(packages, plan=plan, module=module):
        linked = go_linked(packages, {binary}) & target_set
        if linked:
            selected.append(binary)
            covered_targets |= linked
    return selected, covered_targets


def parse_coverprofile(path):
    """Parse a Go coverprofile into (mode, blocks) keyed by (file, start, end) -> (statements, count)."""
    profile = Path(path)
    if not profile.is_file():
        raise ValueError(f"missing coverage profile: {profile}")
    lines = profile.read_text(encoding="utf-8").splitlines()
    if not lines:
        raise ValueError(f"empty coverage profile: {profile}")
    header = PROFILE_HEADER.match(lines[0])
    if not header:
        raise ValueError(f"invalid coverage profile header in {profile}: {lines[0]!r}")
    mode = header.group(1)
    blocks = {}
    for line_no, line in enumerate(lines[1:], start=2):
        if not line.strip():
            continue
        match = PROFILE_LINE.match(line)
        if not match:
            raise ValueError(f"malformed coverage profile line {line_no} in {profile}: {line!r}")
        file_path, start, end, stmts_s, count_s = match.groups()
        stmts = int(stmts_s)
        count = int(count_s)
        key = (file_path, start, end)
        previous = blocks.get(key)
        if previous is not None:
            if previous[0] != stmts:
                raise ValueError(f"conflicting statement count for {file_path}:{start},{end}: {previous[0]} vs {stmts}")
            blocks[key] = (stmts, previous[1] + count)
        else:
            blocks[key] = (stmts, count)
    return mode, blocks


def _package_of(file_path):
    if "/" not in file_path:
        return file_path
    return file_path.rsplit("/", 1)[0]


def _summarize_packages(baseline_blocks, merged_blocks):
    by_pkg = {}
    for (file_path, _start, _end), (stmts, count) in baseline_blocks.items():
        pkg = _package_of(file_path)
        entry = by_pkg.setdefault(pkg, {"total": 0, "baseline_covered": 0, "merged_covered": 0})
        entry["total"] += stmts
        if count > 0:
            entry["baseline_covered"] += stmts
    for (file_path, _start, _end), (stmts, count) in merged_blocks.items():
        pkg = _package_of(file_path)
        entry = by_pkg.setdefault(pkg, {"total": 0, "baseline_covered": 0, "merged_covered": 0})
        if count > 0:
            entry["merged_covered"] += stmts
    for entry in by_pkg.values():
        total = entry["total"]
        entry["snib_delta"] = entry["merged_covered"] - entry["baseline_covered"]
        entry["baseline_percent"] = round((100.0 * entry["baseline_covered"] / total), 2) if total else 0.0
        entry["merged_percent"] = round((100.0 * entry["merged_covered"] / total), 2) if total else 0.0
    return by_pkg


def merge_coverprofiles(baseline_path, supplement_paths, output_path, *, restrict_to_baseline_packages=False):
    """Merge baseline and supplement Go coverprofiles by source block, retaining zero-hit blocks."""
    base_mode, baseline_blocks = parse_coverprofile(baseline_path)
    if not baseline_blocks:
        raise ValueError(f"baseline coverage profile has no blocks: {baseline_path}")
    baseline_packages = {_package_of(file_path) for file_path, _, _ in baseline_blocks}
    merged = dict(baseline_blocks)
    for supp_path in supplement_paths:
        supp_mode, supp_blocks = parse_coverprofile(supp_path)
        if supp_mode != base_mode:
            raise ValueError(f"conflicting coverage modes: baseline {base_mode!r} vs {supp_path} {supp_mode!r}")
        for key, (stmts, count) in supp_blocks.items():
            if restrict_to_baseline_packages and _package_of(key[0]) not in baseline_packages:
                continue
            existing = merged.get(key)
            if existing is not None:
                if existing[0] != stmts:
                    raise ValueError(f"conflicting statement count for {key[0]}:{key[1]},{key[2]}: "
                                     f"{existing[0]} vs {stmts}")
                merged[key] = (stmts, existing[1] + count)
            else:
                merged[key] = (stmts, count)

    out = Path(output_path)
    temp = out.with_name(f".{out.name}.{os.getpid()}.tmp")
    try:
        with temp.open("w", encoding="utf-8") as stream:
            stream.write(f"mode: {base_mode}\n")
            for (file_path, start, end), (stmts, count) in sorted(merged.items()):
                stream.write(f"{file_path}:{start},{end} {stmts} {count}\n")
        os.replace(temp, out)
    except BaseException:
        temp.unlink(missing_ok=True)
        raise

    base_total = sum(stmts for stmts, _ in baseline_blocks.values())
    base_covered = sum(stmts for stmts, count in baseline_blocks.values() if count > 0)
    merged_total = sum(stmts for stmts, _ in merged.values())
    merged_covered = sum(stmts for stmts, count in merged.values() if count > 0)
    return {
        "mode": base_mode,
        "baseline_total": base_total,
        "baseline_covered": base_covered,
        "baseline_percent": round((100.0 * base_covered / base_total), 2) if base_total else 0.0,
        "merged_total": merged_total,
        "merged_covered": merged_covered,
        "merged_percent": round((100.0 * merged_covered / merged_total), 2) if merged_total else 0.0,
        "snib_incremental_statements": merged_covered - base_covered,
        "packages": _summarize_packages(baseline_blocks, merged),
    }


def _go_packages():
    fields = ("{{.ImportPath}}\t{{.Dir}}\t{{join .Imports \" \"}}\t{{join .TestImports \" \"}} {{join .XTestImports \" \"}}"
              "\t{{len .TestGoFiles}} {{len .XTestGoFiles}}")
    listing = subprocess.run(["go", "list", "-e", "-f", fields, "./..."], cwd=GO_DIR, capture_output=True, text=True,
                             check=True)
    packages = {}
    for row in listing.stdout.splitlines():
        path, directory, imports, test_imports, tests = row.split("\t")
        packages[path] = {
            "dir": Path(directory).resolve().relative_to(ROOT).as_posix(),
            "imports": set(imports.split()),
            "test_imports": set(test_imports.split()),
            "tested": sum(map(int, tests.split())) > 0,
        }
    return packages


def _children_profile(directory, out):
    if not any(directory.glob("covcounters.*")):
        return None
    out.unlink(missing_ok=True)
    converted = subprocess.run(["go", "tool", "covdata", "textfmt", f"-i={directory}", f"-o={out}"],
                               cwd=GO_DIR, capture_output=True, text=True)
    if converted.returncode != 0 or not out.is_file():
        raise RuntimeError(f"child Go coverage conversion failed ({converted.returncode}): {converted.stderr.strip()}")
    return out


def measure_internal(baseline_path, output_path, *, name="check:coverage", summary_json=None):
    """Run linked Snib invariant binaries against internal/* targets and merge into baseline."""
    module = verification_plan.module_path()
    packages = _go_packages()
    internal_prefix = f"{module}/internal/"
    internal_targets = {pkg for pkg in packages if pkg == f"{module}/internal" or pkg.startswith(internal_prefix)}
    binaries, coverpkg = select_snib_binaries_for_targets(packages, internal_targets, module=module)
    if not binaries or not coverpkg:
        summary = merge_coverprofiles(baseline_path, [], output_path, restrict_to_baseline_packages=True)
        summary["snib_binaries"] = []
        summary["linked_targets"] = []
        if summary_json:
            Path(summary_json).write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
        return summary

    coverage = artifact_root(ROOT) / "coverage"
    coverage.mkdir(parents=True, exist_ok=True)
    directory = Path(tempfile.mkdtemp(prefix="snib-internal-", dir=coverage))
    try:
        snib_profile = directory / "snib.out"
        children = directory / "children"
        children.mkdir()
        env = {**os.environ, "PW_GO_CHILD_COVERDIR": str(children)}
        cmd = [
            "bash",
            str(ROOT / "scripts" / "go-test-digest.sh"),
            "--name",
            name,
            "--",
            "-count=1",
            "-covermode=atomic",
            f"-coverpkg={','.join(sorted(coverpkg))}",
            f"-coverprofile={snib_profile}",
            *sorted(binaries),
        ]
        code = subprocess.call(cmd, cwd=GO_DIR, env=env)
        if code != 0:
            raise RuntimeError(f"Snib invariant coverage run failed with exit code {code}")
        supplements = [snib_profile]
        child_out = _children_profile(children, directory / "children.out")
        if child_out is not None:
            supplements.append(child_out)
        summary = merge_coverprofiles(baseline_path, supplements, output_path, restrict_to_baseline_packages=True)
        summary["snib_binaries"] = sorted(binaries)
        summary["linked_targets"] = sorted(coverpkg)
        if summary_json:
            Path(summary_json).write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
        return summary
    finally:
        shutil.rmtree(directory, ignore_errors=True)


def main(arguments):
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    m = sub.add_parser("measure-internal", help="Measure linked Snib binaries and merge into internal/* baseline")
    m.add_argument("--baseline", required=True, help="Path to baseline ./internal/... coverprofile")
    m.add_argument("--output", required=True, help="Path to write merged coverprofile")
    m.add_argument("--name", default="check:coverage", help="Digest stage name")
    m.add_argument("--summary-json", default="", help="Optional JSON path for baseline vs Snib summary")

    mg = sub.add_parser("merge", help="Merge coverprofiles by source block")
    mg.add_argument("--baseline", required=True)
    mg.add_argument("--output", required=True)
    mg.add_argument("--restrict-to-baseline-packages", action="store_true")
    mg.add_argument("supplements", nargs="*")

    args = parser.parse_args(arguments)
    try:
        if args.command == "measure-internal":
            summary = measure_internal(args.baseline, args.output, name=args.name,
                                       summary_json=args.summary_json or None)
            gained = [pkg for pkg, info in sorted(summary["packages"].items()) if info["snib_delta"] > 0]
            print(f"snib-coverage: baseline {summary['baseline_covered']}/{summary['baseline_total']} "
                  f"({summary['baseline_percent']:.2f}%), "
                  f"+{summary['snib_incremental_statements']} statements from {len(summary['snib_binaries'])} "
                  f"Snib binary(s) across {len(gained)} package(s) -> "
                  f"{summary['merged_covered']}/{summary['merged_total']} ({summary['merged_percent']:.2f}%)")
            return 0
        summary = merge_coverprofiles(args.baseline, args.supplements, args.output,
                                      restrict_to_baseline_packages=args.restrict_to_baseline_packages)
        print(json.dumps(summary, sort_keys=True))
        return 0
    except (ValueError, RuntimeError, OSError) as error:
        print(f"snib-coverage: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
