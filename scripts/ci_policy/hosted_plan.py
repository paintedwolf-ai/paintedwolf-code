"""Hosted lane catalog validation and matrix selection."""
from collections import Counter
from pathlib import Path
import re

from ci_policy.hosted_schedule import order, PRIORITIES
from ci_policy.timings import row_key
from ci_policy.native_admission import admission_runs
from ci_policy.native_impact import DEPENDENCIES as NATIVE_DEPENDENCIES
from verification_plan import EVERY_SUITE, catalog, expand

ROOT = Path(__file__).resolve().parents[2]
MODULE = "github.com/lycaon/lycaon"
PROFILES = {"fast", "check", "nightly", "release", "integration"}
GATE = "check"
FAST_GATE = "check-fast"
# The static job runs these before any lane, so the fast tier omits them.
STATIC_STAGES = {"comments:check", "test:fail-messages:check", "docs:links"}
SUITES = {"all", "behavior", "race", "performance", "fuzz", "e2e"}
SETUPS = {"verification", "shell", "harness", "frontend", "analysis"}
# A platform lane runs a check that only its platform can run, so the cross-platform check gate,
# which every development host runs, leaves it out; the merge queue runs it beside that gate.
# Each platform names the runners it may use: architecture-specific code needs each architecture.
PLATFORMS = {"linux": {"ubuntu-24.04", "ubuntu-24.04-arm"}, "macos": {"macos-15"}}
# Stages of the check gate the merge queue leaves to the pull request, which runs each against the change's
# base: lint findings, comment and failure-message rules, and changed-statement coverage. A combination of
# changes that each pass them is judged by the nightly.
QUEUE_LEAVES = {"lint:full", "arch-lint:changes", "comments:check", "test:fail-messages:check", "coverage:changes"}
# Stages that measure a change against its base, which only the fast and check profiles have. In every other
# profile a lane runs, in each one's place, the tests it measures without the measurement; one that only judges
# the change runs nothing there.
CHANGE_GATES = {"den:coverage:changes": [["den:test"]], "den:knip:changes": [],
                "scripts:coverage:changes": [["test:runner", "--", EVERY_SUITE]]}
BASED_PROFILES = {"fast", GATE}
# Change areas the change planner computes from the Go module and Den trees; the plan's `impact` section
# declares the areas paths select, and native dependencies declare their own.
COMPUTED_AREAS = {"always", "go", "go-code", "den", "den-tests"}
# Execution a lane declares in `phases`: admission's check phases, admission's test phases, the Go packages
# a change affects, or the Go packages whose source it edits. Each belongs to one lane.
PHASES = {"admission", "admission-tests", "affected-packages", "changed-packages"}
# The setup inputs a lane can need are the catalog's `provisions`, each a matrix field the verification workflow
# reads; `engine_free` names targets that run without the runtime engines every other target needs, and the
# two analysis inputs combine into the analysis setup's one choice.
ENGINE_FREE = "engine_free"
ANALYSIS = ("analysis_lint", "analysis_vulnerabilities")
# The check gate's own platform: a lane there repeating a gate stage would run it twice.
GATE_PLATFORM = "linux"


def areas():
    """Every change area a lane may declare in `changes`; the change planner selects the lanes of each area it finds."""
    return COMPUTED_AREAS | set(catalog()["impact"]["areas"]) | {value["area"] for value in NATIVE_DEPENDENCIES.values()}


def inputs():
    return [name for name in catalog()["provisions"] if name != ENGINE_FREE]


def supplemental(lane):
    """A lane beside the check gate: the merge queue or a release runs it, and the gate every development
    host runs does not."""
    return GATE not in lane["profiles"] and bool({"integration", "release"} & set(lane["profiles"]))


def profile_invocations(lane, profile):
    """The task invocations a lane runs in a profile, each a target and its own arguments."""
    if profile in BASED_PROFILES:
        return [[target] for target in lane["targets"]]
    return [invocation for target in lane["targets"] for invocation in CHANGE_GATES.get(target, [[target]])]


def profile_targets(lane, profile):
    return [invocation[0] for invocation in profile_invocations(lane, profile)]


