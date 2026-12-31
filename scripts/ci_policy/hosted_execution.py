"""Hosted lane execution, resource evidence, and queue cleanup."""
import json
import math
import os
import re
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import time

from artifact_paths import artifact_root
from ci_policy.evidence import oom_events, classify
from ci_policy import hosted_plan, ready_scope, timings, verification_report
from verification_lifecycle.backstop import DEADLINE_ENV

ROOT = Path(__file__).resolve().parents[2]


def task_json(arguments):
    """Run a queue control through ./task and parse the JSON it prints after Task's command echo."""
    result = subprocess.run(["./task", *arguments], cwd=ROOT, capture_output=True, text=True)
    output = result.stdout[result.stdout.find("{"):] if "{" in result.stdout else ""
    return result.returncode, json.loads(output) if output else None


def release_leftover_requests(step):
    """A hosted runner serves one job; withdraw its abandoned queue requests."""
    if os.environ.get("GITHUB_ACTIONS") != "true":
        raise ValueError("release withdraws every queued request, which is only this job's own on a hosted runner")
    _, status = task_json(["test:status"])
    requests = [entry for entry in status["runs"] if entry.get("kind") == "request"]
    unreleased = []
    for entry in requests:
        code, value = task_json(["test:cancel", "--", entry["ticket"], "--force",
                                 "--reason", f"{entry['name']} outlived the {step} step"])
        print(f"cancelled {entry['name']} ({entry['ticket']}): {json.dumps(value, sort_keys=True)}", flush=True)
        if code != 0:
            unreleased.append(entry["ticket"])
    return unreleased


