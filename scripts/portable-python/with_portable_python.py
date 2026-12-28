#!/usr/bin/env python3
"""Provision and verify the pinned Portable Python image and native engine for Go test stages."""

import fcntl
import hashlib
import os
from pathlib import Path
import signal
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
if str(ROOT / "scripts") not in sys.path:
    sys.path.insert(0, str(ROOT / "scripts"))

from artifact_paths import build_dir
IMAGE_ENV = "PW_PORTABLE_PYTHON_IMAGE_DIR"
ENGINE_ENV = "PW_PORTABLE_PYTHON_ENGINE_DIR"
MANIFEST_ENV = "PW_PORTABLE_PYTHON_ENGINE_MANIFEST"
STAGE_ROOT_ENV = "PW_PORTABLE_PYTHON_STAGE_ROOT"


def verify_pair(manifest: Path, image_dir: Path, engine_dir: Path, quiet: bool = False) -> bool:
    """Verify the exact image and engine directories against the pinned manifest."""
    if not image_dir.is_dir() or not engine_dir.is_dir():
        return False
    cmd = [
        "go", "-C", str(ROOT / "lycaon"), "run", "./cmd/portable-python-artifact",
        "-mode", "verify-bundle",
        "-manifest", str(manifest),
        "-image-dir", str(image_dir),
        "-engine-dir", str(engine_dir),
    ]
    result = subprocess.run(
        cmd,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL if quiet else None,
    )
    return result.returncode == 0


def consumer_env(image_dir: Path, engine_dir: Path, manifest: Path, explicit_manifest: bool) -> dict[str, str]:
    """Build the consumer environment with verified absolute runtime paths."""
    env = os.environ.copy()
    env[IMAGE_ENV] = str(image_dir)
    env[ENGINE_ENV] = str(engine_dir)
    if explicit_manifest:
        env[MANIFEST_ENV] = str(manifest)
    else:
        env.pop(MANIFEST_ENV, None)
    return env


def run_consumer(command: list[str], env: dict[str, str]) -> int:
    """Run the consumer command while preserving signals and exit status."""
    proc = subprocess.Popen(command, env=env)
    previous = {}

    def forward(signum, _frame):
        if proc.poll() is None:
            proc.send_signal(signum)

    for sig in (signal.SIGINT, signal.SIGTERM):
        previous[sig] = signal.signal(sig, forward)
    try:
        return proc.wait()
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)


def main(argv: list[str]) -> int:
    if argv and argv[0] == "--":
        argv = argv[1:]
    if not argv:
        print("usage: with-portable-python.sh -- command [args...]", file=sys.stderr)
        return 2

    raw_manifest = os.environ.get(MANIFEST_ENV, "").strip()
    explicit_manifest = bool(raw_manifest)
    manifest = Path(
        raw_manifest
        or (ROOT / "lycaon" / "config" / "runtime" / "portable-python" / "bundled-manifest.yaml")
    ).resolve()
    if not manifest.is_file():
        print(f"with-portable-python: missing bundled manifest: {manifest}", file=sys.stderr)
        return 1

    supplied_image = os.environ.get(IMAGE_ENV, "").strip()
    supplied_engine = os.environ.get(ENGINE_ENV, "").strip()
    if supplied_image or supplied_engine:
        if not supplied_image or not supplied_engine:
            print(
                f"with-portable-python: both {IMAGE_ENV} and {ENGINE_ENV} must be set when supplying a staged runtime",
                file=sys.stderr,
            )
            return 1
        img_path, eng_path = Path(supplied_image).resolve(), Path(supplied_engine).resolve()
        if not verify_pair(manifest, img_path, eng_path):
            print(
                f"with-portable-python: supplied Portable Python runtime failed verification "
                f"(image={img_path}, engine={eng_path}, manifest={manifest})",
                file=sys.stderr,
            )
            return 1
        return run_consumer(argv, consumer_env(img_path, eng_path, manifest, explicit_manifest))

    manifest_hash = hashlib.sha256(manifest.read_bytes()).hexdigest()[:16]
    stage_root = Path(
        os.environ.get(STAGE_ROOT_ENV)
        or (build_dir(ROOT) / "portable-python-bundle" / manifest_hash)
    ).resolve()
    stage_root.parent.mkdir(parents=True, exist_ok=True)
    lock_path = stage_root.with_name(stage_root.name + ".lock")
    image_dir = stage_root / "portable-python" / "image"
    engine_dir = stage_root / "portable-python" / "engine"

    # Hold a kernel lock through staging (exclusive) and consumer execution (shared)
    # so concurrent jobs share verified bundles safely and never double-stage.
    fd = os.open(str(lock_path), os.O_CREAT | os.O_RDWR, 0o644)
    try:
        fcntl.flock(fd, fcntl.LOCK_SH)
        if not verify_pair(manifest, image_dir, engine_dir, quiet=True):
            fcntl.flock(fd, fcntl.LOCK_EX)
            if not verify_pair(manifest, image_dir, engine_dir, quiet=True):
                stage = subprocess.run(
                    [
                        "bash",
                        str(ROOT / "scripts" / "portable-python" / "stage-bundled.sh"),
                        "--root", str(stage_root),
                        "--manifest", str(manifest),
                    ],
                    stdout=sys.stderr,
                )
                if stage.returncode != 0 or not verify_pair(manifest, image_dir, engine_dir):
                    print(
                        f"with-portable-python: failed to stage verified Portable Python bundle at {stage_root}",
                        file=sys.stderr,
                    )
                    return 1
            fcntl.flock(fd, fcntl.LOCK_SH)

        return run_consumer(argv, consumer_env(image_dir, engine_dir, manifest, explicit_manifest))
    finally:
        os.close(fd)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