def lanes():
    values = catalog()["ci"]
    known_areas = areas()
    taskfile = (ROOT / "Taskfile.yml").read_text()
    targets = set(re.findall(r"^  ([\w:-]+):$", taskfile, re.M))
    for name, lane in values.items():
        if not re.fullmatch(r"[a-z][a-z0-9-]*", name):
            raise ValueError(f"invalid CI lane: {name}")
        if set(lane) - {"targets", "minutes", "profiles", "suite", "setup", "runner", "workers", "shards", "priority",
                        "platform", "arguments", "admission_checks", "changes", "phases", "shard_seconds",
                        "package_seconds"}:
            raise ValueError(f"unknown CI lane fields: {name}")
        # Every target of the lane receives its arguments.
        if "arguments" in lane and (not lane["arguments"]
                                    or not all(isinstance(value, str) and value for value in lane["arguments"])):
            raise ValueError(f"CI lane {name} arguments must be non-empty strings")
        if supplemental(lane) and "test:stress" in lane["targets"]:
            if not lane.get("arguments") or not {"integration", "nightly", "release"}.issubset(lane["profiles"]):
                raise ValueError(f"CI lane {name} requires explicit scale scope and complete qualification profiles")
        changes = lane.get("changes", [])
        if (not isinstance(changes, list) or not set(changes) <= known_areas or len(set(changes)) != len(changes)
                or not changes and set(lane["profiles"]) & {"fast", "integration"}):
            raise ValueError(f"CI lane {name} needs the change areas that select it")
        if lane.get("phases", "admission") not in PHASES:
            raise ValueError(f"CI lane {name} has unknown phases")
        # A lane scoped to the change's own packages is sharded by its selection, so it declares the
        # work one shard holds and the estimate for a package nightly has not measured.
        sized = {"shard_seconds", "package_seconds"} & set(lane)
        if (lane.get("phases") == "changed-packages") != bool(sized) or sized and (
                "shards" in lane or not all(type(lane[key]) is int and lane[key] >= 1 for key in sized)
                or len(sized) != 2 or lane["shard_seconds"] >= lane["minutes"] * 60):
            raise ValueError(f"CI lane {name} sizes shards from its selection only with shard and package seconds "
                             "within its minutes")
        admission = lane.get('admission_checks', [])
        if ('admission_checks' in lane and lane.get('phases') != 'admission'
                or not isinstance(admission, list)
                or not all(isinstance(check, dict) and set(check) == {'run', 'inputs'}
                           and isinstance(check['run'], list) and check['run'] and check['run'][0] in targets
                           and all(isinstance(item, str) and item for item in check['run'])
                           and isinstance(check['inputs'], list) and check['inputs']
                           and all(isinstance(item, str) and item for item in check['inputs'])
                           for check in admission)):
            raise ValueError(f'CI lane {name} has invalid early checks: each runs a task when its input globs change')

        if lane.get("priority", "normal") not in PRIORITIES:
            raise ValueError(f"CI lane {name} has an invalid scheduling priority")
        if not lane["targets"] or not set(lane["targets"]).issubset(targets):
            raise ValueError(f"CI lane {name} must name existing task targets")
        if set(CHANGE_GATES) & set(lane["targets"]) and "arguments" in lane:
            raise ValueError(f"CI lane {name} gives its arguments to a change gate's replacement")
        if type(lane["minutes"]) is not int or not 1 <= lane["minutes"] <= 300:
            raise ValueError(f"CI lane {name} must leave time for setup and evidence upload")
        if not lane["profiles"] or not set(lane["profiles"]).issubset(PROFILES):
            raise ValueError(f"invalid CI profiles: {name}")
        if lane["suite"] not in SUITES or lane.get("setup") not in SETUPS:
            raise ValueError(f"invalid CI setup or suite: {name}")
        if lane["setup"] == "frontend" and not set(lane["targets"]) | set(profile_targets(lane, "integration")) <= ({
                "den:typecheck", "den:lint", "den:test", "den:coverage:changes", "den:knip:changes"}):
            raise ValueError(f"CI lane {name} requires toolchains outside frontend setup")
        if lane["setup"] == "analysis" and not set(lane["targets"]).issubset({
                "lint:fast", "lint:full", "lint:deadcode", "lint:vuln", "lint:vuln:fresh", "comments:check",
                "test:fail-messages:check", "arch-lint:changes"}):
            raise ValueError(f"CI lane {name} requires inputs outside Go analysis setup")
        # Only a platform lane runs on its platform's other runners.
        if lane.get("runner", "macos-15") not in {"macos-15", "ubuntu-24.04"} | PLATFORMS.get(lane.get("platform"), set()):
            raise ValueError(f"unsupported CI runner: {name}")
        if "workers" in lane and (type(lane["workers"]) is not int or not 1 <= lane["workers"] <= 8):
            raise ValueError(f"CI lane {name} workers must be an integer from 1 through 8")
        if "shards" in lane and (type(lane["shards"]) is not int or not 2 <= lane["shards"] <= 8):
            raise ValueError(f"CI lane {name} shards must be an integer from 2 through 8")
        if "platform" in lane and (lane["platform"] not in PLATFORMS
                                   or lane.get("runner", "ubuntu-24.04") not in PLATFORMS[lane["platform"]]
                                   or set(lane["profiles"]) & {"fast", GATE}):
            raise ValueError(f"CI lane {name} is a platform lane on its platform's runners, outside the fast and {GATE} tiers")
    replacements = {invocation[0] for invocations in CHANGE_GATES.values() for invocation in invocations}
    if not replacements <= targets:
        raise ValueError(f"change gates are replaced by targets nothing declares: {sorted(replacements - targets)}")
    for phase in PHASES:
        if sum(lane.get("phases") == phase for lane in values.values()) > 1:
            raise ValueError(f"CI phases {phase} belong to one lane")
    validate_provisions(values, targets)
    validate_areas(values)
    expected = Counter(stage["name"] for stage in expand([GATE]))
    actual = Counter(stage["name"] for lane in values.values() if GATE in lane["profiles"]
                     for stage in expand(lane["targets"]))
    if actual != expected:
        raise ValueError(f"CI {GATE} profile differs from the {GATE} gate: "
                         f"missing={expected - actual}, extra={actual - expected}")
    fast = Counter(stage["name"] for lane in values.values() if "fast" in lane["profiles"]
                   for stage in expand(lane["targets"]))
    expected_fast = Counter(stage['name'] for stage in expand([FAST_GATE])
                            if stage['name'] != 'licenses:notices' and stage['name'] not in STATIC_STAGES)
    # Hosted PRs judge every base-relative check, including those the shorter local gate omits.
    for name in CHANGE_GATES.keys() & expected.keys():
        expected_fast.setdefault(name, 1)
    if fast != expected_fast:
        raise ValueError(f"CI fast tier must run the required {FAST_GATE} stages and change gates once each: {dict(fast)}")
    expected_check = Counter(stage["name"] for stage in expand([GATE]))
    expected = Counter(stage["name"] for stage in stages_of([replacement[0] for name in expected_check.elements()
                                                             for replacement in CHANGE_GATES.get(name, [[name]])])
                       if stage["name"] not in QUEUE_LEAVES)
    actual = Counter(stage["name"] for lane in values.values() if "integration" in lane["profiles"] and not supplemental(lane)
                     for stage in stages_of(profile_targets(lane, "integration")))
    if actual != expected:
        raise ValueError(f"integration partition differs from check: {expected - actual}, {actual - expected}")
    unjudged = (QUEUE_LEAVES | set(CHANGE_GATES)) & set(expected_check) - set(fast) - STATIC_STAGES
    if unjudged:
        raise ValueError(f"the merge queue leaves stages no pull request runs: {sorted(unjudged)}")
    platform = {stage["name"] for lane in values.values() if lane.get("platform") == GATE_PLATFORM
                for stage in expand(lane["targets"])}
    repeated = platform & {stage["name"] for stage in expand([GATE])}
    if repeated:
        raise ValueError(f"platform lanes repeat {GATE} stages: {sorted(repeated)}")
    for name, lane in values.items():
        if ("check" in lane["profiles"] or "release" in lane["profiles"] and supplemental(lane)) and "nightly" not in lane["profiles"]:
            raise ValueError(f"nightly must include qualification lane {name}")
    stress = Counter(package for lane in values.values()
                     if "nightly" in lane["profiles"] and "test:stress" in lane["targets"]
                     for package in lane.get("arguments", catalog()["go"]["test:stress"]["packages"]))
    expected_stress = Counter(catalog()["go"]["test:stress"]["packages"])
    if stress != expected_stress:
        raise ValueError(f"nightly stress partition differs: {expected_stress - stress}, {stress - expected_stress}")
    return values


