"""Conservative change scope shared by pull requests and merge groups.

Files in a Go package's tree, CI tooling, and documentation prose are narrowed.
Generated contracts, configuration, dependencies, build inputs, and unknown paths
widen the gate. Test imports participate in reverse reachability; repository contracts
and smoke tests run unconditionally. The machinery's Go tests run when what they import
changes or when CI tooling changes. The change areas paths select, and the machinery tests,
are declared in the verification plan's `impact` section.
"""

from fnmatch import fnmatchcase
import json
import os
from pathlib import Path
import re
from typing import TypedDict
import subprocess

from ci_policy.native_impact import dependencies as native_dependencies
from verification_plan import catalog

ROOT = Path(__file__).resolve().parents[2]
SHARED = (".github/", "scripts/", "dependencies/", "schemas/", "docs/openapi", "lycaon/vulndb",
          # Pins of the bundled Git and scanner engines that every lane runs.
          "lycaon/config/gitengine/", "lycaon/config/runtime/scanners/bundled-manifest.yaml")
# CI's own logic and tests: no product test reads them, and the runner lane and machinery tests check them.
TOOLING = (".github/workflows/", "scripts/ci_policy/", "scripts/verification_tests/")
# These decide how the lanes themselves run, so a change must exercise every lane.
TOOLING_EXCEPTIONS = {".github/workflows/ci.yml", ".github/workflows/verification.yml",
                      "scripts/ci_policy/hosted_execution.py", "scripts/ci_policy/hosted_plan.py"}
# Prose that no build, fixture, or prompt reads; the repository contracts every scope runs check it.
# CHANGELOG.md is not among them: Den embeds it.
PROSE = {"AGENTS.md", "CODE_OF_CONDUCT.md", "CONTRIBUTING.md", "README.md", "REPORTING.md", "SECURITY.md",
         "lycaon/AGENTS.md", "lycaon-den/AGENTS.md"}
# What the Den suite builds from: its tree, the wire contract it generates types from, the host
# configuration and shared fixtures its tests read, the changelog it embeds, and its runtime pins.
FRONTEND_INPUTS = ("lycaon-den/", "docs/openapi/", "lycaon/config/", "schemas/fixtures/")
FRONTEND_FILES = {
    "CHANGELOG.md",
    ".bun-version",
    ".node-version",
    "docs/openapi.yaml",
    "lycaon/internal/guidance/testdata/live-link-oracle.json",
}
# Den's own suites outside its source: the browser journeys and their fixtures.
DEN_TESTS = "lycaon-den/e2e/"
# The race lane's package exclusions: the database's race run takes about 40 minutes, so it stays nightly.
RACE_EXCLUDED = {"./internal/db"}


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT, text=True).strip()


def event_base(event, name):
    if name == "pull_request":
        # A pull request runs on its merge with the current base branch. The
        # event's base sha is not updated when that branch moves, so the merge's
        # first parent is what the change is applied onto.
        parents = git("rev-list", "--parents", "-n", "1", "HEAD").split()[1:]
        if len(parents) == 2 and parents[1] == event["pull_request"]["head"]["sha"]:
            return parents[0]
        return git("merge-base", "HEAD", event["pull_request"]["base"]["sha"])
    if name == "merge_group":
        return event["merge_group"]["base_sha"]
    if name == "push":
        return event["before"]
    return ""


class ChangeScope(TypedDict):
    base: str | None
    head: str | None
    paths: list[str]
    full: bool
    reasons: list[str]


def change() -> ChangeScope:
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text()) if os.environ.get("GITHUB_EVENT_PATH") else {}
    base = os.environ.get("PW_CHANGE_BASE") or event_base(event, os.environ.get("GITHUB_EVENT_NAME", ""))
    head = git("rev-parse", "HEAD")
    if not base or set(base) == {"0"}:
        return ChangeScope(base="", head=head, paths=[], full=True, reasons=["no comparable base"])
    # Resolve before diff: a missing base must fail planning, never yield an empty gate.
    base = git("rev-parse", "--verify", base + "^{commit}")
    paths = git("diff", "--name-only", "--no-renames", "-z", base, head).split("\0")
    paths = sorted(p for p in paths if p)
    full, reasons = broad_scope(paths)
    return ChangeScope(base=base, head=head, paths=paths, full=full, reasons=reasons)


def prose(path):
    return path in PROSE


def docs_markdown(path):
    """Documentation under docs/ outside shared specs; Go navigation contracts read these files."""
    return path.startswith("docs/") and path.endswith(".md") and not path.startswith(SHARED)


