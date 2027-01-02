"""Declared verification recipes and deterministic request compatibility."""

import fnmatch
import functools
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import sys

from artifact_paths import COMPILER_CACHES


CATALOG = Path(__file__).with_name("verification-plan.json")
GO_MODULE = CATALOG.parent.parent / "lycaon"
DEN = CATALOG.parent.parent / "lycaon-den"
TASKFILE = CATALOG.parent.parent / "Taskfile.yml"
# Queue controls never wait for admission.
CONTROL_TASKS = {"test:pause", "test:resume", "test:status", "test:cancel"}
PLATFORM_FLOOR = GO_MODULE / "internal" / "platformfloor" / "linux_floor.txt"
# Every descriptor and per-operation path the scheduler exports to what it runs; a nested request never
# forwards them, and fixtures clear them from the host's environment.
SCHEDULER_ENV = {"PW_TEST_EXECUTION_ROOT", "PW_TEST_EXECUTION_TICKET", "PW_TEST_EXECUTION_FD", "PW_TEST_RESOURCE_FD",
                 "PW_TEST_COMPLETION_FD",
                 "PW_TEST_STAGE_RESULT", "PW_TEST_STAGE_RAW", "PW_TEST_STAGE_EVENTS", "PW_TEST_STAGE_PROGRESS",
                 "PW_TEST_STAGE_CONTINUATION", "PW_TEST_STAGE_CONTINUE_STATE",
                 "PW_TEST_PACKAGE_STARTS", "PW_TEST_STAGE_STARTED_MONOTONIC",
                 "PW_TEST_NESTED_STAGE_EVENTS", "PW_TEST_NESTED_STAGE_RAW",
                 "PW_TEST_NESTED_PACKAGE_STARTS", "PW_TEST_NESTED_PACKAGES",
                 "PW_TEST_STAGE_ID", "PW_TEST_BATCH_DIRECTORY", "PW_TEST_SCRATCH_ROOT", "PW_TEST_MODULE_ROOT",
                 "PW_REPO_SNAPSHOT_TOKEN", "PW_TEST_KEEP_GOING", "PW_TEST_JOB_EVIDENCE_PATH"}
# Verification is offline and fixtures are repository-local, so proxy routes stay
# out of a shared, replayable stage.
NETWORK_ENV = {"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
               "http_proxy", "https_proxy", "all_proxy", "no_proxy",
               "NODE_USE_ENV_PROXY", "GIT_SSH_COMMAND"}
SELECTION_GRAMMARS = {"go", "vitest", "playwright", "unittest"}
PASSTHROUGH = "passthrough"
INFO_ARGUMENTS = {"--help", "-h", "-help", "--version", "--usage"}
SELECTOR_FLAGS = {"-run", "-skip"}
VALUE_FLAGS = SELECTOR_FLAGS | {"-tags", "-parallel", "-p", "-cpu"}
BOOL_FLAGS = {"-short", "-race", "-v"}
EXCLUSIVE_GO_FLAGS = {"-count", "-shuffle", "-failfast", "-bench", "-fuzz", "-coverprofile", "-cpuprofile",
                      "-memprofile", "-trace", "-outputdir", "-blockprofile", "-mutexprofile", "-o", "-exec"}
# The value grammars go test and the worker bound enforce only once a run starts.
GO_VALUES = {"-p": (re.compile(r"[1-9]\d*"), "a positive integer"),
             "-parallel": (re.compile(r"[1-9]\d*"), "a positive integer"),
             "-count": (re.compile(r"\d+"), "a non-negative integer"),
             "-cpu": (re.compile(r"[1-9]\d*(,[1-9]\d*)*"), "a comma-separated list of positive integers"),
             "-shuffle": (re.compile(r"off|on|-?\d+"), "off, on, or an integer seed")}


# The runner's own outcome vocabulary. A project tool's exit code is its own
# dialect, so it stays in the result JSON as task_exit_code rather than standing
# in for the runner's verdict.
EXIT_PASSED = 0
EXIT_FAILED = 1
EXIT_UNVERIFIED = 2
# The runner selection that runs every declared script suite in place of its own.
EVERY_SUITE = "--every-suite"


def outcome_exit(code, verified=True):
    """Map a tool's exit code to the runner's verdict."""
    if not verified:
        return EXIT_UNVERIFIED
    if code == 0:
        return EXIT_PASSED
    # 130 and 143 are interruption, not a verdict about the source.
    if code in (130, 143) or code < 0:
        return EXIT_UNVERIFIED
    return EXIT_FAILED


def module_path():
    return re.search(r"^module (\S+)", (GO_MODULE / "go.mod").read_text(), re.M).group(1)


