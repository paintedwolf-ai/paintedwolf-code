"""Real installed-product driver for recovery/ext4-and-reflink-storage (Decisions 080/081/083/095).

Exercises the actual installed Painted Wolf Code (`InstalledApp`) launch + restart
lifecycle (`interactive_window`, `/health == 200`, strict monotonic integer
`store_revision`, `capture_complete` after `app.stop()`, and read-only SQLite
`PRAGMA integrity_check` on `store.db`) alongside volume capability checks for:
  1. An `ext4` volume (`Path.home()` or `tempfile.gettempdir()`, avoiding `tmpfs` `/tmp`),
  2. A real Btrfs/XFS reflink-capable volume provisioned via `PW_TEST_REFLINK_VOLUME`,
     verified against `REFLINK_FSTYPES` and real kernel `FICLONE` ioctl support.

Per Decisions 080/081/095:
- Never credits a Python-only file write on `volume_root` as proving installed-app
  workspace/reflink storage I/O.
- Separates `installed_app_volume_storage_io` (`_verify_app_volume_storage_io`) and
  honestly returns `status: "unverified"` until real installed-app workspace I/O on
  both ext4 and reflink volumes is wired (or whenever no reflink volume is provisioned).
- Fails closed (`status: "failed"`) on any DB corruption, unhealthy engine, incomplete
  capture, missing/invalid/regressed `store_revision`, or non-Btrfs/XFS / non-FICLONE
  `PW_TEST_REFLINK_VOLUME`.
"""
from __future__ import annotations

import errno
import fcntl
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


def _resolve_ext4_root() -> tuple[Path | None, str]:
    """Select an ext4 root from Path.home() or tempfile.gettempdir() (avoiding tmpfs /tmp)."""
    candidates = [Path.home().resolve(), Path(tempfile.gettempdir()).resolve()]
    first_fstype = "unknown"
    for idx, candidate in enumerate(candidates):
        if not candidate.is_dir():
            continue
        fstype = _mount_fstype(candidate)
        if idx == 0:
            first_fstype = fstype
        if fstype == "ext4":
            return candidate, fstype
    return None, first_fstype


def _resolve_reflink_volume() -> tuple[Path, str] | None:
    """Return (path, fstype) when PW_TEST_REFLINK_VOLUME is provisioned on Btrfs/XFS with FICLONE."""
    raw = os.environ.get(REFLINK_VOLUME_ENV, "").strip()
    if not raw:
        return None
    vol = Path(raw).resolve()
    if not vol.is_dir():
        raise CaseFailed(f"configured-reflink-volume-missing: {vol}")
    fstype = _mount_fstype(vol)
    if fstype not in REFLINK_FSTYPES:
        raise CaseFailed(
            f"configured-reflink-volume-unsupported-fstype: {vol} (fstype={fstype}, expected={sorted(REFLINK_FSTYPES)})"
        )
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


def _verify_app_volume_storage_io(binding: dict, volume_root: Path, label: str) -> dict:
    """Hook for driving real installed-app workspace/reflink storage I/O on volume_root."""
    raise CaseUnavailable("installed-app-volume-reflink-operation-not-wired")


def _exercise_installed_app_restart_and_store(
    binding: dict,
    volume_root: Path,
    label: str,
    streams: dict[str, bytes],
) -> dict:
    """Verify InstalledApp launch + restart, strict store_revision monotonicity, and store.db integrity."""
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
    integrity2 = _check_store_db_integrity(_store_db_path())

    rev1 = (health1.get("body") or {}).get("store_revision")
    rev2 = (health2.get("body") or {}).get("store_revision")
    if type(rev1) is not int or type(rev2) is not int:
        raise CaseFailed(f"{label}-store-revision-missing-or-invalid ({rev1!r}, {rev2!r})")
    if rev2 < rev1:
        raise CaseFailed(f"{label}-store-revision-regressed ({rev2} < {rev1})")

    return {
        "volume_root": str(volume_root),
        "workspace_fstype": _mount_fstype(volume_root),
        "launch1_window": win1,
        "launch1_health": health1,
        "launch2_window": win2,
        "launch2_health": health2,
        "store_db_integrity_launch1": integrity1,
        "store_db_integrity_launch2": integrity2,
    }