def validate_areas(values):
    """Every area the plan selects by path is one a lane declares, so no input glob selects nothing; an area
    reached through lane arguments has a lane that passes Go packages."""
    named = {area for lane in values.values() for area in lane.get("changes", [])}
    for name, area in catalog()["impact"]["areas"].items():
        if name not in named:
            raise ValueError(f"impact area {name} selects no CI lane")
        if area.get("lane_arguments") and not any(name in lane.get("changes", []) and lane.get("arguments")
                                                  for lane in values.values()):
            raise ValueError(f"impact area {name} is reached through lane arguments no lane declares")


def lanes_of(values, selected):
    """The lanes a change in any of the `selected` areas selects."""
    return {name for name, lane in values.items() if set(lane.get("changes", [])) & set(selected)}


def max_parallel(profile):
    """Jobs a profile's matrix runs at once; the catalog's capacity table bounds every hosted class."""
    caps = catalog()["capacity"]["max_parallel"]
    if set(caps) != PROFILES or not all(type(cap) is int and cap >= 1 for cap in caps.values()):
        raise ValueError("every CI profile declares a positive maximum of parallel jobs")
    if profile not in PROFILES:
        raise ValueError(f"unsupported CI profile: {profile}")
    return caps[profile]


def selects_package(pattern, package):
    """Whether a Go package pattern names package, directly or through a `/...` tree."""
    if pattern.endswith("/..."):
        root = pattern[:-len("/...")]
        return package == root or package.startswith(root + "/")
    return pattern == package


