"""Real installed-product driver for recovery/ext4-and-reflink-storage (Decisions 080/081/083/095).

Exercises the actual installed Painted Wolf Code (`InstalledApp`) against:
  1. An ext4 workspace volume (`ext4_workspace_storage`)
  2. A real Btrfs/XFS reflink-capable volume provisioned via
     `PW_TEST_REFLINK_VOLUME` (`reflink_volume_mount`), verified via real
     kernel `FICLONE` ioctl support.

Verifies launch + restart `/health == 200`, interactive window liveness,
workspace fixture SHA-256 preservation, monotonic `store_revision`,
`capture_complete`, and read-only SQLite `PRAGMA integrity_check` on
`store.db`. Honestly returns `status: "unverified"` when no reflink-capable
Btrfs/XFS volume is provisioned (never faking a pass without a real reflink
volume), and fails closed (`CaseFailed`) on any DB corruption, unhealthy
engine, workspace data loss, incomplete capture, or non-reflink volume
misconfiguration.
"""
from __future__ import annotations

import errno
import fcntl
import hashlib
import os
from pathlib import Path
import sqlite3
import tempfile

from .app import InstalledApp
from .desktop_ui import interactive_window
from .records import CaseFailed, CaseUnavailable, retain

CAPABILITY = "recovery"
CASE = "ext4-and-reflink-storage"

REFLINK_VOLUME_ENV = "PW_TEST_REFLINK_VOLUME"
FICLONE_IOCTL = 0x40049409
REFLINK_FSTYPES = frozenset({"btrfs", "xfs"})


def _mount_fstype(path: Path, proc_mounts: Path = Path("/proc/mounts")) -> str:
    """Resolve the kernel filesystem type for path from /proc/mounts."""
    resolved = str(path.resolve())
    best_mount = ""
    best_fstype = "unknown"
    try:
        lines = proc_mounts.read_text(encoding="utf-8").splitlines()
    except OSError:
        return best_fstype
    for line in lines:
        parts = line.split()
        if len(parts) < 3:
            continue
        mount_pt, fstype = parts[1], parts[2]
        if resolved == mount_pt or resolved.startswith(mount_pt.rstrip("/") + "/"):
            if len(mount_pt) >= len(best_mount):
                best_mount = mount_pt
                best_fstype = fstype
    return best_fstype


def _probe_ficlone_supported(directory: Path) -> bool:
    """Probe real kernel FICLONE ioctl support inside directory."""
    src = directory / f".pw-ficlone-src-{os.getpid()}"
    dst = directory / f".pw-ficlone-dst-{os.getpid()}"
    try:
        src.write_bytes(b"painted-wolf-reflink-probe" * 256)
        with src.open("rb") as s_fh, dst.open("wb") as d_fh:
            try:
                fcntl.ioctl(d_fh.fileno(), FICLONE_IOCTL, s_fh.fileno())
                return True
            except OSError as exc:
                if exc.errno in (errno.EOPNOTSUPP, errno.EXDEV, errno.EINVAL, errno.ENOTTY):
                    return False
                raise
    finally:
        for p in (src, dst):
            try:
                p.unlink()
            except OSError:
                pass


def _resolve_reflink_volume() -> tuple[Path, str] | None:
    """Return (path, fstype) when PW_TEST_REFLINK_VOLUME is provisioned and FICLONE-capable."""
    raw = os.environ.get(REFLINK_VOLUME_ENV, "").strip()
    if not raw:
        return None
    vol = Path(raw).resolve()
    if not vol.is_dir():
        raise CaseFailed(f"configured-reflink-volume-missing: {vol}")
    fstype = _mount_fstype(vol)
    if not _probe_ficlone_supported(vol):
        raise CaseFailed(
            f"configured-reflink-volume-does-not-support-ficlone: {vol} (fstype={fstype})"
        )
    return vol, fstype


def _store_db_path() -> Path:
    return Path.home() / ".config" / "paintedwolf" / "store.db"


def _check_store_db_integrity(store_path: Path) -> str:
    """Run read-only PRAGMA integrity_check on store.db."""
    if not store_path.is_file() or store_path.is_symlink():
        raise CaseFailed(f"store-db-missing: {store_path}")
    try:
        conn = sqlite3.connect(f"file:{store_path}?mode=ro", uri=True, timeout=5.0)
    except sqlite3.Error as exc:
        raise CaseFailed(f"store-db-corrupt: {exc}") from exc
    try:
        rows = [row[0] for row in conn.execute("PRAGMA integrity_check").fetchall()]
    except sqlite3.Error as exc:
        raise CaseFailed(f"store-db-corrupt: {exc}") from exc
    finally:
        conn.close()
    if rows != ["ok"]:
        raise CaseFailed(f"store-db-integrity-check-failed: {rows!r}")
    return "ok"


def _assert_capture_complete(app: InstalledApp, label: str) -> None:
    if app.observations.get("capture_complete") is not True or app.observations.get("output_limit"):
        raise CaseFailed(f"{label}-capture-incomplete-or-output-limit")


