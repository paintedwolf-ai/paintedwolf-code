#!/usr/bin/env python3
"""Command line of the test-run lease: locks, path keys and collection for the digest shells."""

from __future__ import annotations

import fcntl
import hashlib
import os
from pathlib import Path
import subprocess
import sys

from verification_lifecycle.run_lease import prune, remove


def read_snapshot_owner(slot: str, lease_info: os.stat_result) -> bytes:
    # Bash opens the lease append-only, so probing cannot truncate a live owner.
    reader = os.open(slot + ".lock", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        if not os.path.samestat(lease_info, os.fstat(reader)):
            raise SystemExit("source snapshot lease changed")
        return os.read(reader, 128)
    finally:
        os.close(reader)


def snapshot_slot(repo: str, slot: str, lease: int, action: str, expected: str) -> str:
    """Only this registration may be reclaimed under its own exclusive lease."""
    prefix = b"paintedwolf-snapshot-v1 "
    path = Path(slot)
    lease_info = os.fstat(lease)
    if path.is_symlink() or lease_info.st_nlink != 1 or lease_info.st_uid != os.getuid():
        return "occupied"
    owner = read_snapshot_owner(slot, lease_info)
    if owner and not owner.startswith(prefix):
        return "occupied"
    resolved = os.path.realpath(os.fsencode(slot))
    listing = subprocess.check_output(["git", "-C", repo, "worktree", "list", "--porcelain", "-z"])
    for record in listing.split(b"\0\0"):
        location, *fields = record.split(b"\0")
        if not location.startswith(b"worktree ") or os.path.realpath(location[9:]) != resolved:
            continue
        if b"detached" not in fields or any(f.startswith(b"locked") for f in fields):
            return "occupied"
        link = path / ".git"
        if not link.is_file() or link.is_symlink():
            return "occupied"
        # Git removes the private admin directory before a path can be registered
        # again. A new HEAD, replaced checkout or recycled inode cannot inherit it.
        if action != "snapshot-claim" and not owner:
            return "occupied"
        admin = subprocess.check_output(["git", "-C", slot, "rev-parse", "--absolute-git-dir"])
        token = Path(os.fsdecode(admin.rstrip(b"\n"))) / "paintedwolf-snapshot-owner"
        if action == "snapshot-claim":
            with token.open("xb") as stamp:
                stamp.write(os.urandom(32))
        if not token.is_file() or token.is_symlink():
            return "occupied"
        info = link.stat()
        identity = (resolved, info.st_dev, info.st_ino, info.st_ctime_ns, fields[0], token.read_bytes())
        marker = prefix + hashlib.sha256(repr(identity).encode()).hexdigest().encode()
        if action == "snapshot-claim":
            os.ftruncate(lease, 0)
            os.write(lease, marker)
        if action == "snapshot-cleanup" and marker != os.fsencode(expected):
            return "occupied"
        if read_snapshot_owner(slot, lease_info) != marker:
            return "occupied"
        if action == "snapshot-state" and not clean_orphan(repo, path):
            return "occupied"
        return os.fsdecode(marker) if action == "snapshot-claim" else "owned"
    return "occupied" if os.path.lexists(slot) else "vacant"


def clean_orphan(repo: str, path: Path) -> bool:
    """Preserve edits after an interrupted supervisor, including untracked files."""
    changes = subprocess.check_output(["git", "-C", str(path), "status", "--porcelain=v1", "-z",
                                       "--untracked-files=all", "--ignore-submodules=none"])
    links = []
    for change in changes.split(b"\0"):
        if not change:
            continue
        if change not in (b"?? lycaon-den/node_modules", b"?? lycaon-den/src-tauri/binaries"):
            return False
        name = os.fsdecode(change[3:])
        link = path / name
        if not link.is_symlink() or os.readlink(link) != os.path.join(repo, name):
            return False
        links.append(link)
    for link in links:
        link.unlink()
    return True


if __name__ == "__main__":
    if sys.argv[1] == "lock":
        # flock follows the inherited open-file description held by the shell.
        fcntl.flock(int(sys.argv[2]), fcntl.LOCK_EX)
    elif sys.argv[1] == "try-lock":
        try:
            fcntl.flock(int(sys.argv[2]), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            # Keep contention distinct from Python, invocation and filesystem failures.
            raise SystemExit(os.EX_TEMPFAIL)
    elif sys.argv[1] in ("snapshot-state", "snapshot-claim", "snapshot-cleanup"):
        claim = sys.argv[1] == "snapshot-claim"
        state = snapshot_slot(sys.argv[2], sys.argv[3], int(sys.argv[4]), sys.argv[1], sys.argv[5])
        if claim and state in ("occupied", "vacant"):
            raise SystemExit("source snapshot registration changed while claiming slot")
        print(state)
    elif sys.argv[1] == "path-key":
        print(hashlib.sha256(os.path.realpath(sys.argv[2]).encode()).hexdigest()[:12])
    elif sys.argv[1] == "prune":
        prune(Path(sys.argv[2]))
    elif sys.argv[1] == "remove":
        remove(Path(sys.argv[2]), Path(sys.argv[3]))
    else:
        raise SystemExit("expected lock, try-lock, snapshot-state, snapshot-claim, snapshot-cleanup, path-key, prune, or remove")
