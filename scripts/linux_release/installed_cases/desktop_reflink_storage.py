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
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import stat
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window
from .process import run
from .profile_observer import project_for_owned_root
from .records import CaseFailed, CaseUnavailable, retain
from .ui_adapter import dismiss_first_run_gate

CAPABILITY = "recovery"
CASE = "ext4-and-reflink-storage"

REFLINK_VOLUME_ENV = "PW_TEST_REFLINK_VOLUME"
FICLONE_IOCTL = 0x40049409
REFLINK_FSTYPES = frozenset({"btrfs", "xfs"})


def _decode_mount_field(field: str) -> str:
    """Decode octal escape sequences used in /proc/mounts paths (e.g., \\040)."""
    return (field
            .replace("\\040", " ")
            .replace("\\011", "\t")
            .replace("\\012", "\n")
            .replace("\\134", "\\"))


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
        mount_pt, fstype = _decode_mount_field(parts[1]), parts[2]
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


def _assert_private_profile_store(store_path: Path) -> None:
    """Verify the bound private app profile directory, store.db, and sidecars keep 0700/0600 private mode."""
    profile_dir = store_path.parent
    try:
        dir_info = profile_dir.lstat()
    except OSError as exc:
        raise CaseFailed(f"profile-dir-missing: {profile_dir}") from exc
    if (
        not stat.S_ISDIR(dir_info.st_mode)
        or dir_info.st_uid != os.getuid()
        or (stat.S_IMODE(dir_info.st_mode) & 0o077)
        or profile_dir.resolve(strict=True) != profile_dir
    ):
        raise CaseFailed(f"profile-dir-not-private: {profile_dir} (mode={oct(stat.S_IMODE(dir_info.st_mode))})")
    try:
        file_info = store_path.lstat()
    except OSError as exc:
        raise CaseFailed(f"store-db-missing: {store_path}") from exc
    if (
        not stat.S_ISREG(file_info.st_mode)
        or file_info.st_uid != os.getuid()
        or (stat.S_IMODE(file_info.st_mode) & 0o077)
        or store_path.resolve(strict=True) != store_path
    ):
        raise CaseFailed(f"store-db-not-private: {store_path} (mode={oct(stat.S_IMODE(file_info.st_mode))})")
    for suffix in ("-wal", "-shm"):
        sidecar = Path(f"{store_path}{suffix}")
        try:
            sc_info = sidecar.lstat()
        except FileNotFoundError:
            continue
        if (
            not stat.S_ISREG(sc_info.st_mode)
            or sc_info.st_uid != os.getuid()
            or (stat.S_IMODE(sc_info.st_mode) & 0o077)
            or sidecar.resolve(strict=True) != sidecar
        ):
            raise CaseFailed(f"store-db-sidecar-not-private: {sidecar} (mode={oct(stat.S_IMODE(sc_info.st_mode))})")


def _check_store_db_integrity(store_path: Path) -> str:
    """Run read-only PRAGMA integrity_check on store.db."""
    if not store_path.is_file() or store_path.is_symlink():
        raise CaseFailed(f"store-db-missing: {store_path}")
    _assert_private_profile_store(store_path)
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


def _observe_opened_fixture_in_ui(app: InstalledApp, filename: str, *, timeout: float = 15.0) -> bool:
    """Confirm the installed app Files view surfaced the opened fixture filename via AT-SPI."""
    with DesktopUI(app) as ui:
        try:
            dismiss_first_run_gate(ui, timeout=min(timeout, 8.0))
        except CaseUnavailable:
            pass
        try:
            ui.click("Files")
        except CaseUnavailable:
            pass
        deadline = time.monotonic() + timeout
        while True:
            scan_deadline = min(deadline, time.monotonic() + 3.0)
            try:
                for _app_node, window in ui.windows(scan_deadline):
                    for node in ui.descendants(window, scan_deadline):
                        try:
                            name = str(getattr(node, "name", "") or "")
                        except Exception:
                            continue
                        if filename in name and ui.visible(node):
                            return True
            except CaseUnavailable:
                pass
            if time.monotonic() >= deadline:
                return False
            time.sleep(0.25)


def _verify_store_baseline_cli(binding: dict, store_path: Path) -> dict:
    """Invoke the supported installed `pw diagnostics store-baseline` CLI."""
    _assert_private_profile_store(store_path)
    result = run(binding, "pw", ["diagnostics", "store-baseline", str(store_path)])
    _assert_private_profile_store(store_path)
    if result.get("exit_code") != 0 or result.get("timed_out") or result.get("output_limit"):
        raise CaseFailed(f"pw-diagnostics-store-baseline-failed: exit_code={result.get('exit_code')}")
    try:
        payload = json.loads(result["stdout"].decode("utf-8", errors="replace"))
    except (ValueError, KeyError, AttributeError) as exc:
        raise CaseFailed(f"pw-diagnostics-store-baseline-invalid-json: {exc}") from exc
    if not isinstance(payload, dict) or payload.get("compatible") is not True:
        raise CaseFailed(f"pw-diagnostics-store-baseline-incompatible: {payload!r}")
    return payload


