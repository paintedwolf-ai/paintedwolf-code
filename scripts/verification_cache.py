"""Maintain Go build cache budgets and abandoned Go temp between verification operations."""

import argparse
import contextlib
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import time

from artifact_paths import host_temp
from verification_lifecycle.cache_use import STATE, cache_root, eviction_lock, oldest_running, register_queue
from verification_state import read_state, write_json

GIB = 1024 ** 3
SCAN_INTERVAL = 60
# Go renews an entry's modification time on use only once it is an hour old (mtimeInterval in
# cmd/go/internal/cache), and it hands out a cached file's path only after that renewal.
RENEWAL_SECONDS = 3600
# Go commands started outside the scheduler are not recorded. None is taken to run longer than this.
UNSCHEDULED_SECONDS = 1800
EVICTING = ".evicting"
ENTRY_NAME = re.compile(r"[0-9a-f]{64}-[ad]\Z")
# Work directories of the go command and its linker.
GO_TEMP_PREFIXES = ("go-build", "go-link-")
GO_BUILD_DIR_NAME = re.compile(r"go-build[0-9]+\Z")
GO_LINK_DIR_NAME = re.compile(r"go-link-[0-9]+\Z")
GO_BUILD_ACTION_NAME = re.compile(r"b[0-9]{3,}\Z")
GO_LINK_OBJECT_NAME = re.compile(r"(?:go\.o|[0-9]{6}\.o|a\.out|ld\.out|.*\.(?:o|syso|a|out))\Z")
# Go removes its work directory when a command exits, and no build goes this long without adding to it.
ABANDONED_TEMP_SECONDS = 24 * 3600
TEMP_SCAN_INTERVAL = 3600