def machinery(directory):
    """Go tests of the verification and release machinery: they execute its scripts and read its workflows."""
    roots = catalog()["impact"]["machinery"]
    return directory in roots or directory.startswith(tuple(root + "/" for root in roots))


def declared_areas():
    """Each change area the plan selects by path, as its input globs. An area declaring `lane_arguments` is
    reached through the Go packages that the lanes naming it run."""
    plan = catalog()
    return {name: area.get("paths") or [f"lycaon/{package.removeprefix('./')}/*" for lane in plan["ci"].values()
                                        if name in lane.get("changes", []) for package in lane.get("arguments", [])]
            for name, area in plan["impact"]["areas"].items()}


def paths_only_areas():
    """Areas a broad change reaches only through their own paths: the plan's declared ones and changed Go code."""
    return {name for name, area in catalog()["impact"]["areas"].items() if area.get("reached_only_by_paths")} | {
        "go-code"}


def matched_areas(paths, names=None):
    """The declared areas (or only `names` of them) whose input globs match a path."""
    return {name for name, globs in declared_areas().items() if names is None or name in names
            if any(fnmatchcase(path, pattern) for path in paths for pattern in globs)}


def tooling(path):
    return path.startswith(TOOLING) and path not in TOOLING_EXCEPTIONS


def script_change(paths):
    """Whether a change reaches what the script suites read."""
    return bool(matched_areas(paths, {"scripts"}))


def frontend_change(paths):
    return any(path.startswith(FRONTEND_INPUTS) or path in FRONTEND_FILES for path in paths)


def docs_only(paths):
    return bool(paths) and all(prose(path) for path in paths)


def module_tree(path):
    """A file inside the Go module's package trees: source, embedded data, or test fixtures.

    Nested modules, such as the harness projects, are read by other lanes rather than compiled here;
    native trees declare their own dependencies.
    """
    if not path.startswith(("lycaon/internal/", "lycaon/cmd/", "lycaon/test/", "lycaon/config/", "lycaon/pkg/")):
        return False
    if Path(path).name in {"go.mod", "go.sum"}:
        return False
    directories = Path(path).parent.relative_to("lycaon").parts
    return not any((ROOT / "lycaon" / Path(*directories[:depth]) / manifest).exists()
                   for depth in range(1, len(directories) + 1) for manifest in ("go.mod", "Cargo.toml"))


def broad_scope(paths):
    reasons = []
    for path in paths:
        if tooling(path):
            continue
        ordinary = (module_tree(path)
                    or path.startswith("lycaon-den/src/") and path.endswith((".ts", ".tsx", ".css"))
                    or path.startswith(DEN_TESTS) and not matched_areas([path], {"dependencies"})
                    or prose(path) or docs_markdown(path) or native_dependencies(path) is not None)
        if path.startswith(SHARED) or not ordinary:
            reasons.append(path)
    return bool(reasons), reasons


def fast_lanes(scope, lanes):
    """A pull request's lanes. Prose alone leaves the static job, which checks its links, the only check;
    the Den and script suites run when their inputs change. A scope without a base runs every lane."""
    from ci_policy.hosted_plan import lanes_of
    paths = scope.get("paths", [])
    if docs_only(paths):
        return set()
    selected = set(lanes)
    always = lanes_of(lanes, {"always"})
    if paths and not frontend_change(paths):
        selected -= lanes_of(lanes, {"den"}) - always
    if paths and not script_change(paths):
        selected -= lanes_of(lanes, {"scripts"}) - always
    return selected


def selected_lanes(scope, lanes):
    """The merge queue's lanes for a change: those declaring an area the change touches."""
    from ci_policy.hosted_plan import lanes_of
    if docs_only(scope.get("paths", [])):
        return set()
    return lanes_of(lanes, change_areas(scope))


def change_areas(scope):
    """The change areas, as lanes declare them in `changes`, that a scope touches. A broad change
    touches every area but those its paths must reach: the scripts, the dependencies, and changed Go code."""
    from ci_policy.hosted_plan import areas as declared
    every = declared()
    if scope["full"]:
        paths = scope.get("paths", [])
        if not paths:
            return every
        return every - paths_only_areas() | path_areas(paths)
    paths = [path for path in scope["paths"] if not prose(path) and not docs_markdown(path) and not tooling(path)]
    native = [native_dependencies(path) for path in paths if native_dependencies(path) is not None]
    ordinary = [path for path in paths if native_dependencies(path) is None]
    # Repository contracts read source outside the package/import graph, so some lanes always run.
    areas = {"always", *(dependency["area"] for dependency in native)}
    for path in ordinary:
        if path.startswith("lycaon/"):
            areas.add("go")
        if path.startswith(("lycaon/config/", DEN_TESTS)):
            areas.add("den-tests")
        elif not path.startswith("lycaon/"):
            areas.add("den")
    return areas | matched_areas(paths) | path_areas(scope["paths"])


