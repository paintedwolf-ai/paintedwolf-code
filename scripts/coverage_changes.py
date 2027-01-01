"""Coverage of the statements a change adds or modifies.

`go` measures each changed package with its own short tests, then measures a
package that falls short again with the short tests that transitively reach it,
crediting coverage across them. Portable Python can add evidence from tests
that require its pinned engine and guest image. `den` runs the Vitest tests related to the
changed files and measures those files. `python` runs each declared Python
suite whose tree holds a changed script under coverage.py, subprocesses
included. A unit (a Go package, a Den or Python file) fails when more than `grace` of its changed statements are uncovered and fewer
than `percent` of them are covered (scripts/coverage-policy.json). Code a
change does not touch never fails; low package coverage is reported as a
notice for the packages a change touches.
"""

import argparse
from contextlib import nullcontext
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

from artifact_paths import artifact_root
import change_report
from change_report import Finding
from ci_policy.impact import matched_areas, script_change
import coverage_policy
import python_coverage
from verification_lifecycle import snib_coverage
from toolchain import python_tools
import verification_plan

ROOT = Path(__file__).resolve().parent.parent
GO_DIR = ROOT / "lycaon"
GENERATED_GO = re.compile(r"^// Code generated .* DO NOT EDIT\.$", re.M)
FUNCTION = re.compile(r"^func .*\{", re.M)
DEN_SOURCE = re.compile(r"^lycaon-den/src/.+\.tsx?$")
DEN_EXCLUDED = re.compile(r"(\.d\.ts$|\.generated\.|/mocks/)")
NATIVE_WEA_SOURCES = {
    "scripts/coordinator-benchmark/wea/tb03_tb04_sidecar_runner.py": "workers",
    "scripts/coordinator-benchmark/wea/tb07_approvals.py": "approvals",
    "scripts/coordinator-benchmark/wea/tb07_sidecar_runner.py": "approvals",
}


class Unit:
    """Changed statements of one gated unit and where the uncovered ones are."""

    def __init__(self, name):
        self.name = name
        self.statements = 0
        self.uncovered = 0
        self.gaps = {}  # path → uncovered changed line numbers

    def add(self, path, first, last, statements, covered, changed):
        self.statements += statements
        if not covered:
            self.uncovered += statements
            self.gaps.setdefault(path, set()).update(line for line in range(first, last + 1) if line in changed)

    def percent(self):
        return 100 * (self.statements - self.uncovered) / self.statements if self.statements else 100.0


def judge(area, units, floor):
    """Findings for gated units: errors past the floor, notices for other gaps."""
    findings, failed = [], False
    for unit in sorted(units.values(), key=lambda u: u.name):
        if not unit.statements:
            continue
        summary = (f"{unit.name}: {unit.statements - unit.uncovered} of {unit.statements} changed statements "
                   f"covered ({unit.percent():.0f}%)")
        fails = unit.uncovered > floor["grace"] and unit.percent() < floor["percent"]
        if fails:
            failed = True
            findings.append(Finding("error", area, f"{summary}, below {floor['percent']}% with more than "
                                    f"{floor['grace']} uncovered; test the changed behavior"))
        elif unit.uncovered:
            findings.append(Finding("info", area, summary))
        level = "error" if fails else "notice"
        for path, lines in sorted(unit.gaps.items()):
            for first, last in change_report.ranges(lines):
                findings.append(Finding(level, area, "changed lines not covered by tests", path, first, last))
    return findings, failed


# Go

def exempt_packages(packages=None, module=None, tiers=None):
    return coverage_policy.exempt_packages(
        GO_DIR,
        module or verification_plan.module_path(),
        packages=packages,
        excluded_tiers=tiers,
    )


def go_packages():
    fields = ("{{.ImportPath}}\t{{.Dir}}\t{{join .Imports \" \"}}\t{{join .TestImports \" \"}} {{join .XTestImports \" \"}}"
              "\t{{len .TestGoFiles}} {{len .XTestGoFiles}}\t{{len .GoFiles}} {{len .CgoFiles}}\t{{join .IgnoredGoFiles \" \"}}")
    listing = subprocess.run(["go", "list", "-e", "-f", fields, "./..."], cwd=GO_DIR, capture_output=True, text=True, check=True)
    packages = {}
    for row in listing.stdout.splitlines():
        path, directory, imports, test_imports, tests, sources, ignored = row.split("\t")
        ignored_non_test = any(not name.endswith("_test.go") for name in ignored.split() if name.endswith(".go"))
        packages[path] = {"dir": Path(directory).resolve().relative_to(ROOT).as_posix(),
                          "imports": set(imports.split()), "test_imports": set(test_imports.split()),
                          "tested": sum(map(int, tests.split())) > 0,
                          "has_go_sources": sum(map(int, sources.split())) > 0 or ignored_non_test}
    return packages


