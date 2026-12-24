"""Keep Go export data available to readers across independent scheduler queues."""

from contextlib import contextmanager
from functools import cache
import os
from pathlib import Path
import subprocess
import sys

from verification_lifecycle.custody import lease_holders
from verification_state import read_state, write_json

LOCK = ".paintedwolf-cache.lock"
EVICTION_LOCK = ".paintedwolf-cache-eviction.lock"
HISTORY = ".paintedwolf-cache-trim.json"


@cache
def report_unavailable():
    print("Could not resolve GOCACHE. Go cache maintenance and locking are unavailable.", file=sys.stderr)


def cache_root(environment):
    try:
        value = environment.get("GOCACHE") or subprocess.check_output(
            ["go", "env", "GOCACHE"], env=environment, stderr=subprocess.PIPE, text=True, timeout=30).strip()
        return Path(value).resolve() if value and value != "off" else None
    except (OSError, subprocess.SubprocessError, ValueError, RuntimeError):
        # A task that never invokes Go can still run without a toolchain.
        report_unavailable()
        return None


@contextmanager
def eviction_lock(root):
    """One eviction at a time. Builds neither take this lock nor wait for it."""
    import fcntl
    with (root / EVICTION_LOCK).open("a+b") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            yield False
            return
        yield True


def elapsed_seconds(text):
    """Parse the [[days-]hours:]minutes:seconds that ps prints for a running time."""
    days, _, clock = text.rpartition("-")
    seconds = 0
    for part in clock.split(":"):
        seconds = seconds * 60 + int(part)
    return int(days or 0) * 86400 + seconds


def oldest_reader_started(root, now):
    """When the longest-running process that holds the cache started, or `now` without one.

    A stage's supervisor holds the cache for as long as the stage runs, so it is older than
    every lookup of that stage.
    """
    try:
        holders = lease_holders(root / LOCK)
    except FileNotFoundError:
        return now
    if not holders:
        return now
    listing = subprocess.run(["ps", "-o", "etime=", "-p", ",".join(map(str, sorted(holders)))],
                             text=True, capture_output=True, timeout=30)
    # ps reports 1 when every listed process has exited.
    if listing.returncode not in {0, 1}:
        raise OSError(f"Could not read the running time of the Go cache's readers: {listing.stderr.strip()}")
    ages = [elapsed_seconds(row) + 1 for row in listing.stdout.split()]
    return now - max(ages, default=0)


@contextmanager
def stage_cache(environment, name):
    """Hold the cache as a reader. Task stages, including lint, can invoke Go even without a Go test recipe."""
    import fcntl
    root = None if os.name == "nt" or name == "gocache:trim" else cache_root(environment)
    if root is None:
        yield ()
        return
    root.mkdir(parents=True, exist_ok=True)
    with (root / LOCK).open("a+b") as lock:
        fcntl.flock(lock, fcntl.LOCK_SH)
        # Close without unlocking. Descendants may still hold this file description.
        yield (lock.fileno(),)


def record_trim(root, now, result):
    """Remember across queues since when the cache stays over its budget."""
    state = {"last_trim_at": now}
    if result["over_budget"]:
        state.update(over_budget_since=read_state(root / HISTORY).get("over_budget_since", now),
                     bytes=result["after_bytes"])
    write_json(root / HISTORY, state)


def cache_advisories(environment, interval):
    """Read the same cache as this host's stages, regardless of which queue trimmed it."""
    root = None if os.name == "nt" else cache_root(environment)
    if root is None:
        return
    state = read_state(root / HISTORY)
    start, end = state.get("over_budget_since"), state.get("last_trim_at")
    if type(start) in (float, int) and type(end) in (float, int) and end - start >= 3 * interval:
        try:
            holders = sorted(lease_holders(root / LOCK))
        except OSError:
            holders = []
        yield {"code": "go_cache_over_budget", "cache": str(root), "bytes": state["bytes"],
               "over_budget_since": start, "last_trim_at": end,
               "holder_pids": holders,
               "summary": f"The Go cache has been over its budget for {int(end - start)} seconds; "
                          "running builds may still need the rest"}
