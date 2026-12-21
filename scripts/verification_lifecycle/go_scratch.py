"""Place measured Go test fixtures within the binary's share of a shared-host grant."""

from contextlib import contextmanager, ExitStack
import json
import os
from pathlib import Path
import sys

from verification_lifecycle.go_flags import go_flags

MIB = 1 << 20
SHM = Path("/dev/shm")
POLICY = "PW_TEST_PACKAGE_SCRATCH"


def validate_scratch(recipe):
    rules = recipe.get("scratch_mib", {})
    if not isinstance(rules, dict) or any(
            not package or not isinstance(limits, dict) or set(limits) != {"files", "rss"} or
            not all(type(n) is int and n > 0 for n in limits.values()) for package, limits in rules.items()):
        raise ValueError("Go scratch requires positive file and resident memory estimates in MiB")


def stage_scratch(recipes, peers):
    """Only use memory when every consumer of that particular binary agrees."""
    selected = {}
    for _, stage, packages, _ in peers:
        recipe = recipes.get(stage["name"], {})
        validate_scratch(recipe)
        rules = recipe.get("scratch_mib", {})
        for package in packages:
            rule = rules.get(package)
            if selected.setdefault(package, rule) != rule:
                selected[package] = None
    return json.dumps({p: r for p, r in selected.items() if r})


def scratch_filesystems(tmpdir):
    """Identify Linux mounts by device, without publishing paths or running another process."""
    try:
        mounts = Path("/proc/self/mountinfo").read_bytes().splitlines()
    except OSError:
        return {}
    devices = {}
    for line in mounts:
        fields, _, details = line.partition(b" - ")
        if details:
            devices[fields.split()[2]] = details.split()[0].decode("ascii", "replace")
    types = {}
    for name, path in (("tmpdir", tmpdir), ("shm", SHM)):
        try:
            device = os.stat(path).st_dev
        except OSError:
            continue
        key = f"{os.major(device)}:{os.minor(device)}".encode()
        if key in devices:
            types[name] = devices[key]
    return types


def fallback(env, rule, workers):
    if sys.platform != "linux":
        return "platform"
    if env.get("CI") or env.get("GITHUB_ACTIONS") or env.get("PW_TEST_HOST", "shared") != "shared":
        return "host"
    if workers * 2048 < rule["rss"] + rule["files"]:
        return "grant"
    if not env.get("TMPDIR"):
        return "no_run_directory"
    types = scratch_filesystems(env["TMPDIR"])
    if "tmpdir" not in types or "shm" not in types:
        return "unavailable"
    if types["tmpdir"] == "tmpfs":
        return "already_memory"
    if types["shm"] != "tmpfs":
        return "filesystem"
    space = os.statvfs(SHM)
    if space.f_flag & (os.ST_NOEXEC | os.ST_RDONLY):
        return "mount_options"
    if space.f_frsize * space.f_bavail < rule["files"] * MIB:
        return "space"
    return None


@contextmanager
def binary_scratch(env, package, child, race):
    """Acquire before fork. Errors in the test or teardown must never trigger a retry."""
    rule = json.loads(env.get(POLICY, "{}")).get(package)
    if not rule:
        yield child, {"storage": "default", "reason": "recipe"}
        return

    with ExitStack() as stack:
        decision = {"storage": "default", "budget_mib": rule}
        try:
            workers = int(child.get("GOMAXPROCS", "1"))
            reason = "race" if race or go_flags(env).race else fallback(env, rule, workers)
            if reason is None:
                from verification_lifecycle import run_lease
                root = run_lease.memory_root(create=True)
                directory, fd = stack.enter_context(run_lease.operation_temp("go", root))
                os.set_inheritable(fd, True)
                child = run_lease.temp_environment(child, directory)
                decision["storage"] = "tmpfs"
            else:
                decision["reason"] = reason
        except OSError as error:
            decision.update(reason="unavailable", errno=error.errno)
        yield child, decision