def stages_of(targets):
    """A lane's stages; a Task target the catalog does not plan runs as itself."""
    declared = set(catalog()["groups"]) | set(catalog()["go"]) | set(catalog()["tasks"])
    return [stage for target in targets
            for stage in (expand([target]) if target in declared else [{"kind": "task", "name": target}])]


def provisioned(lane, profile=GATE):
    """The setup inputs a lane needs in a profile, derived from the targets and Go packages it runs.
    A target's provision may apply only to some of its arguments, such as one leg of a script."""
    invocations = profile_invocations(lane, profile)
    stages = stages_of([invocation[0] for invocation in invocations])
    names = {invocation[0] for invocation in invocations} | {stage["name"] for stage in stages}
    arguments = lane.get("arguments", []) or [argument for invocation in invocations for argument in invocation[2:]]
    packages = [package for stage in stages if stage["kind"] == "go"
                for package in (arguments or stage["packages"])]

    def needs(provision):
        if any(target in names and (not legs or not arguments or set(legs) & set(arguments))
               for target, legs in provision["targets"].items()):
            return True
        return any(selects_package(pattern, needed) for pattern in packages for needed in provision.get("packages", []))

    provisions = catalog()["provisions"]
    result = {name: needs(provisions[name]) for name in inputs()}
    free = provisions.get(ENGINE_FREE, {"targets": {}})["targets"]
    result["runtime_engines"] = not all(name in free and (not free[name] or set(free[name]) & set(arguments))
                                        for name in names)
    return result


def validate_provisions(values, targets):
    """Each provision names real targets and packages, and some lane needs it."""
    declared = targets | set(catalog()["groups"]) | set(catalog()["go"]) | set(catalog()["tasks"])
    workflow = (ROOT / ".github" / "workflows" / "verification.yml").read_text()
    unread = sorted(name for name in inputs() if name not in ANALYSIS and f"matrix.{name}" not in workflow)
    if unread:
        raise ValueError(f"the verification workflow reads no matrix field for provisions {', '.join(unread)}")
    needed = {name: False for name in catalog()["provisions"]}
    for name, provision in catalog()["provisions"].items():
        missing = sorted(set(provision["targets"]) - declared)
        missing += [package for package in provision.get("packages", [])
                    if not (ROOT / "lycaon" / package.removeprefix("./")).is_dir()]
        if missing:
            raise ValueError(f"provision {name} names what nothing declares: {', '.join(missing)}")
    for lane in values.values():
        for profile in lane["profiles"]:
            for name, used in provisioned({**lane, "arguments": []}, profile).items():
                if name in needed:
                    needed[name] = needed[name] or used
            if ENGINE_FREE in needed:
                # The engine-free declaration serves a lane that runs without the engines.
                needed[ENGINE_FREE] = needed[ENGINE_FREE] or not provisioned(lane, profile)["runtime_engines"]
    unused = sorted(name for name, used in needed.items() if not used)
    if unused:
        raise ValueError(f"no lane runs what these provisions serve: {', '.join(unused)}")