def resource_line():
    """Memory, disk, and the largest processes, for diagnosing a runner that disappears mid-lane."""
    meminfo = dict(line.split(":", 1) for line in Path("/proc/meminfo").read_text().splitlines())
    mib = {key: int(meminfo[key].split()[0]) // 1024 for key in ("MemAvailable", "SwapFree")}
    disks = {where: shutil.disk_usage(where).free // 2**30 for where in sorted({"/", tempfile.gettempdir()})}
    processes = []
    for status in Path("/proc").glob("[0-9]*/status"):
        try:
            fields = dict(line.split(":", 1) for line in status.read_text().splitlines() if ":" in line)
        except OSError:
            continue
        if "VmRSS" in fields:
            processes.append((int(fields["VmRSS"].split()[0]) // 1024, fields["Name"].strip(), status.parent.name))
    top = ", ".join(f"{name}[{pid}] {rss} MiB" for rss, name, pid in sorted(processes, reverse=True)[:4])
    free = ", ".join(f"{where} {gib} GiB" for where, gib in disks.items())
    return (f"runner resources: available {mib['MemAvailable']} MiB, swap free {mib['SwapFree']} MiB; "
            f"disk free {free}; largest {top}")


def sample_resources(stop, interval=60):
    while not stop.wait(interval):
        print(resource_line(), flush=True)


def combined_exit(current, result):
    """A failed check stays failed when a later phase is merely unverified."""
    return 1 if 1 in (current, result) else current or result


def lane_commands(name, lane, profile, scope, goos=None):
    """The commands a lane runs in a profile for a change scope, and the Go packages it selected there.
    `goos` names the runner's system when it is not this one."""
    invocations = hosted_plan.profile_invocations(lane, profile)
    targets = [invocation[0] for invocation in invocations]
    command = ["./task", *hosted_plan.invocation(targets)]
    if "arguments" in lane:
        command += ["--", *lane["arguments"]]
    packages = None
    phases = lane.get("phases")
    if scope and phases == "affected-packages":
        from ci_policy.impact import go_scope
        selected = go_scope(scope)
        if selected:
            command += ["--", *selected]
            packages = selected
    if phases == "changed-packages":
        from ci_policy.impact import buildable, changed_packages
        # A diagnostic or a missing comparison runs the full recipe. A known selection
        # still has to yield runnable packages, even when this job has only one share.
        share = planned_share()
        if share or scope and (scope["paths"] or not scope["full"]):
            packages = buildable(share or changed_packages(scope), recipe_tags(targets[0]), goos)
            if not packages:
                raise ValueError(f"CI lane {name} found no changed Go package that builds on this runner")
            command += ["--", *packages]
    commands = [command]
    # A selection reaches one target at a time, so a lane's arguments run as one phase per target.
    if "arguments" in lane and len(hosted_plan.invocation(targets)) > 1:
        commands = [["./task", target, "--", *lane["arguments"]] for target in hosted_plan.invocation(targets)]
    elif any(len(invocation) > 1 for invocation in invocations):
        commands = [["./task", *invocation] for invocation in invocations]
    if phases == "admission":
        commands = ready_scope.check_phases(hosted_plan.invocation(targets), scope)
    elif phases == "admission-tests":
        commands, packages = ready_scope.test_phases(scope)
    return commands, packages


def planned_share():
    """The packages the plan gave this job, as the workflow passes its matrix row."""
    share = json.loads(os.environ.get("PW_CI_SHARD_PACKAGES") or "null")
    if share is not None and (not isinstance(share, list) or not all(isinstance(name, str) for name in share)):
        raise ValueError("PW_CI_SHARD_PACKAGES must be a list of Go packages")
    return share


def recipe_tags(target):
    """The build tags a Go recipe compiles with."""
    from verification_plan import catalog
    options = catalog()["go"][target]["options"]
    return options[options.index("--tags") + 1].split(",") if "--tags" in options else []


def run_lane(name, shard="", clock=time.monotonic, profile=hosted_plan.GATE):
    lane = hosted_plan.lanes()[name]
    # The lane's minutes are its one time limit, counted from here across every phase.
    deadline = clock() + lane["minutes"] * 60
    count = lane.get("shards", 1)
    # A lane sharded by its selection receives its share from the plan, not a fixed shard count.
    by_selection = lane.get("phases") == "changed-packages"
    if by_selection and shard and not re.fullmatch(r"([1-9][0-9]*)/([1-9][0-9]*)", shard):
        raise ValueError(f"CI lane {name} shard must be k/N; got {shard!r}")
    if not by_selection and ((shard == "") != (count == 1)
                             or shard and shard not in {f"{k}/{count}" for k in range(1, count + 1)}):
        raise ValueError(f"CI lane {name} has {count} shard(s); got {shard!r}")
    invocations = hosted_plan.profile_invocations(lane, profile)
    targets = [invocation[0] for invocation in invocations]
    scope = None
    if os.environ.get("PW_CI_AFFECTED") == "1" or "budgets" in targets:
        from ci_policy.impact import change
        scope = change()
    directory = artifact_root(ROOT) / "ci"
    directory.mkdir(parents=True, exist_ok=True)
    path = directory / "run.json"
    record = {"lane": name, "shard": shard, "targets": targets, "started_at": time.time(), "status": "running", "scope": scope}
    record['identity'] = {'run': os.environ.get('GITHUB_RUN_ID', ''),
                          'attempt': os.environ.get('GITHUB_RUN_ATTEMPT', ''),
                          'sha': os.environ.get('GITHUB_SHA', '')}
    try:
        record['job_started_at'] = float(os.environ['PW_CI_JOB_STARTED_AT'])
    except (KeyError, ValueError):
        record['job_started_at'] = None
    record["oom_before"] = oom_events()
    path.write_text(json.dumps(record, indent=2) + "\n")
    environment = dict(os.environ)
    # Admission and preparation consume this same budget; a child must not restart it.
    environment[DEADLINE_ENV] = str(deadline)
    if scope and scope["base"]:
        environment["PW_CHANGE_BASE"] = scope["base"]
    # Memory-heavy lanes cap process parallelism.
    if "workers" in lane:
        environment["PW_TEST_WORKERS"] = str(lane["workers"])
    # Shards use the plan's shared package weights.
    measured = environment.pop("PW_CI_PACKAGE_TIMINGS", "")
    if shard and not by_selection:
        environment["PW_GO_SHARD"] = shard
        if measured:
            weights = directory / "package-weights.json"
            weights.write_text(measured)
            environment["PW_GO_TIMINGS"] = str(weights)
    # Resource samples survive runner loss in the live log.
    stop = threading.Event()
    if os.environ.get("PW_TEST_HOST") == "dedicated" and Path("/proc/meminfo").exists():
        threading.Thread(target=sample_resources, args=(stop,), daemon=True).start()
    try:
        code = 0
        record["phases"] = []
        commands, packages = lane_commands(name, lane, profile, scope)
        if packages is not None or lane.get("phases") == "admission-tests":
            record["packages"] = packages
        # Every phase runs, so one run reports every failure and repairs need not rediscover them one at a time.
        environment["PW_TEST_KEEP_GOING"] = "1"
        # Each phase deals its own packages, so the shards carry their loads from one phase to the next.
        # Every shard derives the same loads; only a phase that failed before its selection lacks them.
        loads = [0.0] * int(shard.partition("/")[2]) if shard and not by_selection and len(commands) > 1 else None
        loads_path = directory / "shard-loads.json"
        if loads is not None:
            environment["PW_GO_SHARD_LOADS"] = str(loads_path)
        for command in commands:
            # A signal is the job being torn down, not a check's result, so nothing further can report.
            if code < 0:
                break
            phase = {"command": command, "started_at": time.time()}
            record["phases"].append(phase)
            path.write_text(json.dumps(record, indent=2) + "\n")
            if loads is not None:
                loads_path.write_text(json.dumps({"before": loads}) + "\n")
            # Each phase's watchdog gets what is left, so it reports a hang before the job limit does.
            left = str(max(1, math.ceil(deadline - clock())))
            result = subprocess.call(command, cwd=ROOT, env={"PW_GO_TEST_TIMEOUT_SECONDS": left,
                                                             "PW_VITEST_TIMEOUT_SECONDS": left, **environment})
            phase.update(exit_code=result, finished_at=time.time())
            if loads is not None:
                loads = json.loads(loads_path.read_text()).get("after", loads)
            code = combined_exit(code, result)
            if result < 0:
                break
    except (subprocess.SubprocessError, OSError, ValueError) as error:
        code = combined_exit(code, 2)
        record["execution_error"] = {"type": type(error).__name__, "message": str(error)}
        if isinstance(error, subprocess.CalledProcessError):
            record["execution_error"].update(command=error.cmd, exit_code=error.returncode, stderr=error.stderr)
    finally:
        stop.set()
    record["oom_after"] = oom_events()
    record.update(finished_at=time.time(), exit_code=code,
                  status="passed" if code == 0 else "failed" if code == 1 else "unverified")
    record["classification"] = classify(record, verification_report.failures(artifact_root(ROOT)))
    path.write_text(json.dumps(record, indent=2) + "\n")
    timings.record(artifact_root(ROOT), record)
    return code