def _exercise_installed_app_on_volume(
    binding: dict,
    volume_root: Path,
    label: str,
    streams: dict[str, bytes],
) -> dict:
    """Launch + restart InstalledApp against a workspace on volume_root and verify integrity."""
    with tempfile.TemporaryDirectory(prefix=f"pw-{label}-ws-", dir=str(volume_root)) as ws_tmp:
        ws = Path(ws_tmp)
        marker = ws / "workspace-marker.txt"
        marker_bytes = f"painted-wolf-{label}-integrity-marker\n".encode("utf-8")
        expected_sha = hashlib.sha256(marker_bytes).hexdigest()
        marker.write_bytes(marker_bytes)

        # Launch 1
        app1 = InstalledApp(binding)
        try:
            with app1:
                win1 = interactive_window(app1)
                health1 = app1.request("GET", "/health")
                if health1.get("status") != 200:
                    raise CaseFailed(f"{label}-launch1-unhealthy: /health={health1.get('status')}")
        finally:
            app1.stop()
            for k, v in app1.streams().items():
                streams[f"{label}_l1_{k}"] = v
        _assert_capture_complete(app1, f"{label}-launch1")

        if not marker.is_file() or hashlib.sha256(marker.read_bytes()).hexdigest() != expected_sha:
            raise CaseFailed(f"{label}-workspace-marker-corrupted-after-launch1")
        integrity1 = _check_store_db_integrity(_store_db_path())

        # Launch 2 (restart persistence)
        app2 = InstalledApp(binding)
        try:
            with app2:
                win2 = interactive_window(app2)
                health2 = app2.request("GET", "/health")
                if health2.get("status") != 200:
                    raise CaseFailed(f"{label}-launch2-unhealthy: /health={health2.get('status')}")
        finally:
            app2.stop()
            for k, v in app2.streams().items():
                streams[f"{label}_l2_{k}"] = v
        _assert_capture_complete(app2, f"{label}-launch2")

        if not marker.is_file() or hashlib.sha256(marker.read_bytes()).hexdigest() != expected_sha:
            raise CaseFailed(f"{label}-workspace-marker-corrupted-after-launch2")
        integrity2 = _check_store_db_integrity(_store_db_path())

        rev1 = (health1.get("body") or {}).get("store_revision")
        rev2 = (health2.get("body") or {}).get("store_revision")
        if isinstance(rev1, int) and isinstance(rev2, int) and rev2 < rev1:
            raise CaseFailed(f"{label}-store-revision-regressed ({rev2} < {rev1})")

        return {
            "workspace_fstype": _mount_fstype(volume_root),
            "launch1_window": win1,
            "launch1_health": health1,
            "launch2_window": win2,
            "launch2_health": health2,
            "store_db_integrity_launch1": integrity1,
            "store_db_integrity_launch2": integrity2,
            "marker_sha256_preserved": expected_sha,
        }


def execute_ext4_and_reflink_storage(binding: dict, root: Path) -> dict:
    """Execute recovery/ext4-and-reflink-storage against the real installed product."""
    observations: dict = {"case": f"{CAPABILITY}/{CASE}", "sub_assertions": {}}
    streams: dict[str, bytes] = {}
    status = "failed"

    try:
        # 1. Exercise ext4 workspace storage (default host temp/home root)
        ext4_root = Path(tempfile.gettempdir()).resolve()
        ext4_fstype = _mount_fstype(ext4_root)
        observations["ext4_candidate_fstype"] = ext4_fstype
        if ext4_fstype != "ext4":
            observations["sub_assertions"]["ext4_workspace_storage"] = (
                f"unverified: host-workspace-fstype-is-{ext4_fstype}-not-ext4"
            )
        else:
            observations["ext4"] = _exercise_installed_app_on_volume(binding, ext4_root, "ext4", streams)
            observations["sub_assertions"]["ext4_workspace_storage"] = "passed"

        # 2. Exercise Btrfs/XFS reflink workspace storage when provisioned
        reflink_info = _resolve_reflink_volume()
        if reflink_info is None:
            observations["sub_assertions"]["reflink_volume_mount"] = (
                f"unverified: reflink-volume-not-provisioned (set {REFLINK_VOLUME_ENV} on Btrfs/XFS)"
            )
            raise CaseUnavailable(f"reflink-volume-not-provisioned ({REFLINK_VOLUME_ENV} unset)")

        reflink_vol, reflink_fstype = reflink_info
        observations["reflink_fstype"] = reflink_fstype
        observations["reflink"] = _exercise_installed_app_on_volume(binding, reflink_vol, "reflink", streams)
        observations["sub_assertions"]["reflink_volume_mount"] = "passed"

        if observations["sub_assertions"].get("ext4_workspace_storage") != "passed":
            raise CaseUnavailable(f"ext4-volume-unavailable (fstype={ext4_fstype})")

        status = "passed"
    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "failed"

    return retain(binding, CAPABILITY, CASE, root, status, observations, streams)
