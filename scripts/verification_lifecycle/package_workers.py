"""Divide a Go stage's grant between build actions and package test binaries."""

import json
import math

from verification_lifecycle.go_flags import go_flags


def package_workers(workers, packages, durations):
    """Return -p, the build width, and test binary widths differing from it.

    Go can start any mix of builds and tests up to -p. Each action takes one
    slot. Reserve every extra test worker up front, including for packages
    still compiling, so even all the wider binaries can run together.
    """
    slots = min(len(packages), workers)
    share = workers // slots
    uniform = slots, share, {}
    measured = {p: durations[p] for p in packages if p in durations and math.isfinite(durations[p])
                and durations[p] >= 0}
    if len(measured) < 2 or slots == 1:
        return uniform

    # Leave unmeasured packages their original share. A package dominates
    # when its time exceeds a full slot's share of the measured work.
    unknown = set(packages) - measured.keys()
    available = workers - len(unknown) * (share - 1)
    total = sum(measured.values())
    measured_workers = workers - len(unknown) * share if len(packages) <= workers else workers
    if not total or max(measured.values()) * measured_workers < total * (share + 1):
        # Even a modest skew can use the remainder of a division into equal slots.
        spare = workers % slots
        if spare and len(set(measured.values())) > 1:
            longest = sorted(measured, key=lambda p: (-measured[p], p))[:spare]
            return slots, share, {p: share + 1 for p in longest}
        return uniform

    # Preserve at least half the build slots even on a very skewed history.
    # Give the next worker to the longest remaining projected package.
    widths = {p: share for p in unknown}
    widths.update(dict.fromkeys(measured, 1))
    minimum = min(slots, max(2, (workers + 1) // 2))
    while available > minimum:
        package = max(measured, key=lambda p: (measured[p] / widths[p], p))
        if measured[package] * measured_workers < total * (widths[package] + 1):
            break
        widths[package] += 1
        available -= 1
    if max(widths.values()) <= share:
        return uniform
    return min(slots, available), 1, {p: n for p, n in widths.items() if n > 1}


GO_CONCURRENCY_ENV_VARS = ("GO_TEST_P", "GO_TEST_PARALLEL", "GOMAXPROCS")


def allocate(environment, workers, packages, durations, race, flags=()):
    """Leave explicit limits and race-specific package caps in force."""
    env = dict(environment)
    env.pop("PW_TEST_PACKAGE_WORKERS", None)
    explicit = set(GO_CONCURRENCY_ENV_VARS).intersection(env)
    if not race and not go_flags(env, flags).fixed_width and not explicit:
        slots, width, overrides = package_workers(workers, packages, durations)
        if overrides:
            env.update(GO_TEST_P=str(slots), GOMAXPROCS=str(width),
                       PW_TEST_PACKAGE_WORKERS=json.dumps(overrides))
    return env


def binary_limits(environment, package, arguments):
    """Go forwards test flags to the binary as -test.name=value, including those from GOFLAGS."""
    widths = json.loads(environment.get("PW_TEST_PACKAGE_WORKERS", "{}"))
    workers = int(environment["GOMAXPROCS"])
    if widths:
        workers = widths.get(package, workers)
    else:
        workers = min(workers, int(environment["GO_TEST_PARALLEL"]))
    forwarded = []
    for argument in arguments:
        if argument.startswith("-test.parallel="):
            workers = min(workers, int(argument.split("=", 1)[1]))
        else:
            forwarded.append(argument)
    if workers < 1:
        raise ValueError("test concurrency must be positive")
    return workers, [f"-test.parallel={workers}", *forwarded]


class PackageTail:
    """Watch a fixed selection until every build has reached a binary or settled."""

    def __init__(self, packages):
        self.pending = set(packages)
        self.running = {}

    def started(self, package, workers):
        # A terminal event can arrive through the Go stream before we read
        # the wrapper's launch record. Never put a settled package back.
        if package in self.pending and type(workers) is int and workers > 0:
            self.pending.remove(package)
            self.running[package] = workers

    def observe(self, event):
        # Go's start can precede the binary launch. Only the wrapper has
        # the final width. Skips and build failures also settle packages without tests.
        if "Test" in event:
            return
        action = event.get("Action")
        if action == "build-fail":
            import_path = event.get("ImportPath")
            package = import_path.split(" [", 1)[0] if isinstance(import_path, str) else event.get("Package")
        elif action in ("pass", "skip", "fail"):
            package = event.get("Package")
        else:
            return
        if isinstance(package, str):
            self.pending.discard(package)
            self.running.pop(package, None)

    def bound(self):
        # Leave the final grant in place through evidence publication and cleanup.
        if self.pending or not self.running:
            return None
        return sum(self.running.values())
