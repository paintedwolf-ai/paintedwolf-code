#!/usr/bin/env python3
"""Retry transient macOS `hdiutil create` busy races inside Tauri's DMG bundler.

Invoked by `scripts/macos-build-tools/hdiutil` (which `scripts/den-build-bundle.sh`
prepends to `PATH` alongside `actool`). Because retry happens directly around
`hdiutil create` inside Tauri's `bundle_dmg.sh`:
  - `tauri.conf.json` remains the single source of truth for Finder layout,
  - the signed, notarized, stapled `.app` and `.app.tar.gz`/`.sig` are never
    re-bundled, re-signed, or re-notarized on retry, and
  - every attempt writes into a private folder of its own beside the destination,
    so cleanup removes only what that attempt made. A file another program puts at
    the destination meanwhile is neither removed nor replaced.
"""

from __future__ import annotations

import os
from pathlib import Path
import plistlib
import shutil
import subprocess
import sys
import tempfile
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


def _create_target_index(hdiutil_args: Sequence[str]) -> int | None:
    if len(hdiutil_args) < 2 or hdiutil_args[0] != "create":
        return None
    found: int | None = None
    for idx in range(1, len(hdiutil_args) - 1):
        if hdiutil_args[idx] == "-o":
            found = idx + 1
    if found is None and not hdiutil_args[-1].startswith("-"):
        found = len(hdiutil_args) - 1
    return found if found is not None and hdiutil_args[found] else None


def extract_create_target_paths(hdiutil_args: Sequence[str]) -> list[Path]:
    """Return candidate destination image paths for an `hdiutil create` call."""
    index = _create_target_index(hdiutil_args)
    if index is None:
        return []
    target = hdiutil_args[index]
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


def _attempt_folder(hdiutil_args: Sequence[str]) -> Path | None:
    """Create a private output folder, or None where hdiutil must write to the destination.

    An image that is already there is hdiutil's to refuse or, with `-ov`, to replace. An
    attached image has to stay at the path it was attached from.
    """
    candidates = extract_create_target_paths(hdiutil_args)
    if not candidates or "-attach" in hdiutil_args or any(os.path.lexists(p) for p in candidates):
        return None
    try:
        return Path(tempfile.mkdtemp(prefix=".hdiutil-create-", dir=candidates[0].parent))
    except OSError:
        return None  # hdiutil reports an unusable destination folder itself.


def _redirected(hdiutil_args: Sequence[str], folder: Path) -> list[str]:
    args = list(hdiutil_args)
    index = _create_target_index(args)
    assert index is not None
    args[index] = str(folder / Path(args[index]).name)
    return args


def _publish(folder: Path, destination: Path) -> str | None:
    """Move the finished image to the destination folder; return why it could not."""
    made = list(folder.iterdir())
    if not made:
        return "hdiutil reported success but wrote no image"
    for image in made:
        final = destination / image.name
        try:
            if image.is_dir():
                image.rename(final)
            else:
                # A hard link fails where a file already is; a rename would replace it.
                os.link(image, final)
        except OSError as exc:
            return f"cannot place the finished image at {final}: {exc}"
    shutil.rmtree(folder, ignore_errors=True)
    return None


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

    last_result: subprocess.CompletedProcess[str] | None = None
    for attempt in range(1, max_attempts + 1):
        folder = _attempt_folder(hdiutil_args)
        args = list(hdiutil_args) if folder is None else _redirected(hdiutil_args, folder)
        result = runner(
            [hdiutil_bin, *args],
            capture_output=True,
            text=True,
            check=False,
        )
        last_result = result
        if result.returncode == 0:
            if folder is not None:
                destination = extract_create_target_paths(hdiutil_args)[0].parent
                result.stdout = (result.stdout or "").replace(str(folder), str(destination))
                problem = _publish(folder, destination)
                if problem is not None:
                    result.returncode = 1
                    result.stderr = f"{result.stderr or ''}macos_dmg_bundle: {problem}; image kept in {folder}\n"
            return result

        if folder is not None:
            # An attempt that wrote no image has none attached.
            if any(folder.iterdir()) and not _detach_owned_images(
                extract_create_target_paths(args), runner, hdiutil_bin
            ):
                print(
                    f"macos_dmg_bundle: failed to detach the image of this attempt "
                    f"(attempt {attempt}/{max_attempts}); not retrying, files kept in {folder}",
                    file=sys.stderr,
                )
                return result
            try:
                shutil.rmtree(folder)
            except OSError as exc:
                print(
                    f"macos_dmg_bundle: failed to remove the partial image in {folder} "
                    f"(attempt {attempt}/{max_attempts}): {exc}; not retrying",
                    file=sys.stderr,
                )
                return result

        combined = "\n".join(
            part for part in (result.stdout or "", result.stderr or "") if part
        )
        if not is_transient_busy_error(combined) or attempt == max_attempts:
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