def matrix(profile, suite="all", scope=None, platform=False, timings=None):
    """A profile's lanes; `platform` keeps only its platform lanes, for a run whose other lanes another gate covers."""
    if profile not in PROFILES or suite not in SUITES or profile != "nightly" and suite != "all":
        raise ValueError(f"unsupported CI selection: {profile}/{suite}")
    values = lanes()
    selected = {name for name, lane in values.items() if supplemental(lane)} if platform else set(values)
    prose = False
    if profile in {"fast", "integration"} and scope is not None:
        from ci_policy.impact import docs_only, fast_lanes, selected_lanes
        selected &= (fast_lanes if profile == "fast" else selected_lanes)(scope, values)
        prose = docs_only(scope.get("paths", []))
    result = []
    for name, lane in values.items():
        if name not in selected:
            continue
        if profile not in lane["profiles"] or suite != "all" and lane["suite"] not in {"all", suite}:
            continue
        if profile == "nightly" and suite != "all" and lane["suite"] == "all" and GATE in lane["profiles"]:
            continue
        if not profile_invocations(lane, profile):
            continue
        count = lane.get("shards", 1)
        shares = [[]] * count
        if lane.get("phases") == "changed-packages" and scope is not None:
            from ci_policy.impact import changed_packages
            shares = selection_shards(lane, changed_packages({"paths": scope.get("paths", [])}), timings,
                                      max_parallel(profile))
            count = len(shares)
        needs = provisioned(lane, profile)
        if lane.get("phases") == "admission":
            # The early checks a change selects run in this lane, so they need what their targets declare.
            for run in admission_runs(lane, scope):
                early = provisioned({"targets": run[:1], "arguments": run[2:] if run[1:2] == ["--"] else run[1:]},
                                    profile)
                needs = {name: used or name != "runtime_engines" and early[name] for name, used in needs.items()}
        ci_input_profile = "go-tests" if lane.get("phases") == "admission-tests" else "verification"
        for index in range(1, count + 1):
            result.append({"lane": name, "packages": shares[index - 1],
                           "timing_row": row_key(name, f"{index}/{count}" if count > 1 else ""),
                           "shard": f"{index}/{count}" if count > 1 else "",
                           "minutes": lane["minutes"], "step_minutes": lane["minutes"] + 1, "job_minutes": lane["minutes"] + 30,
                           "setup": lane["setup"],
                           "ci_input_profile": ci_input_profile,
                           **{name: used for name, used in needs.items() if name not in ANALYSIS},
                           "analysis": {(True, True): "all", (True, False): "lint", (False, True): "vulnerabilities",
                                        (False, False): "none"}[tuple(needs.get(name, False) for name in ANALYSIS)],
                           "runner": lane.get("runner", "ubuntu-24.04")})
    # Only a pull request of prose alone has no lane: the static job verifies it.
    if not result and not prose:
        raise ValueError("CI selection contains no verification")
    return {"include": order(result, values, timings)}


def selection_shards(lane, packages, timings, limit):
    """The lane's packages dealt into as many shards as their race durations fill, each within the lane's
    shard seconds and no more than `limit`. Nightly's race measurements weigh each package; one it has not
    measured counts as the median measured one, or as the lane's package seconds before any measurement."""
    from verification_execute import shard_packages
    measured = {name.removeprefix(MODULE + "/"): seconds
                for name, seconds in ((timings or {}).get("race_packages") or {}).items()
                if type(seconds) in (int, float) and seconds >= 0}
    weights = {"./" + name: seconds for name, seconds in measured.items()}
    default = sorted(measured.values())[len(measured) // 2] if measured else lane["package_seconds"]
    total = sum(weights.get(package, default) for package in packages)
    count = max(1, min(len(packages), limit, -(-int(total) // lane["shard_seconds"])))
    if count == 1:
        return [list(packages)]
    durations = {package: weights.get(package, default) for package in packages}
    return [shard_packages(packages, f"{index}/{count}", durations) for index in range(1, count + 1)]


def invocation(targets):
    """Expand private groups, which Task refuses to run by name, into their members."""
    plan = catalog()
    private = set(plan.get("private", []))
    return [member for target in targets
            for member in (plan["groups"][target] if target in private else [target])]
