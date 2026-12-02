"""Conservative change scope shared by pull requests and merge groups.

Files in a Go package's tree, CI tooling, and documentation prose are narrowed.
Generated contracts, configuration, dependencies, build inputs, and unknown paths
widen the gate. Test imports participate in reverse reachability; repository contracts
and smoke tests run unconditionally. The machinery's Go tests run when what they import
changes or when CI tooling changes.
"""

import json
import os
from pathlib import Path
import re
import subprocess

from ci_policy.native_impact import dependencies as native_dependencies

ROOT = Path(__file__).resolve().parents[2]
SHARED = (".github/", "scripts/", "dependencies/", "schemas/", "docs/openapi", "lycaon/vulndb",
          # Pins of the bundled Git and scanner engines that every lane runs.
          "lycaon/config/gitengine/", "lycaon/config/runtime/scanners/bundled-manifest.yaml")
# CI's own logic and tests: no product test reads them, and the runner lane and machinery tests check them.
TOOLING = (".github/workflows/", "scripts/ci_policy/", "scripts/verification_tests/")
# Go tests of the verification and release machinery: they execute its scripts and read its workflows.
MACHINERY = ("lycaon/test/contract/runner", "lycaon/test/contract/hosted", "lycaon/test/contract/release")
# These decide how the lanes themselves run, so a change must exercise every lane.
TOOLING_EXCEPTIONS = {".github/workflows/ci.yml", ".github/workflows/verification.yml",
                      "scripts/ci_policy/hosted_execution.py", "scripts/ci_policy/hosted_plan.py"}
# Prose that no build, fixture, or prompt reads; the repository contracts every scope runs check it.
# CHANGELOG.md is not among them: Den embeds it.
PROSE = {"AGENTS.md", "CODE_OF_CONDUCT.md", "CONTRIBUTING.md", "README.md", "REPORTING.md", "SECURITY.md",
         "lycaon/AGENTS.md", "lycaon-den/AGENTS.md"}
# What the script suites read: their own sources, the workflows and actions, packaging, and the task runner.
SCRIPT_INPUTS = ("scripts/", ".github/", "packaging/")
SCRIPT_FILES = {"Taskfile.yml", "task"}
# What the Den suite builds from: its tree, the wire contract it generates types from, the host
# configuration its tests read, the changelog it embeds, and its runtime pins.
FRONTEND_INPUTS = ("lycaon-den/", "docs/openapi/", "lycaon/config/")
FRONTEND_FILES = {"CHANGELOG.md", ".bun-version", ".node-version"}
# Den's own suites outside its source: the browser journeys and their fixtures.
DEN_TESTS = "lycaon-den/e2e/"
# What the vulnerability scan and the third-party notices read: the dependency graphs, the vulnerability
# database and its allowlist, the bundled-binary licensing catalog, and the scripts themselves.
DEPENDENCY_NAMES = {"go.mod", "go.sum", "Cargo.lock", "bun.lock", "package.json"}
DEPENDENCY_INPUTS = ("lycaon/vulndb", "lycaon/govulncheck-allowlist.yaml", "licensing/",
                     "lycaon/config/runtime/scanners/bundled-manifest.yaml", "scripts/lint-vuln.sh",
                     "scripts/govulncheck-gate.py", "scripts/licenses-")
# Packages whose allocation and byte budgets and scale tests the command-scale lane runs.
COMMAND_SCALE_SOURCES = ("lycaon/internal/tools/native/command/", "lycaon/internal/toolhost/",
                         "lycaon/internal/tools/native/jq/")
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


def change():
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text()) if os.environ.get("GITHUB_EVENT_PATH") else {}
    base = os.environ.get("PW_CHANGE_BASE") or event_base(event, os.environ.get("GITHUB_EVENT_NAME", ""))
    head = git("rev-parse", "HEAD")
    if not base or set(base) == {"0"}:
        return {"base": "", "head": head, "paths": [], "full": True, "reasons": ["no comparable base"]}
    # Resolve before diff: a missing base must fail planning, never yield an empty gate.
    base = git("rev-parse", "--verify", base + "^{commit}")
    paths = git("diff", "--name-only", "--no-renames", "-z", base, head).split("\0")
    paths = sorted(p for p in paths if p)
    full, reasons = broad_scope(paths)
    return {"base": base, "head": head, "paths": paths, "full": full, "reasons": reasons}


def prose(path):
    return path in PROSE or path.startswith("docs/") and path.endswith(".md") and not path.startswith(SHARED)


def machinery(directory):
    return directory in MACHINERY or directory.startswith(tuple(root + "/" for root in MACHINERY))


def tooling(path):
    return path.startswith(TOOLING) and path not in TOOLING_EXCEPTIONS


def script_change(paths):
    return any(path.startswith(SCRIPT_INPUTS) or path in SCRIPT_FILES for path in paths)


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
                    or path.startswith(DEN_TESTS) and Path(path).name not in DEPENDENCY_NAMES
                    or prose(path) or native_dependencies(path) is not None)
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
    from ci_policy.hosted_plan import AREAS
    if scope["full"]:
        paths = scope.get("paths", [])
        if not paths:
            return set(AREAS)
        return AREAS - {"scripts", "dependencies", "go-code"} | path_areas(paths)
    paths = [path for path in scope["paths"] if not prose(path) and not tooling(path)]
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
    if any(p.startswith("lycaon/internal/llm/providers/nativegen/") for p in paths):
        areas.add("nativegen-macos")
    # Seccomp filters, syscall numbers and argument layouts differ by architecture.
    if any(confinement_source(p) for p in paths):
        areas.add("confinement")
    # The live differential compares the command language with the reference userlands.
    if any(command_language_source(p) for p in paths):
        areas.add("command-language")
    if any(p.startswith(COMMAND_SCALE_SOURCES) for p in paths):
        areas.add("command-scale")
    return areas | path_areas(scope["paths"])


def path_areas(paths):
    """Areas only particular paths reach, however broad the change."""
    areas = set()
    if script_change(paths):
        areas.add("scripts")
    if any(dependency_input(path) for path in paths):
        areas.add("dependencies")
    if changed_packages({"paths": paths}):
        areas.add("go-code")
    return areas


def dependency_input(path):
    return Path(path).name in DEPENDENCY_NAMES or path.startswith(DEPENDENCY_INPUTS)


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
    from verification_plan import catalog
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
    found = {"./" + Path(record["Dir"]).relative_to(ROOT / "lycaon").as_posix() for record in json_stream(result.stdout)
             if record.get("GoFiles") or record.get("TestGoFiles") or record.get("XTestGoFiles")}
    return [package for package in packages if package in found]


def confinement_source(path):
    """The sandbox, its helper and sandbox marks, and the command supervisor's Linux process handling."""
    if path.startswith(("lycaon/internal/confine/", "lycaon/internal/sandboxmark/")):
        return True
    name = path.removeprefix("lycaon/internal/exec/")
    return name != path and "/" not in name and (name.startswith("supervisor") or "_linux" in name)


COMMAND_LANGUAGE_SOURCES = (
    "lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/",
    "lycaon/internal/commandsurface/",
    "lycaon/internal/commandprogram/",
    "lycaon/internal/tools/native/",
    "lycaon/test/commandconformance/",
    "lycaon/test/wiring/conformance/",
)


def command_language_source(path):
    """The command catalog, its parser and evaluator, its native utilities, and the conformance corpus."""
    return path.startswith(COMMAND_LANGUAGE_SOURCES)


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