def go_test_importers(packages, targets, tiers):
    """Follow production dependencies; test-only edges terminate at their test binary."""
    reached = set(targets)
    while True:
        expanded = reached | {path for path, info in packages.items() if info["imports"] & reached}
        if expanded == reached:
            break
        reached = expanded
    return {path for path, info in packages.items() if info["tested"] and not tiers.search(path)
            and (path in reached or info["test_imports"] & reached)}


def go_linked(packages, tested):
    """The packages the tested packages' test binaries link: themselves, their test imports and
    every production import below those. go test warns about, and the digest refuses, a coverage
    pattern no tested package depends on."""
    return snib_coverage.go_linked(packages, tested)


def go_changed_files(scope):
    out = []
    for path in scope.paths:
        file = ROOT / path
        if not path.startswith("lycaon/") or not path.endswith(".go") or path.endswith("_test.go") or not file.is_file():
            continue
        if GENERATED_GO.search(file.read_text(errors="replace")[:2048]):
            continue
        out.append(path)
    return out


def read_go_profile(profile, module):
    """Blocks by file: (start coordinate, end coordinate, statements, covered).

    Delegates to snib_coverage.parse_coverprofile so missing, empty, malformed,
    or conflicting statement counts at identical coordinates fail loudly."""
    _mode, raw_blocks = snib_coverage.parse_coverprofile(profile)
    by_file = {}
    for (name, start, end), (statements, count) in raw_blocks.items():
        path = "lycaon" + name[len(module):] if name.startswith(module) else name
        by_file.setdefault(path, []).append((start, end, statements, count > 0))
    return by_file


def merge_go_blocks(first, second):
    """A successful later test binary cannot erase an earlier covered block.

    Keys by (start, end) and fails on conflicting statement counts at identical coordinates."""
    merged = {}
    for profile in (first, second):
        for path, rows in profile.items():
            blocks = merged.setdefault(path, {})
            for start, end, statements, covered in rows:
                coord = (start, end)
                existing = blocks.get(coord)
                if existing is not None:
                    if existing[0] != statements:
                        raise ValueError(f"conflicting statement count for {path}:{start},{end}: "
                                         f"{existing[0]} vs {statements}")
                    blocks[coord] = (statements, existing[1] or covered)
                else:
                    blocks[coord] = (statements, covered)
    return {path: [(start, end, statements, covered) for (start, end), (statements, covered) in blocks.items()]
            for path, blocks in merged.items()}


def largest_tests_first(tested, module):
    """Order packages by the size of their test sources, so a long package does not start last and run alone."""
    def size(package):
        directory = GO_DIR / package.removeprefix(module).lstrip("/")
        return sum(path.stat().st_size for path in directory.glob("*_test.go"))
    return sorted(tested, key=lambda package: (-size(package), package))


def measure_go(name, coverpkg, tested, module, *, selection=(), extra_env=None, final=False, require_passed=False):
    """Run short tests with coverage across packages; None when tests fail.

    go test points GOCOVERDIR at a directory of its own that it never merges,
    so tests that run coverage builds of helpers send their counters to
    PW_GO_CHILD_COVERDIR, and those join the profile. Tests run uncached so
    every child runs."""
    coverage = artifact_root(ROOT) / "coverage"
    coverage.mkdir(parents=True, exist_ok=True)
    # Batches from one checkout measure concurrently, so each measurement writes its own directory.
    directory = Path(tempfile.mkdtemp(prefix=f"{name}-", dir=coverage))
    try:
        profile = directory / "profile.out"
        raw_log = directory / "go-test.json"
        children = directory / "children"
        children.mkdir()
        env = {**os.environ, **(extra_env or {}), "PW_GO_CHILD_COVERDIR": str(children)}
        if final:
            env["PW_TEST_NESTED_PACKAGES"] = json.dumps(sorted(tested))
        else:
            env.pop("PW_TEST_NESTED_PACKAGES", None)
        code = subprocess.call(["bash", str(ROOT / "scripts" / "go-test-digest.sh"), "--name", "coverage:changes",
                                "--raw", str(raw_log), "--",
                                "-count=1", "-covermode=atomic", f"-coverpkg={','.join(sorted(coverpkg))}",
                                f"-coverprofile={profile}", *selection, *largest_tests_first(tested, module)],
                               cwd=GO_DIR, env=env)
        if code != 0 or not profile.exists():
            return None
        if require_passed and not _has_passed_go_test(raw_log):
            print(f"coverage: required Go witness {name!r} ran zero passing tests", file=sys.stderr)
            return None
        blocks = read_go_profile(profile, module)
        child_profile = children_profile(children, directory / "children.out")
        return merge_go_blocks(blocks, read_go_profile(child_profile, module)) if child_profile else blocks
    finally:
        shutil.rmtree(directory, ignore_errors=True)