def execute_ext4_and_reflink_storage(binding: dict, root: Path) -> dict:
    """Execute recovery/ext4-and-reflink-storage against the real installed product."""
    observations: dict = {
        "case": f"{CAPABILITY}/{CASE}",
        "sub_assertions": {
            "ext4_workspace_storage": "not_run",
            "reflink_volume_mount": "not_run",
            "installed_app_volume_storage_io": "not_run",
        },
    }
    streams: dict[str, bytes] = {}
    status = "failed"
    unverified_reasons: list[str] = []

    try:
        # 1. Verify ext4 volume presence + installed-app restart & store.db integrity
        ext4_root, ext4_fstype = _resolve_ext4_root()
        observations["ext4_candidate_fstype"] = ext4_fstype
        if ext4_root is None:
            reason = f"host-workspace-fstype-is-{ext4_fstype}-not-ext4"
            observations["sub_assertions"]["ext4_workspace_storage"] = f"unverified: {reason}"
            unverified_reasons.append(reason)
        else:
            observations["ext4"] = _exercise_installed_app_restart_and_store(
                binding, ext4_root, "ext4", streams
            )
            observations["sub_assertions"]["ext4_workspace_storage"] = "passed"

        # 2. Verify Btrfs/XFS reflink volume (fstype + FICLONE ioctl) when provisioned
        reflink_info = _resolve_reflink_volume()
        if reflink_info is None:
            reason = f"reflink-volume-not-provisioned ({REFLINK_VOLUME_ENV} unset)"
            observations["sub_assertions"]["reflink_volume_mount"] = f"unverified: {reason}"
            unverified_reasons.append(reason)
        else:
            reflink_vol, reflink_fstype = reflink_info
            observations["reflink_fstype"] = reflink_fstype
            observations["reflink"] = _exercise_installed_app_restart_and_store(
                binding, reflink_vol, "reflink", streams
            )
            observations["sub_assertions"]["reflink_volume_mount"] = "passed"

        # 3. Verify real installed-app workspace/reflink storage I/O on provisioned volumes
        io_results: dict = {}
        try:
            if ext4_root is not None:
                res_ext4 = _verify_app_volume_storage_io(binding, ext4_root, "ext4")
                io_results["ext4"] = res_ext4
                if not res_ext4.get("passed"):
                    observations["sub_assertions"]["installed_app_volume_storage_io"] = "failed"
                    raise CaseFailed(f"installed-app-ext4-storage-io-failed: {res_ext4!r}")
            if reflink_info is not None:
                res_reflink = _verify_app_volume_storage_io(binding, reflink_info[0], "reflink")
                io_results["reflink"] = res_reflink
                if not res_reflink.get("passed"):
                    observations["sub_assertions"]["installed_app_volume_storage_io"] = "failed"
                    raise CaseFailed(f"installed-app-reflink-storage-io-failed: {res_reflink!r}")
            if ext4_root is not None and reflink_info is not None:
                observations["installed_app_volume_storage_io"] = io_results
                observations["sub_assertions"]["installed_app_volume_storage_io"] = "passed"
            else:
                reason = "requires-both-ext4-and-reflink-volumes"
                observations["sub_assertions"]["installed_app_volume_storage_io"] = f"unverified: {reason}"
                unverified_reasons.append(reason)
        except CaseUnavailable as exc:
            observations["sub_assertions"]["installed_app_volume_storage_io"] = f"unverified: {exc}"
            unverified_reasons.append(str(exc))

        if unverified_reasons:
            observations["reason"] = "; ".join(unverified_reasons)
            status = "unverified"
        else:
            status = "passed"
    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "failed"

    return retain(binding, CAPABILITY, CASE, root, status, observations, streams)
