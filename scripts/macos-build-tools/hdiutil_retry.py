#!/usr/bin/env python3
"""Retry transient macOS `hdiutil create` busy races inside Tauri's DMG bundler.

Invoked by `scripts/macos-build-tools/hdiutil` (which `scripts/den-build-bundle.sh`
prepends to `PATH` alongside `actool`). Because retry happens directly around
`hdiutil create` inside Tauri's `bundle_dmg.sh`:
  - `tauri.conf.json` remains the single source of truth for Finder layout,
  - the signed, notarized, stapled `.app` and `.app.tar.gz`/`.sig` are never
    re-bundled, re-signed, or re-notarized on retry, and
  - cleanup on retry is strictly scoped to the exact destination image path
    passed to this `hdiutil create` invocation (never by display name or glob).
"""

from __future__ import annotations

import os
from pathlib import Path
import plistlib
import subprocess
import sys
import time
from typing import Callable, Sequence

REAL_HDIUTIL = "/usr/bin/hdiutil"
DEFAULT_MAX_ATTEMPTS = 4
DEFAULT_BACKOFF_SECONDS = (2.0, 5.0, 10.0)
TRANSIENT_BUSY_TOKENS = (
    "resource busy",
    "ebusy",
    "temporarily unavailable",
)


def is_transient_busy_error(output: str) -> bool:
    lowered = output.lower()
    return any(token in lowered for token in TRANSIENT_BUSY_TOKENS)


def extract_create_target_paths(hdiutil_args: Sequence[str]) -> list[Path]:
    """Return candidate destination image paths for an `hdiutil create` call."""
    if not hdiutil_args or hdiutil_args[0] != "create":
        return []
    args = list(hdiutil_args[1:])
    target: str | None = None
    for idx, arg in enumerate(args):
        if arg == "-o" and idx + 1 < len(args):
            target = args[idx + 1]
    if target is None and args and not args[-1].startswith("-"):
        target = args[-1]
    if not target:
        return []
    base = Path(target)
    paths = [base]
    if base.suffix.lower() != ".dmg":
        paths.append(Path(f"{target}.dmg"))
    return paths


def _canonical_path(path: Path) -> str:
    try:
        return os.path.realpath(str(path))
    except OSError:
        return str(path)


def parse_owned_image_mounts(
    plist_bytes: bytes, owned_image_paths: set[str]
) -> list[str]:
    """Return dev-entries mounted specifically from one of `owned_image_paths`."""
    if not plist_bytes or not owned_image_paths:
        return []
    try:
        data = plistlib.loads(plist_bytes)
    except Exception:
        return []
    if not isinstance(data, dict):
        return []
    canonical_owned = {os.path.realpath(p) for p in owned_image_paths} | owned_image_paths
    devices: list[str] = []
    for image in data.get("images") or ():
        if not isinstance(image, dict):
            continue
        image_path = image.get("image-path")
        if not isinstance(image_path, str):
            continue
        if image_path not in canonical_owned and os.path.realpath(image_path) not in canonical_owned:
            continue
        for entity in image.get("system-entities") or ():
            if not isinstance(entity, dict):
                continue
            dev_entry = entity.get("dev-entry")
            if isinstance(dev_entry, str) and dev_entry:
                devices.append(dev_entry)
                break
    return devices


def _detach_owned_images(
    owned_paths: Sequence[Path],
    runner: Callable[..., subprocess.CompletedProcess[str]],
    hdiutil_bin: str,
) -> bool:
    if not owned_paths:
        return True
    info = runner(
        [hdiutil_bin, "info", "-plist"],
        capture_output=True,
        text=True,
        check=False,
    )
    if info.returncode != 0:
        return False
    if not info.stdout:
        return True
    try:
        plistlib.loads(info.stdout.encode("utf-8"))
    except Exception:
        return False
    owned_set = {str(p) for p in owned_paths} | {_canonical_path(p) for p in owned_paths}
    for device in parse_owned_image_mounts(info.stdout.encode("utf-8"), owned_set):
        detach = runner(
            [hdiutil_bin, "detach", device],
            capture_output=True,
            text=True,
            check=False,
        )
        if detach.returncode != 0:
            forced = runner(
                [hdiutil_bin, "detach", "-force", device],
                capture_output=True,
                text=True,
                check=False,
            )
            if forced.returncode != 0:
                return False
    return True


def run_hdiutil_create_with_retry(
    hdiutil_args: Sequence[str],
    *,
    hdiutil_bin: str = REAL_HDIUTIL,
    max_attempts: int = DEFAULT_MAX_ATTEMPTS,
    backoff_seconds: Sequence[float] = DEFAULT_BACKOFF_SECONDS,
    runner: Callable[..., subprocess.CompletedProcess[str]] = subprocess.run,
    sleeper: Callable[[float], None] = time.sleep,
) -> subprocess.CompletedProcess[str]:
    """Run `/usr/bin/hdiutil create ...` with bounded retry on transient busy errors."""
    if max_attempts < 1:
        raise ValueError("max_attempts must be >= 1")
    candidate_paths = extract_create_target_paths(hdiutil_args)
    preexisting: set[str] = set()
    for p in candidate_paths:
        if os.path.lexists(p):
            preexisting.add(str(p))
            preexisting.add(_canonical_path(p))
    owned_paths = [
        p for p in candidate_paths
        if str(p) not in preexisting and _canonical_path(p) not in preexisting
    ]

    last_result: subprocess.CompletedProcess[str] | None = None
    for attempt in range(1, max_attempts + 1):
        result = runner(
            [hdiutil_bin, *hdiutil_args],
            capture_output=True,
            text=True,
            check=False,
        )
        last_result = result
        if result.returncode == 0:
            return result

        combined = "\n".join(
            part for part in (result.stdout or "", result.stderr or "") if part
        )
        if not is_transient_busy_error(combined) or attempt == max_attempts:
            return result

        if not _detach_owned_images(owned_paths, runner, hdiutil_bin):
            print(
                f"macos_dmg_bundle: failed to detach owned image before retry "
                f"(attempt {attempt}/{max_attempts}); aborting retry without deleting files",
                file=sys.stderr,
            )
            return result
        for path in owned_paths:
            if not path.is_symlink() and path.is_file():
                try:
                    path.unlink()
                except FileNotFoundError:
                    pass
                except OSError as exc:
                    print(
                        f"macos_dmg_bundle: failed to remove partial image {path} before retry "
                        f"(attempt {attempt}/{max_attempts}): {exc}; aborting retry",
                        file=sys.stderr,
                    )
                    return result

        delay = (
            backoff_seconds[attempt - 1]
            if attempt - 1 < len(backoff_seconds)
            else backoff_seconds[-1]
        )
        print(
            f"macos_dmg_bundle: transient hdiutil create busy failure "
            f"(attempt {attempt}/{max_attempts}); retrying in {delay:.0f}s",
            file=sys.stderr,
        )
        sleeper(delay)

    assert last_result is not None
    return last_result


def main(argv: Sequence[str] | None = None) -> int:
    args = list(sys.argv[1:] if argv is None else argv)
    result = run_hdiutil_create_with_retry(args)
    if result.stdout:
        sys.stdout.write(result.stdout)
    if result.stderr:
        sys.stderr.write(result.stderr)
    return result.returncode


if __name__ == "__main__":
    raise SystemExit(main())