def _has_passed_go_test(raw_log: Path) -> bool:
    """Return True iff the go test -json log recorded at least one passed Test* function."""
    if not raw_log.is_file():
        return False
    with raw_log.open(encoding="utf-8", errors="replace") as stream:
        for line in stream:
            try:
                event = json.loads(line)
            except ValueError:
                continue
            if isinstance(event, dict) and event.get("Action") == "pass" and event.get("Test"):
                return True
    return False


PORTABLE_PYTHON_COVERAGE_PACKAGES = {
    "cmd/portable-python-artifact",
    "internal/portablepython",
    "internal/programtest",
    "internal/pythonadmission",
    "internal/pythoncatalog",
    "internal/pythondocuments",
    "internal/pythonevidence",
    "internal/pythonnative",
    "internal/pythonruntime",
    "internal/toolhost",
    "internal/tools/native",
    "internal/tools/native/literal",
    "internal/tools/projectpaths",
}
PORTABLE_PYTHON_COVERAGE_ROOT = "PW_PORTABLE_PYTHON_COVERAGE_ROOT"
PORTABLE_PYTHON_MANIFEST = GO_DIR / "config/runtime/portable-python/bundled-manifest.yaml"
PORTABLE_PYTHON_IMAGE_ENV = "PW_PORTABLE_PYTHON_IMAGE_DIR"
PORTABLE_PYTHON_ENGINE_ENV = "PW_PORTABLE_PYTHON_ENGINE_DIR"


def portable_python_coverage_runs(packages, targets, module):
    for name, witness in coverage_policy.portable_python_witnesses().items():
        if witness.get("when_targets") and not {f"{module}/{path}" for path in witness["when_targets"]} & targets:
            continue
        declared = {f"{module}/{path}" for path in witness["binaries"]}
        missing = sorted(declared - packages.keys())
        if missing:
            raise RuntimeError(f"required Portable Python witness {name!r} is missing package(s): {', '.join(missing)}")
        binaries = declared & packages.keys()
        covered = go_linked(packages, binaries) & targets
        if covered:
            yield name, binaries, covered, witness


def stage_portable_python_coverage(root, needs_git):
    env = {**os.environ, PORTABLE_PYTHON_IMAGE_ENV: "", PORTABLE_PYTHON_ENGINE_ENV: ""}
    stage = ["bash", str(ROOT / "scripts/portable-python/stage-bundled.sh"),
             "--manifest", str(PORTABLE_PYTHON_MANIFEST), "--root", str(root)]
    if subprocess.run(stage, cwd=ROOT, env=env).returncode:
        return False
    if not needs_git:
        return True
    git = ["bash", str(ROOT / "scripts/gitengine-fetch.sh")]
    return subprocess.run(git, cwd=ROOT, env={**env, "GITENGINE_DEST": str(root / "gitengine")}).returncode == 0


def provision_go(scope):
    names = {Path(path).parent.as_posix().removeprefix("lycaon/") for path in go_changed_files(scope)}
    if not PORTABLE_PYTHON_COVERAGE_PACKAGES & names:
        return 0
    prepared = os.environ.get(PORTABLE_PYTHON_COVERAGE_ROOT)
    if not prepared:
        print(f"set {PORTABLE_PYTHON_COVERAGE_ROOT} to the prepared bundle directory", file=sys.stderr)
        return 2
    return int(not stage_portable_python_coverage(Path(prepared), needs_git=True))


def has_portable_python_runs(packages, targets, module):
    return bool(PORTABLE_PYTHON_COVERAGE_PACKAGES & {package.removeprefix(module + "/") for package in targets}
                and any(portable_python_coverage_runs(packages, targets, module)))


