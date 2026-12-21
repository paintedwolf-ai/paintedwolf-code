"""Keep Go export data available to readers across independent scheduler queues."""

from contextlib import contextmanager
import os
from pathlib import Path
import subprocess


def cache_root(environment):
    value = environment.get("GOCACHE")
    if not value:
        try:
            value = subprocess.check_output(
                ["go", "env", "GOCACHE"], env=environment, text=True, timeout=30).strip()
        except FileNotFoundError:
            # Non-Go commands can run before Go is installed.
            return None
    return Path(value).resolve() if value and value != "off" else None


@contextmanager
def cache_lock(root, *, exclusive):
    """A reader waits for an ongoing eviction. An evictor never waits for readers."""
    path = root / ".paintedwolf-cache.lock"
    if os.name == "nt":
        import _winapi
        import time
        share_read, open_always = 1, 4  # FILE_SHARE_READ, OPEN_ALWAYS
        while True:
            try:
                handle = _winapi.CreateFile(str(path), _winapi.GENERIC_READ,
                                            0 if exclusive else share_read,
                                            0, open_always, 0, 0)
                break
            except OSError as error:
                if error.winerror != 32:  # ERROR_SHARING_VIOLATION
                    raise
                if exclusive:
                    yield None
                    return
                time.sleep(.05)
        try:
            yield ()
        finally:
            _winapi.CloseHandle(handle)
        return

    import fcntl
    with path.open("a+b") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB if exclusive else fcntl.LOCK_SH)
        except BlockingIOError:
            if not exclusive:
                raise
            yield None
            return
        # Close without unlocking. Descendants may still hold this file description.
        yield (lock.fileno(),)


@contextmanager
def stage_cache(environment, name):
    """Task stages, including lint, can invoke Go even without a Go test recipe."""
    root = None if name == "gocache:trim" else cache_root(environment)
    if root is None:
        yield ()
        return
    root.mkdir(parents=True, exist_ok=True)
    with cache_lock(root, exclusive=False) as descriptors:
        yield descriptors
