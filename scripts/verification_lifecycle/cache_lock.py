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
BUSY = ".paintedwolf-cache-busy.json"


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
    # Write different records so a skip cannot overwrite a concurrent successful trim.
    if busy:
        last = read_state(root / HISTORY).get("last_trim_at")
        previous = read_state(root / BUSY)
        start = previous.get("skipped_since", now) if last == previous.get("last_trim_at") else now
        state = {"last_trim_at": last, "skipped_since": start, "last_skipped_at": now}
        write_json(root / BUSY, state)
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


def cache_advisories(queue, interval):
    """Report repeated contention, never a single old skip or an under-budget scan."""
    records = (read_state(path) for path in queue.root.glob("go-cache-*.json"))
    caches = {r["cache"] for r in records if isinstance(r.get("cache"), str) and r.get("skipped") == "cache busy"}
    for cache in sorted(caches):
        root = Path(cache)
        state = read_state(root / BUSY)
        if state.get("last_trim_at") != read_state(root / HISTORY).get("last_trim_at"):
            continue
        start, end = state.get("skipped_since"), state.get("last_skipped_at")
        if type(start) in (float, int) and type(end) in (float, int) and end - start >= 3 * interval:
            yield {"code": "go_cache_busy", "cache": cache, "holder_pids": holder_pids(root / LOCK),
                   "skipped_since": start, "last_skipped_at": end, "last_trim_at": state.get("last_trim_at"),
                   "summary": f"Go cache trims have been skipped for {int(end - start)} seconds"}