def measure_portable_python_go(packages, targets, module):
    """Measure the existing native and installed witnesses with the release-pinned pair."""
    if not PORTABLE_PYTHON_COVERAGE_PACKAGES & {package.removeprefix(module + "/") for package in targets}:
        return {}
    runs = list(portable_python_coverage_runs(packages, targets, module))
    if not runs:
        return {}
    prepared = os.environ.get(PORTABLE_PYTHON_COVERAGE_ROOT)
    stage = nullcontext(prepared) if prepared else tempfile.TemporaryDirectory(
        prefix="portable-python-coverage-", dir=artifact_root(ROOT))
    with stage as directory:
        root = Path(directory)
        if prepared:
            verify = ["go", "-C", str(GO_DIR), "run", "./cmd/portable-python-artifact", "-mode", "verify-bundle",
                      "-manifest", str(PORTABLE_PYTHON_MANIFEST), "-root", str(root)]
            if subprocess.run(verify, cwd=ROOT).returncode:
                return None
        elif not stage_portable_python_coverage(root, any(witness.get("git") for *_, witness in runs)):
            return None
        env = {"LYCAON_ENGINE_ROOT": directory, "PW_QUAL_ENGINE_ROOT": directory, "PW_REQUIRE_NATIVE_QUAL": "1",
               PORTABLE_PYTHON_IMAGE_ENV: "", PORTABLE_PYTHON_ENGINE_ENV: ""}
        blocks = {}
        for index, (name, binaries, covered, witness) in enumerate(runs):
            if witness.get("image"):
                runtime_env = {PORTABLE_PYTHON_IMAGE_ENV: str(root / "portable-python/image"),
                               PORTABLE_PYTHON_ENGINE_ENV: str(root / "portable-python/engine")}
            else:
                runtime_env = {}
            native = measure_go(f"changes-go-portable-python-{name}", covered, binaries, module,
                                selection=("-run", witness["tests"]), extra_env={**env, **runtime_env},
                                final=index == len(runs) - 1, require_passed=True)
            if native is None:
                return None
            blocks = merge_go_blocks(blocks, native)
        return blocks


def children_profile(directory, out):
    """The counters child processes wrote, as a text profile; None when none did."""
    if not any(directory.glob("covcounters.*")):
        return None
    out.unlink(missing_ok=True)
    converted = subprocess.run(["go", "tool", "covdata", "textfmt", f"-i={directory}", f"-o={out}"],
                               cwd=GO_DIR, capture_output=True, text=True)
    if converted.returncode != 0:
        raise RuntimeError(f"child Go coverage conversion failed ({converted.returncode}): {converted.stderr.strip()}")
    if not out.is_file():
        raise RuntimeError("child Go coverage conversion produced no profile")
    return out


def go_units(touched, blocks, lines, module):
    units = {}
    for package, files in touched.items():
        unit = units.setdefault(package, Unit(package.removeprefix(module + "/")))
        for path in files:
            for start, end, statements, covered in blocks.get(path, []):
                first, last = int(start.split(".")[0]), int(end.split(".")[0])
                if any(line in lines.get(path, ()) for line in range(first, last + 1)):
                    unit.add(path, first, last, statements, covered, lines[path])
    return units


def go_touched(changed, packages, tiers, *, module=None, exempt=None):
    """Production units eligible for changed coverage, shared with ready test partitioning."""
    by_dir = {info["dir"]: path for path, info in packages.items()}
    if exempt is None:
        exempt = exempt_packages(packages=packages, module=module, tiers=tiers)
    touched = {}
    for path in changed:
        package = by_dir.get(Path(path).parent.as_posix())
        if package is None or tiers.search(package) or package in exempt:
            continue
        touched.setdefault(package, []).append(path)
    return touched


def write_continuation(path, blocks, own):
    """Atomically hand off first-pass coverage so the follow-up run gets a fresh reservation."""
    target = Path(path)
    temp = target.with_name(f".{target.name}.{os.getpid()}.tmp")
    try:
        temp.write_text(json.dumps({"blocks": blocks, "own": sorted(own)}), encoding="utf-8")
        os.replace(temp, target)
    except BaseException:
        temp.unlink(missing_ok=True)
        raise


