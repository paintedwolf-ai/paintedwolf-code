#!/usr/bin/env python3
"""Create and remove private short directories for Unix domain socket fixtures."""

from __future__ import annotations

from pathlib import Path
import shutil
import sys
import tempfile


def create_socket_dir() -> Path:
    """Create a resolved short directory under /tmp so sun_path stays within 103 bytes."""
    return Path(tempfile.mkdtemp(prefix="pw-s.", dir="/tmp")).resolve()


def remove_socket_dir(path: str | Path) -> None:
    if not path:
        return
    shutil.rmtree(path, ignore_errors=True)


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