def path_areas(paths):
    """Areas only particular paths reach, however broad the change."""
    areas = matched_areas(paths, paths_only_areas())
    if changed_packages({"paths": paths}):
        areas.add("go-code")
    return areas


def package_directory(path):
    parts = Path(path).parts
    return Path(*parts[:parts.index("testdata")]) if "testdata" in parts else Path(path).parent


def changed_packages(scope):
    """The Go packages whose own source a change edits, for checks too costly for the reverse closure."""
    directories = {package_directory(path) for path in scope["paths"] if path.endswith(".go") and module_tree(path)}
    # A deleted package has nothing left to run.
    packages = {"./" + directory.relative_to("lycaon").as_posix() for directory in directories
                if directory != Path("lycaon") and any((ROOT / directory).glob("*.go"))}
    # The race recipe never runs its excluded packages, so they cannot select the lane either.
    exclude = catalog()["go"]["test:race"].get("exclude")
    return sorted(package for package in packages - RACE_EXCLUDED
                  if not exclude or not re.search(exclude, package))


def buildable(packages, tags, goos=None):
    """The packages holding Go files for a system (this one by default) and these tags, as Go resolves their
    build constraints."""
    if not packages:
        return []
    from verification_execute import json_stream
    command = ["go", "list", "-e", "-json", f"-tags={','.join(tags)}", *packages]
    # The caller's toolchain selection stands: the lane runs these packages with the same Go.
    result = subprocess.run(command, cwd=ROOT / "lycaon", capture_output=True, text=True,
                            env={**os.environ, "GOPROXY": "off", **({"GOOS": goos} if goos else {})})
    if result.returncode:
        raise ValueError(f"go list could not resolve the changed packages: {result.stderr.strip()}")
    found = set()
    for record in json_stream(result.stdout):
        if record.get("GoFiles") or record.get("TestGoFiles") or record.get("XTestGoFiles"):
            # A lane names a replaced module's package, whose directory is outside this module, by import path.
            found.add(record["ImportPath"])
            directory = Path(record["Dir"])
            if directory.is_relative_to(ROOT / "lycaon"):
                found.add("./" + directory.relative_to(ROOT / "lycaon").as_posix())
    return [package for package in packages if package in found]


def reverse_closure(graph, seeds):
    reached = set(seeds)
    while True:
        next_set = reached | {name for name, edges in graph.items() if set(edges) & reached}
        if next_set == reached:
            return reached
        reached = next_set


def owning_package(path, directories):
    """The nearest Go package at or above a file, which embeds it or reads it as a fixture."""
    for directory in Path(path).parents:
        if directory.as_posix() in directories:
            return directories[directory.as_posix()]
    return None


def go_scope(scope):
    """Go's resolved graph, including integration and test edges; uncertainty means the full recipe."""
    if scope["full"]:
        return None
    from verification_execute import json_stream
    command = ["go", "list", "-json", "-tags=integration", "./..."]
    result = subprocess.run(command, cwd=ROOT / "lycaon", capture_output=True, text=True,
                            env={**os.environ, "GOPROXY": "off", "GOTOOLCHAIN": "local"})
    if result.returncode:
        return None
    records = list(json_stream(result.stdout))
    if not records or any(r.get("Error") or r.get("DepsErrors") for r in records):
        return None
    graph = {r["ImportPath"]: r.get("Imports", []) + r.get("TestImports", []) + r.get("XTestImports", [])
             for r in records}
    directories = {Path(r["Dir"]).relative_to(ROOT).as_posix(): r["ImportPath"] for r in records}
    seeds = set()
    for path in scope["paths"]:
        if tooling(path):
            seeds |= {name for directory, name in directories.items() if machinery(directory)}
        if not path.startswith("lycaon/") or prose(path):
            continue
        dependency = native_dependencies(path)
        if dependency is not None:
            for prefix in dependency["go"]:
                matches = {name for directory, name in directories.items()
                           if directory == prefix or directory.startswith(prefix + "/")}
                if not matches:
                    return None
                seeds |= matches
            continue
        package = owning_package(path, directories)
        if package is None:
            return None
        seeds.add(package)
    reached = reverse_closure(graph, seeds)
    reached |= {name for directory, name in directories.items()
                if directory.startswith(("lycaon/test/contract/", "lycaon/test/smoke"))
                and not machinery(directory)}
    return sorted("./" + directory.removeprefix("lycaon/") for directory, name in directories.items()
                  if name in reached)
