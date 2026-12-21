"""Keep Go export data available to readers across independent scheduler queues."""

from contextlib import contextmanager
from functools import cache
import os
from pathlib import Path
import subprocess
import sys
import time

from verification_state import read_state, write_json

LOCK = ".paintedwolf-cache.lock"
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
def cache_lock(root, *, exclusive, timeline=None):
    """A reader waits for an ongoing eviction. An evictor never waits for readers."""
    import fcntl
    with (root / LOCK).open("a+b") as lock:
        started = time.time()
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB if exclusive else fcntl.LOCK_SH)
        except BlockingIOError:
            if not exclusive:
                raise
            yield None
            return
        if timeline is not None:
            timeline["cache_lock_wait"] = {"started_at": started, "finished_at": time.time()}
        # Close without unlocking. Descendants may still hold this file description.
        yield (lock.fileno(),)


@contextmanager
def stage_cache(environment, name, timeline=None):
    """Task stages, including lint, can invoke Go even without a Go test recipe."""
    root = None if os.name == "nt" or name == "gocache:trim" else cache_root(environment)
    if root is None:
        yield ()
        return
    root.mkdir(parents=True, exist_ok=True)
    with cache_lock(root, exclusive=False, timeline=timeline) as descriptors:
        yield descriptors


def trim_history(root, now, *, busy):
    """Preserve a run of skipped attempts across queues and explicit maintenance."""
    import fcntl
    # A skipped trim cannot hold the eviction lock. Serialize only the small
    # read/modify/write, independently of readers and the eviction scan.
    with (root / (HISTORY + ".lock")).open("a+b") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        state = read_state(root / HISTORY)
        if busy:
            state.setdefault("skipped_since", now)
            state["last_skipped_at"] = now
            state["skip_count"] = state.get("skip_count", 0) + 1
        else:
            state = {"last_trim_at": now}
        write_json(root / HISTORY, state)
        return state


def holder_pids(path):
    try:
        info = path.stat()
        identity = f"{os.major(info.st_dev):02x}:{os.minor(info.st_dev):02x}:{info.st_ino}"
        rows = (line.split() for line in Path("/proc/locks").read_text().splitlines())
        pids = {int(r[4]) for r in rows if len(r) >= 6 and r[1] == "FLOCK" and r[5] == identity and r[4].isdigit()}
        if pids:
            return sorted(pids)
    except OSError:
        pass
    try:
        result = subprocess.run(["lsof", "-nP", "-t", "--", str(path)], text=True, capture_output=True, timeout=2)
        return sorted({int(line) for line in result.stdout.splitlines() if line.isdigit()})
    except (OSError, subprocess.SubprocessError):
        return []


def cache_advisories(environment, interval):
    """Read the same cache as this host's stages, regardless of which queue attempted eviction."""
    root = None if os.name == "nt" else cache_root(environment)
    if root is None:
        return
    state = read_state(root / HISTORY)
    start, end = state.get("skipped_since"), state.get("last_skipped_at")
    if type(start) in (float, int) and type(end) in (float, int) and end - start >= 3 * interval:
        yield {"code": "go_cache_busy", "cache": str(root), "holder_pids": holder_pids(root / LOCK),
               "skipped_since": start, "last_skipped_at": end, "last_trim_at": state.get("last_trim_at"),
               "skip_count": state["skip_count"],
               "summary": f"Go cache trims have been skipped for {int(end - start)} seconds"}
