"""Real installed-product driver for recovery/low-and-full-disk (Decisions 080/081/083).

Exercises the actual installed Painted Wolf Code against a real bounded tmpfs
$HOME mount filled to kernel ENOSPC pressure, asserting externally visible
fail-closed handling (no unhandled SIGSEGV/SIGABRT crash) and zero SQLite
database corruption upon freeing space and restarting.

Never substitutes a test-side temp-file write/delete for real installed-app
execution; honestly returns CaseUnavailable when a bounded tmpfs mount cannot
be created in the current privilege context.
"""
from __future__ import annotations

import errno
import os
from pathlib import Path
import shutil
import signal
import sqlite3
import subprocess
import tempfile

from .app import InstalledApp
from .desktop_ui import interactive_window
from .records import CaseFailed, CaseUnavailable, retain

CAPABILITY = "recovery"
CASE = "low-and-full-disk"

DEFAULT_TMPFS_SIZE_MB = 32
LOW_DISK_THRESHOLD_BYTES = 64 * 1024
BALLAST_FILENAME = ".pw-enospc-ballast.bin"
BALLAST_CHUNK_BYTES = 256 * 1024

FATAL_SIGNALS = frozenset({
    signal.SIGSEGV.value,
    signal.SIGABRT.value,
    signal.SIGBUS.value,
    signal.SIGILL.value,
    signal.SIGFPE.value,
})

DISK_ERROR_TOKENS = (
    "no space left on device",
    "enospc",
    "disk full",
    "database or disk is full",
    "sqlite_full",
    "insufficient disk space",
    "storage full",
    "write failed",
)


def _free_bytes(path: Path) -> int:
    stats = os.statvfs(path)
    return int(stats.f_bavail) * int(stats.f_frsize)


def _mount_bounded_tmpfs(mount_point: Path, size_mb: int = DEFAULT_TMPFS_SIZE_MB) -> tuple[bool, list[str]]:
    """Mount a real size-bounded tmpfs at mount_point.

    Returns (used_sudo, mount_command). Raises CaseUnavailable when the host
    does not permit mounting a bounded tmpfs without interactive privilege
    escalation.
    """
    uid = os.getuid()
    gid = os.getgid()
    opts = f"size={size_mb}m,mode=0700,uid={uid},gid={gid}"
    base_cmd = ["/bin/mount", "-t", "tmpfs", "-o", opts, "tmpfs", str(mount_point)]
    used_sudo = os.geteuid() != 0
    cmd = ["/usr/bin/sudo", "-n", *base_cmd] if used_sudo else base_cmd
    try:
        proc = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=15,
            check=False,
            env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"},
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise CaseUnavailable(
            f"bounded-tmpfs-home-mount-unavailable: {type(exc).__name__}: {exc}"
        ) from exc
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout or "").strip()
        raise CaseUnavailable(
            f"bounded-tmpfs-home-mount-unavailable (rc={proc.returncode}): {detail}"
        )
    return used_sudo, cmd


def _unmount_bounded_tmpfs(mount_point: Path, *, used_sudo: bool) -> dict:
    base_cmd = ["/bin/umount", str(mount_point)]
    cmd = ["/usr/bin/sudo", "-n", *base_cmd] if used_sudo else base_cmd
    try:
        proc = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=15,
            check=False,
            env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"},
        )
        return {"returncode": proc.returncode, "stderr": (proc.stderr or "").strip()[:240]}
    except (OSError, subprocess.SubprocessError) as exc:
        return {"returncode": -1, "stderr": f"{type(exc).__name__}: {exc}"}


def _fill_to_enospc(mount_point: Path) -> dict:
    """Fill the bounded tmpfs until the kernel returns ENOSPC (unbuffered so close() never re-raises)."""
    ballast = mount_point / BALLAST_FILENAME
    written = 0
    enospc_hit = False
    chunk = b"\x00" * BALLAST_CHUNK_BYTES
    small_chunk = b"\x00" * 4096
    handle = ballast.open("wb", buffering=0)
    try:
        for block in (chunk, small_chunk, b"\x00" * 512):
            while True:
                try:
                    n = handle.write(block)
                    written += int(n) if n is not None else len(block)
                except OSError as exc:
                    if exc.errno == errno.ENOSPC:
                        enospc_hit = True
                        break
                    raise
    finally:
        try:
            handle.close()
        except OSError as exc:
            if exc.errno == errno.ENOSPC:
                enospc_hit = True
            else:
                raise
    free_after = _free_bytes(mount_point)
    return {
        "ballast_path": str(ballast),
        "ballast_bytes_written": written,
        "enospc_hit": enospc_hit,
        "free_bytes_after_fill": free_after,
    }


def _find_sqlite_databases(home: Path) -> list[Path]:
    """Locate SQLite database files created by Painted Wolf Code under home."""
    found: list[Path] = []
    for root_dir, _dirs, files in os.walk(home):
        for name in sorted(files):
            if name == BALLAST_FILENAME:
                continue
            path = Path(root_dir) / name
            if path.suffix in {".db", ".sqlite", ".sqlite3"}:
                found.append(path)
                continue
            try:
                with path.open("rb") as stream:
                    header = stream.read(16)
                if header == b"SQLite format 3\x00":
                    found.append(path)
            except OSError:
                continue
    return sorted(set(found))


