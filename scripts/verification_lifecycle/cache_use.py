"""Which running operations can hold entries of a Go build cache."""

from contextlib import contextmanager
from functools import cache
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import time

from verification_lifecycle.terminal import UNSETTLED
from verification_state import read_state

QUEUES = ".paintedwolf-queues"
EVICTION = ".paintedwolf-eviction.lock"
STATE = ".paintedwolf-cache.json"


@cache
def report_unavailable():
    print("Could not resolve GOCACHE. Go cache maintenance is unavailable.", file=sys.stderr)


def cache_root(environment):
    try:
        value = environment.get("GOCACHE") or subprocess.check_output(
            ["go", "env", "GOCACHE"], env=environment, stderr=subprocess.PIPE, text=True, timeout=30).strip()
        return Path(value).resolve() if value and value != "off" else None
    except (OSError, subprocess.SubprocessError, ValueError, RuntimeError):
        # A task that never invokes Go can still run without a toolchain.
        report_unavailable()
        return None


def register_queue(root, queue_root):
    """Name a queue whose operations use this cache, before any of them starts."""
    directory = root / QUEUES
    directory.mkdir(parents=True, exist_ok=True)
    path = directory / hashlib.sha256(str(queue_root).encode()).hexdigest()[:24]
    if not path.exists():
        temporary = path.with_suffix(f".{os.getpid()}.tmp")
        temporary.write_text(str(queue_root))
        temporary.replace(path)


def registered_queues(root):
    """Queue directories that still exist; a test fixture's queue disappears with its directory."""
    for path in (root / QUEUES).glob("*"):
        if path.suffix:
            continue
        queue_root = Path(path.read_text())
        if queue_root.is_dir():
            yield queue_root
        else:
            path.unlink(missing_ok=True)


def running_since(queue_root):
    """Start times of a queue's running operations, including those whose processes outlived their owner."""
    import fcntl
    starts = []
    with (queue_root / "queue.lock").open("a+") as admission:
        fcntl.flock(admission, fcntl.LOCK_EX)
        for path in queue_root.glob("*.resource"):
            with path.open("r+") as file:
                try:
                    fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    held = False
                except BlockingIOError:
                    held = True
                try:
                    entry = json.load(file)
                except ValueError as error:
                    if held:
                        raise ValueError(f"cannot read the running operation {path}") from error
                    continue
            settling = entry.get("terminal_settlement", {}).get("state") in UNSETTLED
            if entry.get("state") == "running" and (held or settling):
                if type(entry.get("started_at")) not in (float, int):
                    raise ValueError(f"the running operation {path} does not say when it started")
                starts.append(entry["started_at"])
    return starts


def oldest_running(root):
    starts = [start for queue_root in registered_queues(root) for start in running_since(queue_root)]
    return min(starts, default=None)


@contextmanager
def eviction_lock(root):
    """One eviction at a time: an unfinished removal found under this lock was abandoned."""
    import fcntl
    with (root / EVICTION).open("a+b") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            yield False
            return
        yield True


def cache_advisories(environment):
    root = None if os.name == "nt" else cache_root(environment)
    state = {} if root is None else read_state(root / STATE)
    if state.get("failure"):
        yield {"code": "go_cache_trim_failed", "cache": str(root), "checked_at": state["checked_at"],
               "summary": f"The last trim of the Go cache failed, so nothing is removed: {state['failure']}"}
    if state.get("over_budget"):
        gib = 1024 ** 3
        started = state["oldest_operation_started_at"]
        since = "" if started is None else (
            f". The oldest running operation started at {time.strftime('%H:%M', time.localtime(started))}")
        yield {"code": "go_cache_over_limit", "cache": str(root), "bytes": state["after_bytes"],
               "maximum_bytes": state["maximum_bytes"], "kept_since": state["kept_since"],
               "oldest_operation_started_at": started,
               "summary": f"The Go cache holds {state['after_bytes'] / gib:.0f} GiB with a limit of "
                          f"{state['maximum_bytes'] / gib:.0f} GiB. The rest was used too recently to remove{since}"}
