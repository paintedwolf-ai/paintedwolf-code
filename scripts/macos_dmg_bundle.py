#!/usr/bin/env python3
"""Build a signed macOS UDZO disk image from an already-notarized .app bundle.

Decouples DMG creation from Tauri's embedded bundle_dmg.sh so transient macOS
hdiutil Resource busy failures are retried without re-running Apple notarization.
Cleanup is strictly scoped to paths and disk images created by this invocation;
unrelated mounts (even with the same volume display name) and unowned files are
never detached or deleted.
"""
from __future__ import annotations

import argparse
from pathlib import Path
import plistlib
import shutil
import subprocess
import sys
import tempfile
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


def _default_run(argv: Sequence[str]) -> subprocess.CompletedProcess[bytes]:
    return subprocess.run(argv, capture_output=True, check=False)


def detach_owned_image(
    owned_image_path: Path,
    run_fn: Callable[[Sequence[str]], subprocess.CompletedProcess[bytes]] = _default_run,
) -> list[str]:
    """Detach only mounts backed by owned_image_path created by this invocation."""
    info = run_fn(['hdiutil', 'info', '-plist'])
    if info.returncode != 0:
        return []
    try:
        mounts = parse_owned_image_mounts(info.stdout, owned_image_path)
    except Exception:
        return []
    detached: list[str] = []
    for mp in mounts:
        res = run_fn(['hdiutil', 'detach', mp, '-quiet'])
        if res.returncode != 0:
            res = run_fn(['hdiutil', 'detach', '-force', mp, '-quiet'])
        if res.returncode == 0:
            detached.append(mp)
    return detached


def _format_cmd_output(res: subprocess.CompletedProcess[bytes]) -> str:
    parts = [
        res.stderr.decode('utf-8', errors='replace').strip(),
        res.stdout.decode('utf-8', errors='replace').strip(),
    ]
    return ' | '.join(part for part in parts if part)


def build_dmg(
    app_path: Path,
    output_dmg: Path,
    volume_name: str,
    signing_identity: str | None = None,
    *,
    max_attempts: int = DEFAULT_MAX_ATTEMPTS,
    backoff_seconds: Sequence[int | float] = DEFAULT_BACKOFF_SECONDS,
    run_fn: Callable[[Sequence[str]], subprocess.CompletedProcess[bytes]] = _default_run,
    sleep_fn: Callable[[float], None] = time.sleep,
) -> Path:
    """Create a compressed read-only macOS DMG from app_path with bounded busy retries."""
    if not app_path.is_dir() or app_path.suffix != '.app':
        raise ValueError(f'expected an existing .app bundle directory, got: {app_path}')
    if max_attempts < 1:
        raise ValueError('max_attempts must be >= 1')

    output_dmg.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='pw-dmg-work-') as work_str:
        work_dir = Path(work_str)
        stage_dir = work_dir / 'stage'
        stage_dir.mkdir()
        staged_app = stage_dir / app_path.name
        # Copy with ditto to preserve Developer ID signatures, xattrs, and stapled ticket.
        ditto = run_fn(['ditto', str(app_path), str(staged_app)])
        if ditto.returncode != 0:
            raise RuntimeError(f'ditto failed staging {app_path}: {_format_cmd_output(ditto)}')
        (stage_dir / 'Applications').symlink_to('/Applications')
        # Suppress Spotlight indexing on the invocation-owned staging directory and created image.
        (stage_dir / '.metadata_never_index').write_bytes(b'')

        created_dmg: Path | None = None
        last_err = ''
        for attempt in range(1, max_attempts + 1):
            attempt_dmg = work_dir / f'attempt-{attempt}.dmg'
            res = run_fn([
                'hdiutil', 'create',
                '-fs', 'HFS+',
                '-volname', volume_name,
                '-srcfolder', str(stage_dir),
                '-ov',
                '-format', 'UDZO',
                '-imagekey', 'zlib-level=9',
                str(attempt_dmg),
            ])
            if res.returncode == 0:
                created_dmg = attempt_dmg
                break
            last_err = _format_cmd_output(res)
            # Clean up strictly the image created by this attempt (never unrelated mounts/files).
            detach_owned_image(attempt_dmg, run_fn=run_fn)
            if attempt_dmg.exists() and attempt_dmg.is_file():
                attempt_dmg.unlink()
            if not is_transient_hdiutil_busy(last_err) or attempt == max_attempts:
                raise RuntimeError(
                    f'hdiutil create failed on attempt {attempt}/{max_attempts}: {last_err}'
                )
            delay = backoff_seconds[min(attempt - 1, len(backoff_seconds) - 1)] if backoff_seconds else 0
            print(
                f'macos_dmg_bundle: transient hdiutil busy on attempt {attempt}/{max_attempts}; '
                f'retrying after {delay}s ({last_err})',
                file=sys.stderr,
            )
            if delay > 0:
                sleep_fn(delay)

        assert created_dmg is not None
        shutil.move(str(created_dmg), str(output_dmg))

    identity = (signing_identity or '').strip()
    if identity and identity != '-':
        sign = run_fn(['codesign', '--force', '--timestamp', '-s', identity, str(output_dmg)])
        if sign.returncode != 0:
            raise RuntimeError(f'codesign failed on DMG {output_dmg}: {_format_cmd_output(sign)}')
    return output_dmg


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description='Create a resilient macOS UDZO DMG from a stapled .app bundle.')
    parser.add_argument('--app', required=True, type=Path, help='Path to the signed/notarized .app bundle')
    parser.add_argument('--output', required=True, type=Path, help='Destination .dmg path')
    parser.add_argument('--volume-name', required=True, help='Mounted volume name (e.g. "Painted Wolf Code")')
    parser.add_argument('--signing-identity', default='', help='Developer ID identity to sign the DMG (omit or "-" for unsigned)')
    parser.add_argument('--max-attempts', type=int, default=DEFAULT_MAX_ATTEMPTS)
    args = parser.parse_args(argv)
    build_dmg(
        args.app,
        args.output,
        args.volume_name,
        args.signing_identity,
        max_attempts=args.max_attempts,
    )
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
