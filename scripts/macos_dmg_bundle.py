#!/usr/bin/env python3
"""Run Tauri's macOS DMG bundler with bounded retries on transient hdiutil busy errors.

Preserves `tauri.conf.json` as the single source of truth for Finder layout
(`dmg/background.png`, window size, icon positions) while isolating the DMG
phase from `.app` notarization and scoping cleanup strictly to files and mounts
created by this invocation.
"""
from __future__ import annotations

import argparse
from pathlib import Path
import plistlib
import subprocess
import sys
import time
from typing import Callable, Sequence

TRANSIENT_BUSY_MARKERS = (
    'resource busy',
    'ebusy',
    'temporarily unavailable',
)
DEFAULT_MAX_ATTEMPTS = 4
DEFAULT_BACKOFF_SECONDS = (2, 5, 10)


def is_transient_hdiutil_busy(output: str) -> bool:
    """Return True when hdiutil failed with a transient macOS busy/race condition."""
    lowered = output.lower()
    return any(marker in lowered for marker in TRANSIENT_BUSY_MARKERS)


def parse_owned_image_mounts(plist_bytes: bytes, owned_image_path: Path) -> list[str]:
    """Return mountpoints backed strictly by owned_image_path (never by display name)."""
    if not plist_bytes.strip():
        return []
    doc = plistlib.loads(plist_bytes)
    target = str(owned_image_path.resolve())
    mounts: list[str] = []
    for image in doc.get('images', []):
        image_path = image.get('image-path')
        if not isinstance(image_path, str):
            continue
        if str(Path(image_path).resolve()) != target:
            continue
        for entity in image.get('system-entities', []):
            mp = entity.get('mount-point')
            if isinstance(mp, str) and mp and mp not in mounts:
                mounts.append(mp)
    return mounts


def _default_run(argv: Sequence[str], cwd: Path | None = None) -> subprocess.CompletedProcess[bytes]:
    return subprocess.run(argv, cwd=cwd, capture_output=True, check=False)


def detach_owned_image(
    owned_image_path: Path,
    run_fn: Callable[[Sequence[str], Path | None], subprocess.CompletedProcess[bytes]] = _default_run,
) -> list[str]:
    """Detach only mounts backed by owned_image_path created by this invocation."""
    info = run_fn(['hdiutil', 'info', '-plist'], None)
    if info.returncode != 0:
        return []
    try:
        mounts = parse_owned_image_mounts(info.stdout, owned_image_path)
    except Exception:
        return []
    detached: list[str] = []
    for mp in mounts:
        res = run_fn(['hdiutil', 'detach', mp, '-quiet'], None)
        if res.returncode != 0:
            res = run_fn(['hdiutil', 'detach', '-force', mp, '-quiet'], None)
        if res.returncode == 0:
            detached.append(mp)
    return detached


def _snapshot_files(directory: Path) -> set[Path]:
    if not directory.is_dir():
        return set()
    return {p.resolve() for p in directory.iterdir() if p.is_file()}


def _cleanup_invocation_dmgs(
    dmg_dir: Path,
    preexisting_files: set[Path],
    run_fn: Callable[[Sequence[str], Path | None], subprocess.CompletedProcess[bytes]],
) -> None:
    """Detach and unlink only .dmg files created after preexisting_files snapshot."""
    created = _snapshot_files(dmg_dir) - preexisting_files
    for path in sorted(created):
        if path.suffix == '.dmg':
            detach_owned_image(path, run_fn=run_fn)
            if path.exists() and path.is_file():
                path.unlink()


def _format_cmd_output(res: subprocess.CompletedProcess[bytes]) -> str:
    parts = [
        res.stderr.decode('utf-8', errors='replace').strip(),
        res.stdout.decode('utf-8', errors='replace').strip(),
    ]
    return ' | '.join(part for part in parts if part)


def run_tauri_dmg_bundle(
    command: Sequence[str],
    dmg_dir: Path,
    *,
    cwd: Path | None = None,
    max_attempts: int = DEFAULT_MAX_ATTEMPTS,
    backoff_seconds: Sequence[int | float] = DEFAULT_BACKOFF_SECONDS,
    run_fn: Callable[[Sequence[str], Path | None], subprocess.CompletedProcess[bytes]] = _default_run,
    sleep_fn: Callable[[float], None] = time.sleep,
) -> subprocess.CompletedProcess[bytes]:
    """Run Tauri's DMG bundle command, retrying only transient hdiutil Resource busy errors."""
    if not command:
        raise ValueError('command must be non-empty')
    if max_attempts < 1:
        raise ValueError('max_attempts must be >= 1')

    preexisting_files = _snapshot_files(dmg_dir)
    last_err = ''
    for attempt in range(1, max_attempts + 1):
        res = run_fn(command, cwd)
        if res.returncode == 0:
            if res.stdout:
                sys.stdout.buffer.write(res.stdout)
                sys.stdout.buffer.flush()
            if res.stderr:
                sys.stderr.buffer.write(res.stderr)
                sys.stderr.buffer.flush()
            return res
        last_err = _format_cmd_output(res)
        # Clean up strictly .dmg files created by this failed attempt.
        _cleanup_invocation_dmgs(dmg_dir, preexisting_files, run_fn)
        if not is_transient_hdiutil_busy(last_err) or attempt == max_attempts:
            if res.stdout:
                sys.stdout.buffer.write(res.stdout)
                sys.stdout.buffer.flush()
            if res.stderr:
                sys.stderr.buffer.write(res.stderr)
                sys.stderr.buffer.flush()
            raise RuntimeError(
                f'tauri dmg bundle failed on attempt {attempt}/{max_attempts}: {last_err}'
            )
        delay = backoff_seconds[min(attempt - 1, len(backoff_seconds) - 1)] if backoff_seconds else 0
        print(
            f'macos_dmg_bundle: transient hdiutil busy on attempt {attempt}/{max_attempts}; '
            f'retrying after {delay}s ({last_err})',
            file=sys.stderr,
        )
        if delay > 0:
            sleep_fn(delay)
    raise AssertionError('unreachable')


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description='Run Tauri DMG bundler with bounded transient busy retries.')
    parser.add_argument('--dmg-dir', required=True, type=Path, help='Tauri bundle/dmg output directory')
    parser.add_argument('--cwd', type=Path, default=None, help='Working directory for the command')
    parser.add_argument('--max-attempts', type=int, default=DEFAULT_MAX_ATTEMPTS)
    parser.add_argument('command', nargs=argparse.REMAINDER, help='Command to run (after --)')
    args = parser.parse_args(argv)
    cmd = list(args.command)
    if cmd and cmd[0] == '--':
        cmd = cmd[1:]
    if not cmd:
        parser.error('expected bundler command after --')
    run_tauri_dmg_bundle(cmd, args.dmg_dir, cwd=args.cwd, max_attempts=args.max_attempts)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