def run_go(scope):
    floor = coverage_policy.changed("go")
    package_floor = coverage_policy.percentage(coverage_policy.get("go.package"))
    tiers = re.compile(verification_plan.catalog()["go"]["test:short"]["exclude"])
    changed = go_changed_files(scope)
    if not changed:
        return [], False, "no changed Go source"
    module = verification_plan.module_path()
    packages = go_packages()
    touched = go_touched(changed, packages, tiers)
    if not touched:
        return [], False, "changed Go source is exempt or outside measured packages"

    def importers(targets):
        return go_test_importers(packages, targets, tiers)

    snib_binaries_all, _ = snib_coverage.select_snib_binaries_for_targets(packages, set(touched), module=module)
    snib_linked_all = go_linked(packages, snib_binaries_all) if snib_binaries_all else set()

    findings = []
    for package in sorted(touched):
        if packages[package]["tested"] or importers({package}) or package in snib_linked_all:
            continue
        # Declarations alone carry no statements; changed functions need a test that reaches them.
        files = [path for path in touched.pop(package) if FUNCTION.search((ROOT / path).read_text(errors="replace"))]
        if files:
            findings.append(Finding("error", "go", f"{package.removeprefix(module + '/')}: changed functions, and no "
                                    "test in the package or a package importing it", files[0]))
    measured = f"{len(touched)} changed package(s)"
    if not touched:
        return findings, bool(findings), measured
    lines = change_report.changed_lines(ROOT, scope.base, changed)
    # Packages are measured by their own tests first; one that falls short is
    # measured again with the external short test binaries that reach it.
    continue_state = os.environ.get("PW_TEST_STAGE_CONTINUE_STATE")
    continuation_out = os.environ.get("PW_TEST_STAGE_CONTINUATION")
    snib_binaries, snib_coverpkg = snib_coverage.select_snib_binaries_for_targets(packages, set(touched), module=module)
    if continue_state:
        state = json.loads(Path(continue_state).read_text(encoding="utf-8"))
        blocks = {path: [tuple(row) for row in rows] for path, rows in state["blocks"].items()}
        own = set(state["own"])
    else:
        own = {package for package in touched if packages[package]["tested"]}
        own_final = (bool(continuation_out)
                     or (not (importers(set(touched)) - own)
                         and not has_portable_python_runs(packages, set(touched), module)
                         and not snib_binaries))
        blocks = measure_go("changes-go", set(touched) & go_linked(packages, own), own, module, final=own_final) if own else {}
        if blocks is None:
            return [Finding("error", "go", "tests failed, so changed coverage was not measured; fix the tests above")], True, measured
    units = go_units(touched, blocks, lines, module)
    short = {p for p, unit in units.items() if unit.uncovered > floor["grace"] and unit.percent() < floor["percent"]}
    short |= set(touched) - own
    wider_tested = importers(short) - own if short else set()
    if not continue_state and own and continuation_out and (
            wider_tested or has_portable_python_runs(packages, short, module) or snib_binaries):
        write_continuation(continuation_out, blocks, own)
        follow_up = ("importing packages" if wider_tested
                     else "Portable Python witness tests" if has_portable_python_runs(packages, short, module)
                     else "Snib invariant tests")
        print(f"Changed coverage (Go): own package tests finished; running {follow_up} next",
              flush=True)
        return None, False, None
    if wider_tested:
        wider = measure_go("changes-go-importers", short & go_linked(packages, wider_tested), wider_tested, module,
                           final=not has_portable_python_runs(packages, short, module) and not snib_binaries)
        if wider is None:
            return [Finding("error", "go", "tests failed, so changed coverage was not measured; fix the tests above")], True, measured
        blocks = merge_go_blocks(blocks, wider)
        units = go_units(touched, blocks, lines, module)
    short = {p for p, unit in units.items() if unit.uncovered > floor["grace"] and unit.percent() < floor["percent"]}
    native = measure_portable_python_go(packages, short, module)
    if native is None:
        return [Finding("error", "go", "Portable Python coverage could not stage the pinned pair or run its tests")], True, measured
    blocks = merge_go_blocks(blocks, native)
    baseline_units = go_units(touched, blocks, lines, module)
    if snib_binaries and snib_coverpkg:
        snib_blocks = measure_go("changes-go-snib", snib_coverpkg, snib_binaries, module, final=True)
        if snib_blocks is None:
            return [Finding("error", "go", "Snib invariant tests failed, so changed coverage was not measured; fix the tests above")], True, measured
        blocks = merge_go_blocks(blocks, snib_blocks)
    units = go_units(touched, blocks, lines, module)
    snib_delta = 0
    for package in sorted(touched):
        base_cov = baseline_units[package].statements - baseline_units[package].uncovered
        merged_cov = units[package].statements - units[package].uncovered
        delta = merged_cov - base_cov
        if delta > 0:
            snib_delta += delta
            findings.append(Finding("info", "go",
                                    f"{units[package].name}: Snib invariant tests added +{delta} covered changed "
                                    f"statement(s) (baseline {base_cov}/{baseline_units[package].statements} -> "
                                    f"{merged_cov}/{units[package].statements})"))
    if snib_binaries:
        measured = f"{measured} (+{snib_delta} Snib-executed statements via {len(snib_binaries)} binary(s))"
    for package in sorted(touched):
        rows = [row for path, file_rows in blocks.items() if Path(path).parent.as_posix() == packages[package]["dir"]
                for row in file_rows]
        total = sum(row[2] for row in rows)
        covered = sum(row[2] for row in rows if row[3])
        if total and coverage_policy.percentage(f"{100 * covered / total:.2f}") < package_floor:
            findings.append(Finding("notice", "go", f"{units[package].name}: package at {100 * covered / total:.1f}% "
                                    f"(floor {package_floor}%); this change touched it"))
    judged, failed = judge("go", units, floor)
    return judged + findings, failed or any(f.level == "error" for f in findings), measured


