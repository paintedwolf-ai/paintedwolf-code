#!/usr/bin/env python3
"""Create and remove private short directories for Unix domain socket fixtures."""

from __future__ import annotations

from pathlib import Path
import shutil
import sys
import tempfile

SOCKET_DIR_PREFIX = "pw-s."
SOCKET_ROOT = Path("/tmp").resolve()


def create_socket_dir() -> Path:
    """Create a resolved short directory under /tmp so sun_path stays within 103 bytes."""
    return Path(tempfile.mkdtemp(prefix=SOCKET_DIR_PREFIX, dir="/tmp")).resolve()


def validate_socket_dir(path: str | Path) -> Path:
    """Require an absolute private directory created by create_socket_dir."""
    raw = str(path).strip() if isinstance(path, str) else str(path)
    if not raw:
        raise ValueError("socket directory path must not be empty")
    candidate = Path(raw)
    if not candidate.is_absolute():
        raise ValueError(f"socket directory path must be absolute: {raw!r}")
    resolved = candidate.resolve()
    if resolved.parent != SOCKET_ROOT or not resolved.name.startswith(SOCKET_DIR_PREFIX):
        raise ValueError(f"refusing to remove non-socket directory: {resolved}")
    return resolved


def remove_socket_dir(path: str | Path) -> None:
    resolved = validate_socket_dir(path)
    try:
        shutil.rmtree(resolved)
    except FileNotFoundError:
        return


def main(argv: list[str]) -> int:
    if len(argv) == 2 and argv[1] == "create":
        print(create_socket_dir())
        return 0
    if len(argv) == 3 and argv[1] == "remove":
        remove_socket_dir(argv[2])
        return 0
    print("usage: socket_dir.py create | remove <dir>", file=sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