def _check_sqlite_integrity(db_paths: list[Path]) -> list[dict]:
    """Run read-only PRAGMA integrity_check on each discovered SQLite database."""
    results: list[dict] = []
    for path in db_paths:
        entry: dict = {"path": str(path), "ok": False, "rows": []}
        try:
            conn = sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=5.0)
            try:
                conn.execute("PRAGMA query_only = ON")
                conn.execute("PRAGMA trusted_schema = OFF")
                rows = [row[0] for row in conn.execute("PRAGMA integrity_check").fetchall()]
            finally:
                conn.close()
            entry["rows"] = rows
            entry["ok"] = rows == ["ok"]
        except sqlite3.DatabaseError as exc:
            entry["error"] = f"{type(exc).__name__}: {exc}"
        results.append(entry)
    return results


def _assert_capture_complete(app: InstalledApp, reason: str) -> None:
    if app.observations.get("capture_complete") is not True or app.observations.get("output_limit"):
        raise CaseFailed(reason)


def _detect_fatal_signal(returncode: int | None) -> int | None:
    """Return the fatal signal number if returncode represents an unhandled fatal crash."""
    if returncode is None:
        return None
    if returncode < 0 and (-returncode) in FATAL_SIGNALS:
        return -returncode
    if returncode > 128 and (returncode - 128) in FATAL_SIGNALS:
        return returncode - 128
    return None


def _observe_enospc_error(streams: dict[str, bytes], error: BaseException | None) -> dict:
    """Inspect captured process streams and raised error for externally visible fail-closed reporting."""
    combined = "\n".join(
        raw.decode("utf-8", errors="replace") for raw in streams.values()
    )
    if error is not None:
        combined = f"{combined}\n{type(error).__name__}: {error}"
    lowered = combined.lower()
    matched = [token for token in DISK_ERROR_TOKENS if token in lowered]
    return {
        "matched_error_tokens": matched,
        "fail_closed_error_observed": bool(matched) or error is not None,
    }