# Den

def run_den(scope):
    floor = coverage_policy.changed("den")
    changed = [p for p in scope.paths if DEN_SOURCE.match(p) and not DEN_EXCLUDED.search(p)
               and not coverage_policy.is_test_code(Path(p)) and (ROOT / p).is_file()]
    reports = artifact_root(ROOT) / "coverage" / "changes-den"
    shutil.rmtree(reports, ignore_errors=True)
    include = [f"--coverage.include={Path(p).relative_to('lycaon-den').as_posix()}" for p in changed]
    arguments = (["--coverage", "--coverage.reporter=json",
                  f"--coverage.reportsDirectory={reports}", *include] if changed else [])
    code = subprocess.call(["bash", str(ROOT / "scripts" / "vitest-digest.sh"),
                            "--name", "den:coverage:changes", "--", *arguments], cwd=ROOT)
    if not changed:
        findings = [Finding("error", "den", "frontend tests failed; inspect the digest")] if code else []
        return findings, bool(code), "complete frontend tests; no changed source to measure"
    result = reports / "coverage-final.json"
    if code != 0 or not result.exists():
        return [Finding("error", "den", "tests failed, so changed coverage was not measured; fix the tests above")], True, \
            f"{len(changed)} changed file(s)"
    coverage = {Path(name).resolve(): data for name, data in json.loads(result.read_text()).items()}
    lines = change_report.changed_lines(ROOT, scope.base, changed)
    units = {}
    findings = []
    for path in changed:
        unit = units.setdefault(path, Unit(path.removeprefix("lycaon-den/")))
        data = coverage.get((ROOT / path).resolve())
        if data is None:
            findings.append(Finding("notice", "den", f"{unit.name}: no statements measured", path))
            continue
        for key, span in data["statementMap"].items():
            first, last = span["start"]["line"], span["end"]["line"]
            if any(line in lines.get(path, ()) for line in range(first, last + 1)):
                unit.add(path, first, last, 1, data["s"][key] > 0, lines[path])
    judged, failed = judge("den", units, floor)
    return judged + findings, failed, f"{len(changed)} changed file(s)"


# Python

def native_wea_selection(changed):
    return sorted({NATIVE_WEA_SOURCES[path] for path in changed if path in NATIVE_WEA_SOURCES})


def prepare_native_wea(scope):
    if not native_wea_selection(python_coverage.sources(ROOT, scope.paths)):
        return
    location = os.environ.get("PW_WEA_COVERAGE_STATE", "")
    if not Path(location).is_absolute():
        raise RuntimeError("native WEA preparation needs an absolute PW_WEA_COVERAGE_STATE")
    if change_report.git(ROOT, "status", "--porcelain").stdout:
        raise RuntimeError("native WEA artifacts must be prepared from a clean source checkout")
    runtime = Path(location) / "runtime"
    receipt = runtime / "coverage-inputs.json"
    receipt.unlink(missing_ok=True)
    subprocess.run(["bash", str(ROOT / "scripts/e2e-sidecar-build.sh"), "--engine-only"], cwd=ROOT,
                   env={**os.environ, "LYCAON_E2E_STATE_DIR": location}, check=True)
    with (runtime / "pw-document-core").open("rb") as document_core:
        document_sha256 = hashlib.file_digest(document_core, "sha256").hexdigest()
    source = change_report.git(ROOT, "rev-parse", "HEAD").stdout.strip()
    receipt.write_text(json.dumps({"source": source, "document_core_sha256": document_sha256}), encoding="utf-8")