@dataclass(frozen=True)
class Budget:
    maximum: int = 20 * GIB
    target: int = 16 * GIB

    @classmethod
    def environment(cls, environment):
        maximum = int(environment.get("GOCACHE_MAX_GIB", "20")) * GIB
        target = int(environment.get("GOCACHE_TARGET_GIB", str(max(1, maximum * 4 // 5 // GIB)))) * GIB
        if not 0 < target <= maximum:
            raise ValueError("Go cache budgets require 0 < GOCACHE_TARGET_GIB <= GOCACHE_MAX_GIB")
        return cls(maximum, target)


@dataclass(frozen=True)
class Entry:
    path: Path
    modified: int
    size: int
    inode: int
    directory: bool


def allocated(info):
    return info.st_blocks * 512 if hasattr(info, "st_blocks") else info.st_size


def cache_entries(root):
    """Yield recognized entries without following links or visiting fuzz inputs."""
    if not root.is_dir():
        return
    for bucket in range(256):
        directory = root / f"{bucket:02x}"
        if directory.is_symlink() or not directory.is_dir():
            continue
        for path in directory.iterdir():
            if not ENTRY_NAME.fullmatch(path.name):
                continue
            try:
                info = path.lstat()
                is_directory = stat.S_ISDIR(info.st_mode)
                if is_directory:
                    if not path.name.endswith("-d"):
                        continue
                    # Executable access refreshes the containing directory's mtime.
                    children = list(path.iterdir())
                    child_info = [child.lstat() for child in children]
                    if any(not stat.S_ISREG(child.st_mode) for child in child_info):
                        continue
                    size = sum(allocated(child) for child in child_info)
                elif stat.S_ISREG(info.st_mode):
                    size = allocated(info)
                else:
                    continue
                yield Entry(path, info.st_mtime_ns, size, info.st_ino, is_directory)
            except FileNotFoundError:
                continue


def held_since(now, oldest_start):
    """No running operation uses an entry last renewed before this time."""
    return min(now - UNSCHEDULED_SECONDS, now if oldest_start is None else oldest_start) - RENEWAL_SECONDS


def trim(root, budget, *, now=None, unused_seconds=None):
    if os.name == "nt":
        return {"cache": str(root), "skipped": "unsupported platform", "removed_entries": 0, "reclaimed_bytes": 0}
    if not root.is_dir():
        return {**measurement(root, 0, budget), "kept_since": None, "oldest_operation_started_at": None}
    with eviction_lock(root) as held:
        if not held:
            return {"cache": str(root), "skipped": "another eviction is running", "removed_entries": 0,
                    "reclaimed_bytes": 0}
        now = time.time() if now is None else now
        checked = {"checked_at": now, "maximum_bytes": budget.maximum, "target_bytes": budget.target}
        try:
            result = evict(root, budget, now, unused_seconds, oldest_running(root))
        except (OSError, ValueError) as error:
            with contextlib.suppress(OSError):
                write_json(root / STATE, {**checked, "failure": str(error)})
            raise
        write_json(root / STATE, {**result, **checked})
        return result


def discard(path):
    if path.is_dir() and not path.is_symlink():
        shutil.rmtree(path)
    else:
        path.unlink()


def remove_unused(entry):
    """Remove an entry unless Go has renewed or replaced it since the scan.

    Go renews an entry before it relies on it, so a renewal that the first check missed shows on the
    file once no new reader can find it. That entry goes back under its name.
    """
    def unused(path):
        info = path.lstat()
        return (info.st_ino, info.st_mtime_ns) == (entry.inode, entry.modified)

    if not unused(entry.path):
        return False
    taken = entry.path.with_name(entry.path.name + EVICTING)
    entry.path.rename(taken)
    if unused(taken):
        discard(taken)
        return True
    try:
        taken.rename(entry.path)
    except OSError:
        # Go has already written the same executable again.
        discard(taken)
    return False


def evict(root, budget, now, unused_seconds, oldest_start):
    for abandoned in root.glob("[0-9a-f][0-9a-f]/*" + EVICTING):
        discard(abandoned)
    entries = sorted(cache_entries(root), key=lambda entry: (entry.modified, str(entry.path)))
    before = remaining = sum(entry.size for entry in entries)
    removed = 0
    over_budget = before > budget.maximum
    kept_since = held_since(now, oldest_start)
    for entry in entries:
        if entry.modified >= kept_since * 1e9:
            break
        aged = unused_seconds is not None and entry.modified < (now - unused_seconds) * 1e9
        pressure = over_budget and remaining > budget.target
        if not aged and not pressure:
            break
        try:
            if remove_unused(entry):
                remaining -= entry.size
                removed += 1
        except FileNotFoundError:
            continue
    return {"cache": str(root), "before_bytes": before, "after_bytes": remaining,
            "removed_entries": removed, "reclaimed_bytes": before - remaining,
            "over_budget": remaining > budget.maximum, "kept_since": kept_since,
            "oldest_operation_started_at": oldest_start}


def report(result, budget):
    if result.get("skipped"):
        print(f"go cache: skipped trim ({result['skipped']}): {result['cache']}", file=sys.stderr, flush=True)
        return
    message = (f"go cache: {result['before_bytes'] / GIB:.2f} → {result['after_bytes'] / GIB:.2f} GiB; "
               f"reclaimed {result['reclaimed_bytes'] / GIB:.2f} GiB "
               f"({result['removed_entries']} entries); budget {budget.maximum / GIB:g} GiB; {result['cache']}")
    if result["over_budget"]:
        since = time.strftime("%H:%M", time.localtime(result["kept_since"]))
        message += f"; still over budget: everything used since {since} is too recent to remove"
    print(message, file=sys.stderr, flush=True)


def measurement(root, size, budget):
    return {"cache": str(root), "before_bytes": size, "after_bytes": size,
            "removed_entries": 0, "reclaimed_bytes": 0, "over_budget": size > budget.maximum}


def last_touched(path):
    """Newest of a directory and every descendant at any depth: a live build stays fresh."""
    newest = path.lstat().st_mtime
    for directory, dirnames, filenames in os.walk(path, followlinks=False):
        for name in (*dirnames, *filenames):
            try:
                newest = max(newest, os.lstat(os.path.join(directory, name)).st_mtime)
            except FileNotFoundError:
                continue
    return newest


def is_go_work_dir(path):
    """Identify only directories whose name and contents match Go's go-build or go-link work layout."""
    name = path.name
    try:
        children = list(path.iterdir())
    except OSError:
        return False
    if not children:
        return False
    if GO_BUILD_DIR_NAME.fullmatch(name):
        return any(
            (child.is_dir() and not child.is_symlink() and (GO_BUILD_ACTION_NAME.fullmatch(child.name) or child.name == "exe"))
            for child in children
        )
    if GO_LINK_DIR_NAME.fullmatch(name):
        return any(
            (child.is_file() and not child.is_symlink() and GO_LINK_OBJECT_NAME.fullmatch(child.name))
            for child in children
        )
    return False


def tree_size(path):
    total = 0
    for directory, _, files in os.walk(path):
        for name in files:
            try:
                total += allocated(os.lstat(os.path.join(directory, name)))
            except FileNotFoundError:
                continue
    return total


def sweep_go_temp(root, *, now=None):
    """Remove Go work directories that commands run outside verification left behind when they were killed.

    Scheduled operations keep theirs in leased run directories, so this covers only the host temp directory.
    """
    now = time.time() if now is None else now
    removed, reclaimed, failures, skipped = 0, 0, [], []
    entries = sorted(root.iterdir()) if root.is_dir() else []
    for path in entries:
        if not path.name.startswith(GO_TEMP_PREFIXES):
            continue
        try:
            info = path.lstat()
            if not stat.S_ISDIR(info.st_mode) or (hasattr(os, "getuid") and info.st_uid != os.getuid()):
                continue
            if not is_go_work_dir(path):
                skipped.append(str(path))
                continue
            if last_touched(path) >= now - ABANDONED_TEMP_SECONDS:
                continue
            size = tree_size(path)
            shutil.rmtree(path)
        except FileNotFoundError:
            continue
        except OSError as error:
            failures.append(f"{path}: {error}")
            continue
        removed += 1
        reclaimed += size
    return {"temp": str(root), "removed_directories": removed, "reclaimed_bytes": reclaimed,
            "failures": failures, "skipped": skipped}


def report_temp(result):
    if result["removed_directories"]:
        print(f"go temp: removed {result['removed_directories']} abandoned work directories "
              f"({result['reclaimed_bytes'] / GIB:.2f} GiB) from {result['temp']}", file=sys.stderr, flush=True)
    for skipped in result.get("skipped", ()):
        print(f"go temp: skipping unrecognized {skipped}", file=sys.stderr, flush=True)
    for failure in result["failures"]:
        print(f"go temp: keeping {failure}", file=sys.stderr, flush=True)


class Maintenance:
    def __init__(self, queue, environment):
        """Registering the queue here, before it starts work, lets every evictor see that work."""
        self.queue = queue
        self.environment = environment
        self.root = None if os.name == "nt" else cache_root(environment)
        if self.root is not None:
            register_queue(self.root, queue.root)

    def sweep_temp(self):
        """Sweep abandoned Go work directories at most once per TEMP_SCAN_INTERVAL across all runners."""
        try:
            temp = host_temp(self.environment)
            key = hashlib.sha256(str(temp).encode()).hexdigest()[:24]
            path = self.queue.root / f"go-temp-{key}.json"
            with self.queue.locked():
                try:
                    checked = json.loads(path.read_text())["checked_at"]
                    if 0 <= time.time() - checked < TEMP_SCAN_INTERVAL:
                        return
                except (OSError, ValueError, KeyError, TypeError):
                    pass
                temporary = path.with_suffix(".tmp")
                temporary.write_text(json.dumps({"checked_at": time.time()}))
                temporary.replace(path)
            report_temp(sweep_go_temp(temp))
        except OSError as error:
            print(f"go temp: automatic maintenance failed: {error}", file=sys.stderr, flush=True)

    def due(self, budget):
        state = read_state(self.root / STATE)
        limits = (state.get("maximum_bytes"), state.get("target_bytes"))
        if "failure" in state or limits != (budget.maximum, budget.target):
            return True
        return not 0 <= time.time() - state.get("checked_at", 0) < SCAN_INTERVAL

    def run(self):
        """Evict beside running work; only what no operation can hold is removed."""
        self.sweep_temp()
        if self.root is None:
            return
        try:
            budget = Budget.environment(self.environment)
            if self.due(budget):
                report(trim(self.root, budget), budget)
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            print(f"go cache: automatic maintenance failed: {error}", file=sys.stderr, flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cache", type=Path, nargs="?")
    parser.add_argument("--unused-hours", type=int)
    parser.add_argument("--abandoned-temp", type=Path, help="host temp directory to sweep for abandoned Go work")
    args = parser.parse_args()
    if args.cache is None and args.abandoned_temp is None:
        parser.error("expected a cache, --abandoned-temp, or both")
    if args.unused_hours is not None and args.unused_hours < 0:
        parser.error("--unused-hours must be nonnegative")
    if args.abandoned_temp is not None:
        report_temp(sweep_go_temp(args.abandoned_temp))
    if args.cache is not None:
        budget = Budget.environment(os.environ)
        if queue := os.environ.get("PW_TEST_EXECUTION_ROOT"):
            register_queue(args.cache, Path(queue))
        result = trim(args.cache, budget,
                      unused_seconds=None if args.unused_hours is None else args.unused_hours * 3600)
        report(result, budget)


if __name__ == "__main__":
    main()