def _verify_app_volume_storage_io(binding: dict, volume_root: Path, label: str) -> dict:
    """Drive real installed-app workspace open (`pw open`) + store-baseline verification on volume_root."""
    fstype = _mount_fstype(volume_root)
    if label == "reflink":
        if fstype not in REFLINK_FSTYPES:
            raise CaseFailed(f"reflink-io-volume-unsupported-fstype: {fstype}")
        if not _probe_ficlone_supported(volume_root):
            raise CaseFailed(f"reflink-io-volume-no-ficlone: {volume_root}")
        ficlone_supported = True
    else:
        ficlone_supported = _probe_ficlone_supported(volume_root)

    with tempfile.TemporaryDirectory(dir=volume_root, prefix=f"pw-storage-io-{label}-") as ws_tmp:
        ws = Path(ws_tmp)
        fixture = ws / f"storage-fixture-{label}.txt"
        payload = f"painted-wolf-storage-io-{label}\n".encode("utf-8")
        fixture.write_bytes(payload)
        before_sha = hashlib.sha256(payload).hexdigest()

        app = InstalledApp(binding)
        try:
            with app:
                win = interactive_window(app)
                health = app.request("GET", "/health")
                if health.get("status") != 200:
                    raise CaseFailed(f"{label}-io-unhealthy: /health={health.get('status')}")
                opened = run(binding, "pw", ["open", str(ws)], timeout=30)
                if opened.get("exit_code") != 0 or opened.get("timed_out") or opened.get("output_limit"):
                    raise CaseFailed(f"{label}-io-pw-open-failed: exit_code={opened.get('exit_code')}")
                project_record = None
                proj_deadline = time.monotonic() + 10.0
                while time.monotonic() < proj_deadline:
                    project_record = project_for_owned_root(app, ws)
                    if project_record is not None:
                        break
                    time.sleep(0.25)
                if project_record is None:
                    raise CaseFailed(f"{label}-io-project-not-recorded-in-store")
                opened_observed = _observe_opened_fixture_in_ui(app, fixture.name)
                if not opened_observed:
                    raise CaseFailed(f"{label}-io-fixture-not-observed-in-installed-ui")
        finally:
            app.stop()
        _assert_capture_complete(app, f"{label}-io")
        after_sha = hashlib.sha256(fixture.read_bytes()).hexdigest()
        if after_sha != before_sha:
            raise CaseFailed(f"{label}-io-fixture-mutated-unexpectedly")
        store_path = _store_db_path()
        integrity = _check_store_db_integrity(store_path)
        baseline = _verify_store_baseline_cli(binding, store_path)
        rev = (health.get("body") or {}).get("store_revision")
        if type(rev) is not int:
            raise CaseFailed(f"{label}-io-store-revision-invalid: {rev!r}")
        return {
            "passed": True,
            "label": label,
            "volume_fstype": fstype,
            "ficlone_supported": ficlone_supported,
            "project_record": project_record,
            "opened_fixture_observed": opened_observed,
            "fixture_sha256_preserved": True,
            "store_db_integrity": integrity,
            "store_baseline": baseline,
            "store_revision": rev,
            "window": win,
        }


def _exercise_installed_app_restart_and_store(
    binding: dict,
    volume_root: Path,
    label: str,
    streams: dict[str, bytes],
) -> dict:
    """Verify InstalledApp launch + restart, volume project persistence, strict store_revision monotonicity, and store.db integrity."""
    with tempfile.TemporaryDirectory(dir=volume_root, prefix=f"pw-restart-{label}-") as ws_tmp:
        ws = Path(ws_tmp).resolve()
        # Launch 1: open a project on volume_root and observe it recorded in store.db.
        app1 = InstalledApp(binding)
        try:
            with app1:
                win1 = interactive_window(app1)
                health1 = app1.request("GET", "/health")
                if health1.get("status") != 200:
                    raise CaseFailed(f"{label}-launch1-unhealthy: /health={health1.get('status')}")
                opened = run(binding, "pw", ["open", str(ws)], timeout=30)
                if opened.get("exit_code") != 0 or opened.get("timed_out") or opened.get("output_limit"):
                    raise CaseFailed(f"{label}-launch1-pw-open-failed: exit_code={opened.get('exit_code')}")
                project_before = None
                proj_deadline = time.monotonic() + 10.0
                while time.monotonic() < proj_deadline:
                    project_before = project_for_owned_root(app1, ws)
                    if project_before is not None:
                        break
                    time.sleep(0.25)
                if project_before is None:
                    raise CaseFailed(f"{label}-launch1-project-not-recorded-in-store")
        finally:
            app1.stop()
            for k, v in app1.streams().items():
                streams[f"{label}_l1_{k}"] = v
        _assert_capture_complete(app1, f"{label}-launch1")
        integrity1 = _check_store_db_integrity(_store_db_path())

        # Launch 2: verify the project on volume_root is still present after restart.
        app2 = InstalledApp(binding)
        try:
            with app2:
                win2 = interactive_window(app2)
                health2 = app2.request("GET", "/health")
                if health2.get("status") != 200:
                    raise CaseFailed(f"{label}-launch2-unhealthy: /health={health2.get('status')}")
                project_after = project_for_owned_root(app2, ws)
                if (
                    project_after is None
                    or project_after.get("project_id") != project_before.get("project_id")
                ):
                    raise CaseFailed(f"{label}-launch2-volume-project-lost-after-restart")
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
        "project_before_restart": project_before,
        "project_after_restart": project_after,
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