def run_python(scope):
    floor = coverage_policy.changed("python")
    suites = coverage_policy.python_suites()
    changed = python_coverage.sources(ROOT, scope.paths)
    test_suites = python_coverage.suites_for_tests(ROOT, scope.paths, suites)
    if not changed:
        if scope.paths and not script_change(scope.paths) and not test_suites:
            return [], False, "no change to scripts, workflows, packaging or the task runner"
        # A commit with no change to measure, as nightly verifies, runs every declared suite; a change to
        # what a suite reads or to any test file runs the suites that reach or discover it.
        touched = matched_areas(scope.paths)
        selected = suites if not scope.paths else {
            **{name: suite for name, suite in suites.items() if touched.intersection(suite.get("areas", []))},
            **test_suites,
        }
        if not selected:
            return [], False, "no changed scripts Python"
        failed = python_coverage.run(ROOT, selected)
        findings = [Finding("error", "python", f"{name} failed; inspect the unittest output") for name in failed]
        measured = ", ".join(sorted(selected)) if scope.paths else "every declared script suite"
        return findings, bool(failed), f"{measured}; no changed source to measure"
    measured = f"{len(changed)} changed file(s)"
    measurements = python_coverage.measure(ROOT, changed, suites,
                                           artifact_root(ROOT) / "coverage" / "changes-python",
                                           suite_env={"PW_WEA_COVERAGE_SELECTION": ",".join(native_wea_selection(changed))},
                                           extra_suites=test_suites)
    if measurements is None:
        return [Finding("error", "python", "tests failed, so changed coverage was not measured; fix the tests above")], \
            True, measured
    lines = change_report.changed_lines(ROOT, scope.base, changed)
    units, findings = {}, []
    for path in changed:
        unit = units.setdefault(path, Unit(path.removeprefix("scripts/")))
        measurement = measurements[path]
        if isinstance(measurement, Exception):
            findings.append(Finding("error", "python", f"{unit.name}: statements could not be read: {measurement}", path))
            continue
        for statement_lines, covered in measurement.changed(lines.get(path, ())):
            unit.add(path, min(statement_lines), max(statement_lines), 1, covered, statement_lines)
    judged, failed = judge("python", units, floor)
    return judged + findings, failed or bool(findings), measured


LANGUAGES = {"go": ("Changed coverage (Go)", run_go), "den": ("Changed coverage (Den)", run_den),
             "python": ("Changed coverage (Python)", run_python)}


def main(arguments):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("language", choices=sorted(LANGUAGES))
    parser.add_argument("--provision", action="store_true",
                        help="prepare pinned dependencies for the Go or Python coverage gate, then exit")
    parser.add_argument("--prepare-native-wea", action="store_true",
                        help="prepare an exact sidecar for changed native WEA coverage, then exit")
    options = parser.parse_args(arguments)
    if options.prepare_native_wea and (options.language != "python" or options.provision):
        parser.error("--prepare-native-wea applies only to Python measurement")
    if options.provision and options.language == "den":
        parser.error("--provision applies to go and python")
    if options.provision and options.language == "python":
        for requirements, python in python_coverage.provision_targets(ROOT, coverage_policy.python_suites()):
            python_tools.provision(requirements, python=python)
        return 0
    title, run = LANGUAGES[options.language]
    scope = change_report.resolve(ROOT)
    if scope is None:
        change_report.emit(ROOT, title, "no main branch is reachable, so there is no change to measure", [], False)
        return 2 if os.environ.get("GITHUB_ACTIONS") == "true" else 0
    if options.provision:
        return provision_go(scope)
    if options.prepare_native_wea:
        prepare_native_wea(scope)
        return 0
    findings, failed, measured = run(scope)
    if findings is None:
        return 0
    change_report.emit(ROOT, title, f"{scope.describe()}; {measured}", findings, failed)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
