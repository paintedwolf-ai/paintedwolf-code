#!/usr/bin/env python3
"""Create and remove short per-run directories for Unix domain socket fixtures."""

from __future__ import annotations

from pathlib import Path
import shutil
import sys
import tempfile

# Unix socket addresses are capped at 103 bytes on macOS; keep fixtures under /tmp.
SOCKET_DIR_PARENT = Path("/tmp")
SOCKET_DIR_PREFIX = "pw-s."


def create_socket_dir() -> Path:
    """Create a private short socket directory and return its resolved path."""
    return Path(tempfile.mkdtemp(prefix=SOCKET_DIR_PREFIX, dir=SOCKET_DIR_PARENT)).resolve()


def remove_socket_dir(path: str | Path) -> None:
    """Remove a socket directory created by create_socket_dir."""
    if not path:
        return
    candidate = Path(path)
    try:
        resolved = candidate.resolve(strict=False)
    except OSError:
        return
    if resolved.parent != SOCKET_DIR_PARENT.resolve() or not resolved.name.startswith(SOCKET_DIR_PREFIX):
        return
    shutil.rmtree(resolved, ignore_errors=True)


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if args == ["create"]:
        print(create_socket_dir())
        return 0
    if len(args) == 2 and args[0] == "remove":
        remove_socket_dir(args[1])
        return 0
    print("usage: socket_dir.py {create | remove PATH}", file=sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