def identity(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def declared_variable(name, declaration):
    return (name in declaration["names"] or name in declaration.get("comparable_names", ())
            or name in declaration.get("requirement_switches", ())
            or name in declaration.get("requirement_tools", ())
            or name.startswith(tuple(declaration["prefixes"])))


def comparable_variable(name, declaration):
    return name in declaration.get("comparable_names", ())


def execution_environment(environment, declaration=None):
    """Shared verification receives only declared inputs, so agent sessions and their secrets never
    reach tests or split otherwise identical requests.

    Every declared value must be a function of the checkout rather than of the call that
    submitted it. A per-invocation value would give each request its own compatibility
    digest, which silently ends batch sharing."""
    declaration = declaration or catalog()["environment"]
    return {key: value for key, value in environment.items()
            if key not in SCHEDULER_ENV and key not in NETWORK_ENV
            and declared_variable(key, declaration)}


def backstop_seconds(name):
    """A run's one time limit: the minutes of the CI lane that declares the target, or of the
    longest lane when none does. It ends a hung run; it never judges a slow one."""
    lanes = [lane for lane in catalog()["ci"].values() if isinstance(lane, dict) and "minutes" in lane]
    declared = [lane["minutes"] for lane in lanes if name in lane["targets"]]
    return 60 * max(declared or [lane["minutes"] for lane in lanes])


def valid_input_declarations(section_name, entries, allow_worktree_fields=False):
    """Validate `{targets, packages, package_modes, go_recipes, consumers}` input declarations."""
    if not isinstance(entries, dict):
        raise ValueError(f"{section_name} must be a mapping")
    allowed = {"targets", "packages", "package_modes"} | ({"go_recipes", "consumers"} if allow_worktree_fields else set())
    for name, spec in entries.items():
        targets = spec.get("targets", {})
        packages = spec.get("packages", [])
        package_modes = spec.get("package_modes", [])
        go_recipes = spec.get("go_recipes", False)
        consumers = spec.get("consumers", {})
        if (not isinstance(spec, dict) or set(spec) - allowed
                or not isinstance(targets, dict) or not isinstance(consumers, dict)
                or type(go_recipes) is not bool
                or not (targets or packages or go_recipes or consumers)
                or not all(isinstance(legs, list) and all(isinstance(leg, str) and leg for leg in legs)
                           for legs in targets.values())
                or not isinstance(packages, list) or not all(isinstance(p, str) and p.startswith("./") for p in packages)
                or not isinstance(package_modes, list)
                or ("package_modes" in spec and (not packages or not package_modes))
                or any(mode not in {"full", "integration"} for mode in package_modes)):
            raise ValueError(f"{section_name} {name} needs declared targets, packages, consumers, or go_recipes")
        for consumer, req in consumers.items():
            if (not isinstance(req, dict) or set(req) - {"bins", "packages", "legs"}
                    or not (req.get("bins") or req.get("packages"))
                    or not all(isinstance(req.get(k, []), list)
                               and all(isinstance(item, str) and item for item in req.get(k, []))
                               for k in ("bins", "packages", "legs"))):
                raise ValueError(f"{section_name} {name} consumer {consumer} needs non-empty bins or packages")


RESOURCE_PROFILE_FIELDS = frozenset({
    "locks", "workers", "shared_locks", "progress",
    "browser_artifacts", "continuable", "floor", "ceiling", "build_caches",
})


def catalog():
    text = CATALOG.read_text()
    validate(text, TASKFILE.read_text())
    return json.loads(text)


@functools.cache
def validate(text, taskfile):
    """Refuse an invalid catalog. One text is judged once; every caller gets a value of its own."""
    value = json.loads(text)
    if set(value) != {"groups", "go", "tasks", "private", "selection", "passthrough_arguments", "resources",
                      "environment", "ci", "ready_drift", "impact", "capacity", "fuzz", "provisions", "not_run",
                      "den_shell", "scheduling", "worktree_inputs"}:
        raise ValueError("invalid verification catalog")
    if not isinstance(value["den_shell"], list) or not all(isinstance(name, str) and name for name in value["den_shell"]):
        raise ValueError("den_shell lists the targets that launch the Den shell or its sidecar")
    valid_input_declarations("provision", value["provisions"])
    valid_input_declarations("worktree input", value["worktree_inputs"], allow_worktree_fields=True)
    names = set()
    for section in ("groups", "go", "tasks"):
        if not isinstance(value[section], dict) or names.intersection(value[section]):
            raise ValueError("verification names must have one declaration")
        names.update(value[section])
    if not isinstance(value["selection"], dict) or not set(value["selection"]).issubset(names):
        raise ValueError("selection grammars must be declared for declared verification names")
    if not set(value["selection"].values()).issubset(SELECTION_GRAMMARS | {PASSTHROUGH}):
        raise ValueError("unknown verification selection grammar")
    if any(grammar == "go" and name not in value["go"] for name, grammar in value["selection"].items()):
        raise ValueError("a Go selection grammar requires a Go recipe")
    accepted = value["passthrough_arguments"]
    if (not isinstance(accepted, dict)
            or any(value["selection"].get(name) != PASSTHROUGH for name in accepted)
            or not all(isinstance(lists, list) and lists and all(strings(arguments) for arguments in lists)
                       for lists in accepted.values())):
        raise ValueError("passthrough_arguments lists the only argument lists a passthrough target accepts")
    for section in ("groups", "tasks"):
        for name, items in value[section].items():
            if not isinstance(items, list) or not items or not all(isinstance(item, str) and item for item in items):
                raise ValueError(f"verification {name} requires a nonempty command or stage list")
            if section == "groups" and not set(items).issubset(names):
                raise ValueError(f"verification {name} references an undeclared stage")
    valid_ready_drift(value["ready_drift"], names, value["groups"].get("check:drift", []))
    valid_impact(value["impact"])
    valid_scheduling(value["scheduling"])
    if not isinstance(value["private"], list) or not set(value["private"]).issubset(names):
        raise ValueError("private verification names must be declared")
    for name, recipe in value["go"].items():
        if not isinstance(recipe, dict) or not {"options", "packages"}.issubset(recipe):
            raise ValueError(f"verification {name} requires a Go recipe")
        if not isinstance(recipe["options"], list) or not isinstance(recipe["packages"], list) or not recipe["packages"]:
            raise ValueError(f"verification {name} requires options and package lists")
        if not all(isinstance(item, str) for item in recipe["options"] + recipe["packages"]):
            raise ValueError(f"verification {name} requires string arguments")
        flags = recipe.get("flags", [])
        if not isinstance(flags, list) or not all(isinstance(item, str) for item in flags):
            raise ValueError(f"verification {name} requires string flags")
        selection = go_selection(flags, name)
        if not selection["shareable"] or selection["packages"]:
            raise ValueError(f"verification {name} requires shareable Go flags")
        if not isinstance(recipe.get("report_all_failures", False), bool):
            raise ValueError(f"verification {name} declares report_all_failures as a boolean")
    environment = value["environment"]
    env_groups = [
        set(environment.get(group, ()))
        for group in ("names", "comparable_names", "requirement_switches", "requirement_tools")
    ]
    if (not isinstance(environment, dict) or not {"names", "prefixes"}.issubset(environment)
            or set(environment) - {"names", "prefixes", "comparable_names", "requirement_switches", "requirement_tools"}
            or not all(isinstance(items, list) and all(isinstance(item, str) and item for item in items)
                       for items in environment.values())
            or sum(len(group) for group in env_groups) != len(set().union(*env_groups))):
        raise ValueError("the verification environment declares disjoint names, comparable_names, requirement_switches, requirement_tools, and prefixes")
    if not valid_fuzz(value["fuzz"]):
        raise ValueError("the fuzz section declares tags, smoke_seconds and seconds per ./package target")
    not_run = value["not_run"]
    if (not isinstance(not_run, dict) or set(not_run) != {"tags", "tests"}
            or not all(isinstance(reason, str) and reason for reason in not_run["tags"].values())
            or not all(isinstance(group, dict) and set(group) - {"go", "rust"} == {"reason"} and group["reason"]
                       and all(isinstance(group.get(kind, []), list) for kind in ("go", "rust"))
                       for group in not_run["tests"])):
        raise ValueError("the not-run set declares build tags and test groups, each with its reason")
    for name, spec in value["resources"].items():
        # Catalog stages and invocations outside the catalog declare resources by Task name.
        if name in value["groups"] or name in value["go"]:
            raise ValueError(f"resources describe executed stages, not {name}")
        if (set(spec) - RESOURCE_PROFILE_FIELDS
                or ("build_caches" in spec and not (
                    isinstance(spec["build_caches"], list) and bool(spec["build_caches"])
                    and all(isinstance(c, str) and c in COMPILER_CACHES for c in spec["build_caches"])
                    and len(set(spec["build_caches"])) == len(spec["build_caches"])
                ))
                or ("floor" in spec and (name not in {"go", "arch-lint:changes", "coverage:changes"} or spec.get("workers") != "shared"
                                         or type(spec["floor"]) is not int or spec["floor"] < 1))
                or ("ceiling" in spec and (spec.get("workers") != "shared"
                                           or type(spec["ceiling"]) is not int or spec["ceiling"] < 2))
                or not {"locks", "workers"}.issubset(spec) or spec.get("browser_artifacts", True) is not True
                or ("continuable" in spec and (spec["continuable"] is not True or name not in value["tasks"]))
                or not isinstance(spec["locks"], list) or not isinstance(spec.get("shared_locks", []), list)
                or not all(isinstance(lock, str) and lock for lock in spec["locks"])
                or not all(isinstance(lock, str) for lock in spec.get("shared_locks", []))
                or not set(spec.get("shared_locks", [])).issubset(set(spec["locks"]) - {"*"})
                or spec.get("progress", "log") not in ("log", "heartbeat")
                or not (spec["workers"] in ("shared", "all")
                        or (spec["workers"] == "quarter" and name == "thinmint")
                        or type(spec["workers"]) is int and spec["workers"] > 0)
                or (name == "thinmint" and (spec["workers"] != "quarter"
                                            or "go" not in spec.get("shared_locks", [])
                                            or "*" in spec["locks"]
                                            or "floor" in spec or "ceiling" in spec))):
            raise ValueError(f"invalid resource recipe: {name}")
    if missing := undeclared_targets(value, taskfile):
        raise ValueError(f"declare under resources in {CATALOG.name} what these targets hold: {', '.join(missing)}")


def queued_target(name, scheduling):
    return any(fnmatch.fnmatchcase(name, glob) for glob in scheduling["scheduled"])


def taskfile_targets(taskfile):
    """The targets a person can name; Task refuses its internal ones."""
    _, _, tasks = taskfile.partition("\ntasks:\n")
    found = re.split(r"^  (\w[\w:.-]*):[ ]*$", tasks, flags=re.M)
    return {name for name, body in zip(found[1::2], found[2::2]) if not re.search(r"^    internal: true$", body, re.M)}


def undeclared_targets(data, taskfile):
    """What waits for admission without a declaration of the locks and workers it holds."""
    stages = set(data["tasks"]) | {"go:bundled" if recipe.get("bundled") else "go" for recipe in data["go"].values()}
    scheduling = data["scheduling"]
    queued = {name for name in taskfile_targets(taskfile) - CONTROL_TASKS if queued_target(name, scheduling)}
    # A group or Go recipe holds what its stages declare.
    targets = (queued | set(scheduling["interactive"])) - set(data["groups"]) - set(data["go"])
    return sorted((stages | targets) - set(data["resources"]))


def strings(items):
    return isinstance(items, list) and bool(items) and all(isinstance(item, str) and item for item in items)


def valid_impact(impact):
    """Change areas a path selects, by input globs or by the Go packages the lanes naming the area run; the
    machinery tests that run when CI tooling changes; and the tooling a qualification controller shares."""
    if not isinstance(impact, dict) or set(impact) != {"areas", "machinery", "controller"}:
        raise ValueError("impact declares areas, machinery and controller")
    for name, area in impact["areas"].items() if isinstance(impact["areas"], dict) else [("areas", None)]:
        if (not isinstance(area, dict) or set(area) - {"paths", "lane_arguments", "reached_only_by_paths"}
                or ("paths" in area) == ("lane_arguments" in area)
                or "paths" in area and not strings(area["paths"])
                or area.get("lane_arguments", True) is not True
                or area.get("reached_only_by_paths", True) is not True):
            raise ValueError(f"impact area {name} declares input globs or lane_arguments")
    if not strings(impact["machinery"]) or not strings(impact["controller"]):
        raise ValueError("impact machinery and controller list repository paths")


def valid_scheduling(scheduling):
    """Which Task names wait for admission: name globs, variable values that keep a target in the queue,
    and interactive targets that run alone and are admitted only for their declared arguments."""
    if (not isinstance(scheduling, dict) or set(scheduling) != {"scheduled", "variables", "interactive"}
            or not strings(scheduling["scheduled"])
            or not isinstance(scheduling["variables"], dict)
            or not all(isinstance(variables, dict) and variables
                       and all(isinstance(values, list) and all(isinstance(item, str) for item in values)
                               for values in variables.values())
                       for variables in scheduling["variables"].values())
            or not isinstance(scheduling["interactive"], dict)
            or not all(isinstance(arguments, list) and all(isinstance(item, str) for item in arguments)
                       for arguments in scheduling["interactive"].values())):
        raise ValueError("scheduling declares scheduled name globs, admitted variable values and interactive targets")


def valid_ready_drift(drift, names, drift_group):
    """Each entry runs a declared stage when a change reaches any generator package or input glob; every
    generator check of the drift gate has one, so a new generator cannot skip the fast tier."""
    if not isinstance(drift, dict):
        raise ValueError("ready_drift maps each check to what it runs and the inputs that select it")
    for name, entry in drift.items():
        entry = entry if isinstance(entry, dict) else {"invalid": entry}
        run, inputs, generators = entry.get("run"), entry.get("inputs"), entry.get("generators", [])
        if (set(entry) - {"run", "generators", "inputs"} or not isinstance(run, list) or not run
                or not all(isinstance(item, str) and item for item in run) or run[0] not in names
                or not isinstance(inputs, list) or not inputs
                or not all(isinstance(item, str) and item for item in inputs)
                or not isinstance(generators, list) or ("generators" in entry and not generators)
                or not all(isinstance(path, str) and path.startswith("./") and len(path) > 2 for path in generators)
                or len(set(generators)) != len(generators)):
            raise ValueError(f"ready_drift {name} needs a declared stage, input globs and distinct ./ generator paths")
    single = {entry["run"][0] for entry in drift.values() if len(entry["run"]) == 1}
    missing = sorted(stage for stage in drift_group if stage.startswith("codegen:") and stage not in single)
    if missing:
        raise ValueError(f"ready_drift must select every generator check of check:drift: {', '.join(missing)}")


def flag_value(arguments, index, target):
    name, separator, value = arguments[index].partition("=")
    if not separator:
        index += 1
        if index == len(arguments) or arguments[index].startswith("-"):
            raise ValueError(f"{target}: {name} requires a value")
        value = arguments[index]
    if not value:
        raise ValueError(f"{target}: {name} requires a value")
    return index, value


def unknown_flag(target, flag, allowed):
    raise ValueError(f"{target}: unsupported flag {flag!r}; supported flags: {', '.join(sorted(allowed))}. "
                     "No verification was queued")


def valid_fuzz(fuzz):
    """Exploration seconds are positive integers; packages are ./relative and targets go test names."""
    def seconds(value):
        return type(value) is int and value > 0
    return (isinstance(fuzz, dict) and set(fuzz) == {"tags", "smoke_seconds", "targets"}
            and isinstance(fuzz["tags"], list) and all(isinstance(tag, str) and tag for tag in fuzz["tags"])
            and seconds(fuzz["smoke_seconds"]) and isinstance(fuzz["targets"], dict) and fuzz["targets"]
            and all(isinstance(package, str) and package.startswith("./") and isinstance(targets, dict) and targets
                    and all(FUZZ_TARGET.fullmatch(target) and seconds(time)
                            for target, time in targets.items())
                    for package, targets in fuzz["targets"].items()))


def named_tests(reference):
    """A recipe's named test list for both execution and tier coverage: its packages and its -run pattern."""
    recipe, _, selection = reference.partition("/")
    recipes = json.loads(CATALOG.read_text())["go"]
    declared = recipes.get(recipe, {}).get("named_selectors", {}).get(selection, {})
    tests, packages = declared.get("tests"), declared.get("packages")
    if (not isinstance(tests, list) or not tests
            or not all(isinstance(test, str) and re.fullmatch(r"Test[A-Za-z0-9_]+", test) for test in tests)
            or len(tests) != len(set(tests))):
        raise ValueError(f"{reference!r} must name a selection of distinct top-level Go tests")
    if (not isinstance(packages, list) or not packages
            or not all(isinstance(package, str) and re.fullmatch(r"\./[\w/-]+", package) for package in packages)
            or len(packages) != len(set(packages))):
        raise ValueError(f"{reference!r} must name the distinct ./ packages that define its tests")
    return packages, "^(" + "|".join(tests) + ")$"


def go_selection(arguments, target):
    """Validate flags; `shareable` records whether the package outcomes can serve other requests in a batch."""
    packages, named, flags = [], [], []
    shareable = True
    has_explicit_run = False
    index = 0
    while index < len(arguments):
        arg = arguments[index]
        if not arg.startswith("-"):
            if not arg.startswith("./") or arg.endswith(".go") or "=" in arg or ".." in Path(arg).parts:
                shareable = False
            packages.append(arg)
        else:
            name = arg.partition("=")[0]
            if name == "--named-tests":
                if named:
                    raise ValueError(f"{target}: --named-tests may be given only once. No verification was queued")
                index, reference = flag_value(arguments, index, target)
                named, pattern = named_tests(reference)
                flags.append("-run=" + pattern)
            elif name in VALUE_FLAGS or name in EXCLUSIVE_GO_FLAGS - {"-failfast"}:
                index, value = flag_value(arguments, index, target)
                if name in GO_VALUES and not GO_VALUES[name][0].fullmatch(value):
                    raise ValueError(f"{target}: {name} requires {GO_VALUES[name][1]}, not {value!r}. "
                                     "No verification was queued")
                if name == "-run":
                    has_explicit_run = True
                flags.append(f"{name}={value}")
            elif name in BOOL_FLAGS | {"-failfast"}:
                flags.append(arg)
            else:
                unknown_flag(target, arg, VALUE_FLAGS | BOOL_FLAGS | EXCLUSIVE_GO_FLAGS | {"--named-tests"})
            if name in EXCLUSIVE_GO_FLAGS:
                shareable = False
        index += 1
    if named and has_explicit_run:
        raise ValueError(f"{target}: --named-tests sets -run itself; an extra -run flag cannot be combined with it. "
                         "No verification was queued")
    if named and packages:
        raise ValueError(f"{target}: --named-tests runs the packages its list declares; {' '.join(packages)} "
                         "cannot be added. No verification was queued")
    return {"packages": sorted({*packages, *named}), "flags": flags, "shareable": shareable}


def package_prefix(pattern):
    pattern = pattern.rstrip("/")
    return (pattern[:-4].rstrip("/") or ".") if pattern.endswith("/...") else pattern


def within(requested, declared):
    target = package_prefix(requested)
    for pattern in declared:
        prefix = package_prefix(pattern)
        if target == prefix:
            return True
        if pattern.rstrip("/").endswith("/...") and (prefix == "." or target.startswith(prefix + "/")):
            return True
    return False


def scoped_packages(name, requested, declared):
    """A selection narrows what a declared target means; it never reaches outside that scope."""
    if not requested:
        return list(declared)
    outside = [pattern for pattern in requested if not within(pattern, declared)]
    if outside:
        raise ValueError(f"{name} covers {' '.join(declared)}; {' '.join(outside)} lies outside it. "
                         "Use test:digest for packages no declared target covers. No verification was queued")
    return requested


def missing_go_paths(requested):
    """go test resolves relative packages and files inside the module; import paths are its own to resolve."""
    missing = []
    for arg in requested:
        path = GO_MODULE / package_prefix(arg)
        if arg.endswith(".go"):
            if not path.is_file():
                missing.append(arg)
        elif arg.startswith("./") and not path.is_dir():
            missing.append(arg)
    return missing


VITEST_FLAGS = {"-t", "--testNamePattern"}
PLAYWRIGHT_FLAGS = {"-g", "--grep", "--grep-invert", "--retries", "--timeout", "--global-timeout", "--repeat-each"}
LINE_SUFFIX = re.compile(r"(:\d+){1,2}$")
# go test runs a function as a fuzz target when its name is Fuzz or Fuzz then a non-lowercase rune.
FUZZ_TARGET = re.compile(r"Fuzz(?![a-z])\w*")


def selection_filters(arguments, allowed, target):
    """Validate flags against a tool's declared grammar and return its positional file filters."""
    filters = []
    index = 0
    while index < len(arguments):
        arg = arguments[index]
        if arg.partition("=")[0] in allowed:
            index, _ = flag_value(arguments, index, target)
        elif arg.startswith("-"):
            unknown_flag(target, arg, allowed)
        else:
            filters.append(arg)
        index += 1
    return filters


def vitest_selection(arguments):
    return all(arg.startswith("src/") for arg in selection_filters(arguments, VITEST_FLAGS, "den:test:digest"))


def unmatched_vitest_filters(filters):
    """Vitest keeps test files whose Den-relative path contains a filter, ignoring case."""
    files = [path.relative_to(DEN).as_posix().lower() for pattern in ("*.test.ts", "*.test.tsx")
             for path in (DEN / "src").rglob(pattern)]
    unmatched = []
    for arg in filters:
        text = LINE_SUFFIX.sub("", arg)
        if Path(text).is_absolute() and Path(text).is_relative_to(DEN):
            text = Path(text).relative_to(DEN).as_posix()
        text = text.removeprefix("./").lower()
        if not any(text in path for path in files):
            unmatched.append(arg)
    return unmatched


def unmatched_playwright_filters(filters):
    """Playwright keeps web-project specs whose absolute path a filter matches as a case-insensitive regex."""
    files = [str(path) for path in (DEN / "e2e").rglob("*.spec.ts") if not path.name.endswith(".desktop.spec.ts")]
    unmatched = []
    for arg in filters:
        text = LINE_SUFFIX.sub("", arg)
        literal = re.fullmatch(r"/(.*)/([gi]*)", text)
        try:
            pattern = re.compile(literal[1], re.I if "i" in literal[2] else 0) if literal else re.compile(text, re.I)
        except re.error:
            # A JavaScript expression Python cannot read is Playwright's to judge.
            continue
        if not any(pattern.search(path) for path in files):
            unmatched.append(arg)
    return unmatched


def host_glibc():
    """The running C library's version when it is glibc, else None (macOS, musl)."""
    try:
        value = os.confstr("CS_GNU_LIBC_VERSION")
    except (AttributeError, ValueError, OSError):
        return None
    return value.split()[1] if value and value.startswith("glibc ") else None


def version_numbers(version):
    return tuple(int(part) for part in re.findall(r"\d+", version))


def shell_floor_refusal(names, glibc=None):
    """Why this host cannot run a requested target that launches the Den shell or its sidecar, or None.

    Below the floor the engine refuses to start, so a browser suite would time out test by test."""
    data = catalog()

    def launches(name):
        return name in data["den_shell"] or any(launches(child) for child in data["groups"].get(name, []))

    blocked = [name for name in names if launches(name)]
    glibc = glibc or host_glibc()
    if not blocked or glibc is None:
        return None
    floor = dict(line.split() for line in PLATFORM_FLOOR.read_text().splitlines() if line.strip())["glibc"]
    if version_numbers(glibc) >= version_numbers(floor):
        return None
    return (f"this host has glibc {glibc}; the Den shell needs {floor}, so {', '.join(blocked)} cannot run here. "
            "Run it on a newer host or in CI. No verification was queued")


def declared_names(data):
    return set(data["groups"]) | set(data["go"]) | set(data["tasks"])


def validate_selection(names, arguments):
    """Arguments a target cannot consume are silently dropped by Task, so they are refused here."""
    if not arguments:
        return
    for argument in arguments:
        if argument.partition("=")[0] in INFO_ARGUMENTS:
            raise ValueError(f"{argument} after -- would run {', '.join(names) or 'the gate'} rather than describe "
                             "it; read ./task --list and scripts/verification-plan.json. No verification was queued")
    data = catalog()
    silent = [name for name in names if name in declared_names(data) and name not in data["selection"]]
    if silent:
        raise ValueError(f"{silent[0]} takes no selection arguments; everything after -- would be dropped and "
                         f"the whole target would run. Scope Go work with a target that declares a selection, "
                         f"or with test:digest. No verification was queued")
    if not any(name in data["selection"] for name in names):
        return
    if len(names) != 1:
        raise ValueError("pass verification selection arguments to one target at a time")
    grammar = data["selection"][names[0]]
    accepted = data["passthrough_arguments"].get(names[0])
    if accepted is not None and arguments not in accepted:
        raise ValueError(f"{names[0]} accepts only {' or '.join(shlex.join(item) for item in accepted)}. "
                         "No verification was queued")
    if grammar == "go":
        requested = go_selection(arguments, names[0])["packages"]
        scoped_packages(names[0], requested, data["go"][names[0]]["packages"])
        missing = missing_go_paths(requested)
        if missing:
            raise ValueError(f"{names[0]}: {' '.join(missing)} names no package directory or file under "
                             f"{GO_MODULE.name}/. No verification was queued")
    elif grammar == "vitest":
        missing = unmatched_vitest_filters(selection_filters(arguments, VITEST_FLAGS, names[0]))
        if missing:
            raise ValueError(f"{names[0]}: {' '.join(missing)} matches no test file under {DEN.name}/src. "
                             "No verification was queued")
    elif grammar == "unittest":
        if arguments == [EVERY_SUITE]:
            return
        if len(arguments) % 2 or any(
                arguments[index] != "-k" or not arguments[index + 1].strip()
                or arguments[index + 1].startswith("-") for index in range(0, len(arguments), 2)):
            raise ValueError(f"{names[0]} accepts only repeated -k <nonempty pattern> selections or {EVERY_SUITE}. "
                             "No verification was queued")
    elif grammar == "playwright":
        missing = unmatched_playwright_filters(selection_filters(arguments, PLAYWRIGHT_FLAGS, names[0]))
        if missing:
            raise ValueError(f"{names[0]}: {' '.join(missing)} matches no web-project spec under {DEN.name}/e2e. "
                             "No verification was queued")


def expand(names, cli=(), data=None):
    data = data if data is not None else catalog()
    stages = []

    def visit(name, ancestors):
        if name in ancestors:
            raise ValueError(f"cyclic verification group: {name}")
        if name in data["groups"]:
            for child in data["groups"][name]:
                visit(child, {*ancestors, name})
        elif name in data["go"]:
            recipe = data["go"][name]
            flags = go_selection(recipe.get("flags", []), name)["flags"]
            packages = recipe["packages"]
            if cli and data["selection"].get(name) == "go":
                selection = go_selection(cli, name)
                flags = [*flags, *selection["flags"]]
                packages = scoped_packages(name, selection["packages"], recipe["packages"])
            stages.append({"kind": "go", "name": name, "options": recipe["options"],
                           "exclude": recipe.get("exclude", ""), "bundled": recipe.get("bundled", False),
                           "report_all_failures": recipe.get("report_all_failures", False),
                           "packages": packages, "flags": flags})
        elif name in data["tasks"]:
            arguments = list(data["tasks"][name])
            if cli and data["selection"].get(name) in SELECTION_GRAMMARS:
                arguments.extend(["--", *cli])
            stages.append({"kind": "task", "name": name, "arguments": arguments})
        else:
            raise ValueError(f"undeclared verification target: {name}")

    for name in names:
        visit(name, set())
    return stages


def invocation_profile(names, cli=()):
    """What an invocation outside a shared batch holds for its whole run: the union of its stages'
    declarations. A target outside the queue declares nothing, so it cannot run beside a queued one."""
    from verification_resources import combine, profile
    data = catalog()
    specs = []
    for name in names or ["default"]:
        if name in data["resources"] and name not in declared_names(data):
            specs.append(data["resources"][name])
            continue
        if name not in declared_names(data):
            raise ValueError(f"{name} does not wait for admission; run it separately from queued targets")
        specs.extend(profile(stage, data) for stage in expand([name], cli if len(names) == 1 else ()))
    return combine(specs)


def request(arguments, environment):
    """Reject unknown selection flags; explicit nonshareable work keeps exclusive admission."""
    args = list(arguments or ["default"])
    separator = args.index("--") if "--" in args else len(args)
    names, cli = args[:separator], args[separator + 1:]
    if not names or any(name.startswith("-") or "=" in name for name in names):
        return None
    validate_selection(names, cli)
    data = catalog()
    if any(name in data["private"] for name in names):
        return None
    # A passthrough target forwards arguments the shared plan cannot model, so it stays exclusive.
    if cli and (len(names) != 1 or data["selection"].get(names[0]) not in SELECTION_GRAMMARS):
        return None
    if names == ["den:test:digest"] and not vitest_selection(cli):
        return None
    if cli and names[0] in data["go"] and not go_selection(cli, names[0])["shareable"]:
        return None
    # Refreshes write fixtures; replays select a retained source.
    if any(key.startswith("UPDATE_") and value not in {"", "0"} for key, value in environment.items()):
        return None
    if any(environment.get(key) for key in ("PW_TEST_REPLAY_MANIFEST", "PW_SOURCE_SNAPSHOT_COMMIT")):
        return None
    if any(flag.partition("=")[0] in EXCLUSIVE_GO_FLAGS for flag in shlex.split(environment.get("GOFLAGS", ""))):
        return None
    try:
        stages = expand(names, cli)
    except ValueError:
        return None
    return {"names": names, "stages": stages}


def compatibility(root, binary, environment):
    """`environment` is the declared execution environment, exactly what shared stages receive."""
    directory = Path(__file__).parent
    policy = directory / "ci_policy"
    files = [CATALOG, *directory.glob("verification_*.py"),
             *directory.joinpath("verification_lifecycle").glob("*.py"), directory / "test-execution.py",
             policy / "resources.py", policy / "resources.json"]
    return identity({"source": str(Path(root).resolve()), "binary": str(Path(binary).resolve()),
                     "python": [sys.executable, sys.version], "environment": environment,
                     "planner": {p.relative_to(directory).as_posix(): hashlib.sha256(p.read_bytes()).hexdigest()
                                 for p in files}})


def unscoped(stage):
    """Whether a stage runs its whole catalog recipe, not a selection from it."""
    return expand([stage["name"]]) == [stage]


def flag_tags(options, flags):
    """Build tags named by a Go recipe's options and flags."""
    tags = set()
    for index, option in enumerate(options):
        if option == "--tags" and index + 1 < len(options):
            tags.update(t for t in re.split(r"[\s,]+", options[index + 1]) if t)
    for flag in flags:
        name, _, value = flag.partition("=")
        if name == "-tags":
            tags.update(t for t in re.split(r"[\s,]+", value) if t)
    return tags


def stage_key(stage):
    if stage["kind"] == "task":
        return identity({"kind": "task", "arguments": stage["arguments"]})
    # Exclusions select packages; they do not change how an included package runs.
    return identity({k: stage[k] for k in ("kind", "options", "flags", "bundled")})


def resolve_request(member):
    names = member["plan"]["names"]
    if any(name in catalog()["private"] for name in names):
        raise ValueError("requested verification target is private in the captured source")
    args = member["arguments"]
    cli = args[args.index("--") + 1:] if "--" in args else []
    return expand(names, cli)


def selects_package(pattern, package):
    """Whether a Go package pattern names package, directly or through a `/...` tree."""
    if pattern.endswith("/..."):
        root = pattern[:-len("/...")]
        return package == root or package.startswith(root + "/")
    return pattern == package


def normalize_package_pattern(pattern):
    """Normalize a Go import path, ./relative package pattern, or .go file path to ./relative form."""
    if not pattern.startswith("./") and pattern != ".":
        module = module_path()
        if pattern == module:
            return "./"
        if pattern.startswith(module + "/"):
            pattern = "./" + pattern[len(module) + 1:]
    if pattern.endswith(".go"):
        parent = Path(pattern).parent.as_posix().lstrip("./")
        return "./" + parent if parent and parent != "." else "./"
    stripped = pattern.rstrip("/")
    if not stripped or stripped == ".":
        return "./"
    return stripped


def go_stage_modes(stage):
    """Execution modes (`full`, `integration`) active for a Go stage."""
    modes = set()
    options = stage.get("options", ())
    flags = stage.get("flags", ())
    short = "--full" not in options
    for flag in flags:
        name, sep, value = flag.partition("=")
        if name == "-short":
            if not sep:
                short = True
            else:
                low = value.lower()
                if low in {"false", "0", "f"}:
                    short = False
                elif low in {"true", "1", "t"}:
                    short = True
    if not short:
        modes.add("full")
    if "integration" in flag_tags(options, flags):
        modes.add("integration")
    return modes


def resolve_target_scope(invocations, data=None):
    """Expand `(target, arguments)` invocations into stage names, Go targets, per-target arguments, and Go packages."""
    data = data if data is not None else catalog()
    declared = set(data["groups"]) | set(data["go"]) | set(data["tasks"])
    names = set()
    go_targets = set()
    target_arguments = {}
    packages = []
    go_stages = []
    for target, raw_args in invocations:
        args = list(raw_args)
        names.add(target)
        if target in declared:
            if target in data["go"]:
                stages = expand([target], args, data=data)
            elif target in data["tasks"] and args and data["selection"].get(target) in SELECTION_GRAMMARS:
                stages = expand([target], args, data=data)
            else:
                stages = expand([target], data=data)
        else:
            stages = [{"kind": "task", "name": target}]
        for stage in stages:
            stage_name = stage["name"]
            names.add(stage_name)
            if stage["kind"] == "go":
                go_targets.add(stage_name)
                packages.extend(stage["packages"])
                go_stages.append(stage)
            elif stage_name == target:
                target_arguments.setdefault(stage_name, []).extend(args)
        if target not in data["go"]:
            target_arguments.setdefault(target, []).extend(args)
    return {"names": names, "go_targets": go_targets, "target_arguments": target_arguments,
            "packages": packages, "go_stages": go_stages}


def matching_consumers(spec, scope):
    """Return consumer specs whose target and optional argument legs match a resolved scope."""
    matched = []
    for target, req in spec.get("consumers", {}).items():
        if target not in scope["names"]:
            continue
        legs = req.get("legs", [])
        args = scope["target_arguments"].get(target, [])
        if not legs or not args or set(legs) & set(args):
            matched.append((target, req))
    return matched


def needs_declared_input(spec, scope, data=None):
    """Whether a declared input `{targets, packages, package_modes, go_recipes, consumers}` is needed by a resolved scope."""
    if spec.get("go_recipes"):
        free = (data or {}).get("provisions", {}).get("engine_free", {}).get("targets", {})
        for go_target in scope.get("go_targets", ()):
            if go_target not in free:
                return True
            legs = free[go_target]
            args = scope["target_arguments"].get(go_target, [])
            if legs and not (set(legs) & set(args)):
                return True
    for target, legs in spec.get("targets", {}).items():
        if target not in scope["names"]:
            continue
        args = scope["target_arguments"].get(target, [])
        if not legs or not args or set(legs) & set(args):
            return True
    if matching_consumers(spec, scope):
        return True
    package_modes = set(spec.get("package_modes", ()))
    if package_modes:
        candidates = [
            pattern
            for stage in scope.get("go_stages", ())
            if go_stage_modes(stage) & package_modes
            for pattern in stage.get("packages", ())
        ]
    else:
        candidates = scope["packages"]
    for pattern in candidates:
        normalized = normalize_package_pattern(pattern)
        for needed in spec.get("packages", []):
            if selects_package(normalized, needed) or selects_package(needed, normalized):
                return True
    return False


def stage_needs_portable_python(stage, packages, data=None):
    """Whether a Go stage with `packages` needs the pinned Portable Python runtime."""
    data = data if data is not None else catalog()
    spec = data.get("provisions", {}).get("portable_python")
    if not spec or stage.get("kind") != "go":
        return False
    scoped = {**stage, "packages": list(packages)}
    scope = {
        "names": {stage["name"]},
        "go_targets": {stage["name"]},
        "target_arguments": {},
        "packages": list(packages),
        "go_stages": [scoped],
    }
    return needs_declared_input(spec, scope, data=data)


def digest_command(stage, packages):
    command = ["bash", "scripts/go-test-digest.sh", *stage["options"], "--name", stage["name"],
               "--", *packages, *stage["flags"]]
    if stage_needs_portable_python(stage, packages):
        command = ["bash", "scripts/portable-python/with-portable-python.sh", "--", *command]
    if stage["bundled"]:
        command = ["bash", "scripts/with-bundled-scanners.sh", "--", *command]
    return command
