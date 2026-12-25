#!/usr/bin/env python3
"""Create and remove private short directories for Unix domain socket fixtures."""

from __future__ import annotations

from dataclasses import dataclass
import os
from pathlib import Path
import secrets
import shutil
import stat
import sys
import tempfile

SOCKET_DIR_PREFIX = "pw-s."
SOCKET_ROOT = Path("/tmp").resolve()
OWNER_MARKER = ".pw-socket-owner"


@dataclass(frozen=True)
class OwnedSocketDir:
    path: Path
    token: str


def create_socket_dir(owner_token: str | None = None) -> OwnedSocketDir:
    """Create a resolved short directory under /tmp bound to an invocation owner token."""
    token = (owner_token or secrets.token_hex(24)).strip()
    if not token:
        raise ValueError("owner token must not be empty")
    raw = Path(tempfile.mkdtemp(prefix=SOCKET_DIR_PREFIX, dir="/tmp"))
    owned = SOCKET_ROOT / raw.name
    marker_fd = os.open(
        owned / OWNER_MARKER,
        os.O_CREAT | os.O_EXCL | os.O_WRONLY | getattr(os, "O_NOFOLLOW", 0),
        0o600,
    )
    try:
        os.write(marker_fd, (token + "\n").encode("utf-8"))
    finally:
        os.close(marker_fd)
    return OwnedSocketDir(path=owned, token=token)


def validate_socket_dir(path: str | Path, owner_token: str) -> Path | None:
    """Validate an absolute non-symlink private directory owned by this invocation.

    Returns None if the validated private path is already absent.
    Raises ValueError for any unsafe, symlinked, or foreign target.
    """
    raw = str(path).strip() if isinstance(path, str) else str(path)
    token = owner_token.strip()
    if not raw:
        raise ValueError("socket directory path must not be empty")
    if not token:
        raise ValueError("owner token must not be empty")
    candidate = Path(raw)
    if not candidate.is_absolute():
        raise ValueError(f"socket directory path must be absolute: {raw!r}")
    if not candidate.name or candidate.name in (".", ".."):
        raise ValueError(f"refusing to remove unsafe directory: {raw!r}")
    # Never resolve the leaf; resolve only the parent directory.
    if candidate.parent.resolve() != SOCKET_ROOT or not candidate.name.startswith(SOCKET_DIR_PREFIX):
        raise ValueError(f"refusing to remove non-socket directory: {raw!r}")
    target = SOCKET_ROOT / candidate.name
    try:
        info = os.lstat(target)
    except FileNotFoundError:
        return None
    if stat.S_ISLNK(info.st_mode):
        raise ValueError(f"refusing to remove symlink socket directory: {target}")
    if not stat.S_ISDIR(info.st_mode):
        raise ValueError(f"refusing to remove non-directory socket path: {target}")
    marker = target / OWNER_MARKER
    try:
        marker_fd = os.open(marker, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
    except OSError as exc:
        raise ValueError(f"socket directory is missing a readable owner marker: {target}") from exc
    try:
        recorded = os.read(marker_fd, 256).decode("utf-8", errors="replace").strip()
    finally:
        os.close(marker_fd)
    if not secrets.compare_digest(recorded, token):
        raise ValueError(f"socket directory is not owned by this invocation: {target}")
    return target


def remove_socket_dir(path: str | Path, owner_token: str) -> None:
    target = validate_socket_dir(path, owner_token)
    if target is None:
        return
    shutil.rmtree(target)


def main(argv: list[str]) -> int:
    if len(argv) == 2 and argv[1] == "create":
        owned = create_socket_dir()
        print(f"{owned.path}\t{owned.token}")
        return 0
    if len(argv) == 4 and argv[1] == "remove":
        remove_socket_dir(argv[2], argv[3])
        return 0
    print("usage: socket_dir.py create | remove <dir> <owner-token>", file=sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