def execute_low_and_full_disk(binding: dict, root: Path) -> dict:
    """Execute recovery/low-and-full-disk against the real installed product."""
    observations: dict = {"case": f"{CAPABILITY}/{CASE}"}
    streams: dict[str, bytes] = {}
    status = "failed"

    orig_home = os.environ.get("HOME")
    orig_xauth = os.environ.get("XAUTHORITY")
    tmpfs_dir = Path(tempfile.mkdtemp(prefix="pw-low-disk-home-"))
    mounted = False
    used_sudo = False

    try:
        used_sudo, mount_cmd = _mount_bounded_tmpfs(tmpfs_dir, DEFAULT_TMPFS_SIZE_MB)
        mounted = True
        observations["tmpfs_mount"] = {
            "mount_point": str(tmpfs_dir),
            "size_mb": DEFAULT_TMPFS_SIZE_MB,
            "used_sudo": used_sudo,
            "command": mount_cmd,
            "initial_free_bytes": _free_bytes(tmpfs_dir),
        }

        if orig_xauth is None and orig_home:
            default_xauth = Path(orig_home) / ".Xauthority"
            if default_xauth.is_file():
                os.environ["XAUTHORITY"] = str(default_xauth)
        os.environ["HOME"] = str(tmpfs_dir)

        # Phase 1: Healthy baseline launch on bounded tmpfs $HOME.
        baseline_app = InstalledApp(binding)
        try:
            with baseline_app:
                observations["baseline_window"] = interactive_window(baseline_app)
                health = baseline_app.request("GET", "/health")
                observations["baseline_health"] = health
                if health.get("status") != 200:
                    raise CaseFailed(
                        f"baseline launch on bounded tmpfs returned /health={health.get('status')}"
                    )
        finally:
            baseline_app.stop()
            observations["baseline_desktop"] = baseline_app.observations
            for key, raw in baseline_app.streams().items():
                streams[f"baseline_{key}"] = raw
        _assert_capture_complete(baseline_app, "baseline-launch-capture-incomplete")

        baseline_dbs = _find_sqlite_databases(tmpfs_dir)
        baseline_checks = _check_sqlite_integrity(baseline_dbs)
        observations["baseline_databases"] = baseline_checks
        if not baseline_dbs:
            raise CaseFailed("no-app-database-observed-on-bounded-home")
        if any(not item["ok"] for item in baseline_checks):
            raise CaseFailed("baseline-sqlite-integrity-check-failed")

        baseline_rev = observations["baseline_health"].get("body", {}).get("store_revision")

        # Phase 2: Fill bounded tmpfs to real kernel ENOSPC and exercise installed app.
        fill_info = _fill_to_enospc(tmpfs_dir)
        observations["disk_pressure"] = fill_info
        if not fill_info["enospc_hit"] or fill_info["free_bytes_after_fill"] > LOW_DISK_THRESHOLD_BYTES:
            raise CaseUnavailable("bounded-tmpfs-did-not-reach-enospc-threshold")

        pressure_app = InstalledApp(binding, timeout=20)
        pressure_error: BaseException | None = None
        pressure_health: dict | None = None
        try:
            with pressure_app:
                pressure_health = pressure_app.request("GET", "/health")
        except (CaseUnavailable, CaseFailed):
            raise
        except (OSError, ValueError) as exc:
            pressure_error = exc
        finally:
            pressure_app.stop()
            observations["pressure_desktop"] = pressure_app.observations
            pressure_streams = pressure_app.streams()
            for key, raw in pressure_streams.items():
                streams[f"pressure_{key}"] = raw

        returncode = pressure_app.observations.get("exit_code")
        fatal_sig = _detect_fatal_signal(returncode)
        observations["pressure_returncode"] = returncode
        observations["pressure_fatal_signal"] = fatal_sig
        observations["pressure_health"] = pressure_health
        if fatal_sig is not None:
            raise CaseFailed(
                f"installed-app-crashed-with-fatal-signal-under-enospc (signal={fatal_sig})"
            )

        enospc_obs = _observe_enospc_error(pressure_streams, pressure_error)
        observations["pressure_error_observation"] = enospc_obs
        if not enospc_obs["fail_closed_error_observed"] and (
            pressure_health is None or pressure_health.get("status") == 200
        ):
            # App remained healthy or reported no error; still verify zero corruption below,
            # but record that ENOSPC did not trigger a visible refusal on launch.
            observations["pressure_launch_refused"] = False
        else:
            observations["pressure_launch_refused"] = True

        # Phase 3: Free space, verify zero DB corruption, and confirm clean recovery launch.
        ballast_path = Path(fill_info["ballast_path"])
        if ballast_path.exists():
            ballast_path.unlink()
        observations["free_bytes_after_release"] = _free_bytes(tmpfs_dir)

        post_dbs = _find_sqlite_databases(tmpfs_dir)
        post_checks = _check_sqlite_integrity(post_dbs)
        observations["post_enospc_databases"] = post_checks
        baseline_rel = {p.relative_to(tmpfs_dir) for p in baseline_dbs}
        post_rel = {p.relative_to(tmpfs_dir) for p in post_dbs}
        missing_dbs = sorted(str(p) for p in (baseline_rel - post_rel))
        if missing_dbs:
            observations["missing_post_enospc_databases"] = missing_dbs
            raise CaseFailed(f"sqlite-database-missing-after-enospc: {', '.join(missing_dbs)}")
        if not post_dbs or any(not item["ok"] for item in post_checks):
            raise CaseFailed("sqlite-database-corrupted-after-enospc")

        recovery_app = InstalledApp(binding)
        try:
            with recovery_app:
                observations["recovery_window"] = interactive_window(recovery_app)
                recovery_health = recovery_app.request("GET", "/health")
                observations["recovery_health"] = recovery_health
                if recovery_health.get("status") != 200:
                    raise CaseFailed(
                        f"post-enospc recovery launch returned /health={recovery_health.get('status')}"
                    )
        finally:
            recovery_app.stop()
            observations["recovery_desktop"] = recovery_app.observations
            for key, raw in recovery_app.streams().items():
                streams[f"recovery_{key}"] = raw
        _assert_capture_complete(recovery_app, "recovery-launch-capture-incomplete")

        recovery_rev = observations["recovery_health"].get("body", {}).get("store_revision")
        if (
            isinstance(baseline_rev, int)
            and isinstance(recovery_rev, int)
            and recovery_rev < baseline_rev
        ):
            raise CaseFailed(
                f"store-revision-regressed-after-enospc ({recovery_rev} < {baseline_rev})"
            )

        status = "passed"
    except (OSError, ValueError) as exc:
        observations["error_type"] = type(exc).__name__
        observations["reason"] = str(exc)
        status = "unverified" if isinstance(exc, CaseUnavailable) else "failed"
    finally:
        if orig_home is None:
            os.environ.pop("HOME", None)
        else:
            os.environ["HOME"] = orig_home
        if orig_xauth is None:
            os.environ.pop("XAUTHORITY", None)
        else:
            os.environ["XAUTHORITY"] = orig_xauth
        unmounted_ok = not mounted
        if mounted:
            umount_res = _unmount_bounded_tmpfs(tmpfs_dir, used_sudo=used_sudo)
            observations["tmpfs_unmount"] = umount_res
            unmounted_ok = umount_res.get("returncode") == 0
            if not unmounted_ok:
                observations["tmpfs_unmount_failed"] = True
                if status == "passed":
                    status = "failed"
                    observations["reason"] = "bounded-tmpfs-unmount-failed"
        if unmounted_ok:
            shutil.rmtree(tmpfs_dir, ignore_errors=True)

    return retain(binding, CAPABILITY, CASE, root, status, observations, streams)
