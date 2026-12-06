"""Real installed-product protected-GUI driver for files/same-and-cross-volume-trash."""
from __future__ import annotations

import hashlib
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import time
import urllib.parse

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .process import run
from .records import CaseFailed, CaseUnavailable, retain

TRASH_CASE = ("files", "same-and-cross-volume-trash")
CANARY_NAME = "qualification-trash-canary.txt"
CANARY_CONTENT = b"Painted Wolf Code installed trash qualification canary.\n"


def _resolve_trash_root(env: dict[str, str]) -> Path:
    xdg_data = (env.get("XDG_DATA_HOME") or "").strip()
    if xdg_data:
        return Path(xdg_data) / "Trash"
    home = (env.get("HOME") or "").strip()
    base = Path(home) if home else Path.home()
    return base / ".local" / "share" / "Trash"


def _parse_trashinfo(path: Path) -> dict | None:
    try:
        text = path.read_text(encoding="utf-8")
    except OSError:
        return None
    in_section = False
    raw_path: str | None = None
    deletion_date: str | None = None
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        if line.startswith("[") and line.endswith("]"):
            in_section = line == "[Trash Info]"
            continue
        if not in_section or "=" not in line:
            continue
        key, value = line.split("=", 1)
        key = key.strip()
        value = value.strip()
        if key == "Path":
            raw_path = urllib.parse.unquote(value)
        elif key == "DeletionDate":
            deletion_date = value
    if not raw_path or not deletion_date:
        return None
    return {"path": raw_path, "deletion_date": deletion_date}


def _find_trashed_entry(
    trash_root: Path,
    original_path: Path,
    expected_bytes: bytes,
    *,
    extra_expected_paths: set[str] | None = None,
) -> dict | None:
    info_dir = trash_root / "info"
    files_dir = trash_root / "files"
    if not info_dir.is_dir() or not files_dir.is_dir():
        return None
    expected_paths = {str(original_path)}
    if extra_expected_paths:
        expected_paths.update(extra_expected_paths)
    try:
        expected_paths.add(str(original_path.resolve()))
    except OSError:
        pass
    expected_sha = hashlib.sha256(expected_bytes).hexdigest()
    for info_file in sorted(info_dir.glob("*.trashinfo")):
        parsed = _parse_trashinfo(info_file)
        if not parsed or parsed["path"] not in expected_paths:
            continue
        stem = info_file.name[: -len(".trashinfo")]
        trashed_file = files_dir / stem
        if not trashed_file.is_file() or trashed_file.is_symlink():
            continue
        try:
            payload = trashed_file.read_bytes()
        except OSError:
            continue
        if payload != expected_bytes:
            continue
        return {
            "entry_id": stem,
            "trash_file": str(trashed_file),
            "trash_info": str(info_file),
            "original_path": parsed["path"],
            "deletion_date": parsed["deletion_date"],
            "bytes": len(payload),
            "sha256": expected_sha,
        }
    return None


def _find_cross_volume_trashed_entry(
    mount_top: Path,
    original_path: Path,
    expected_bytes: bytes,
) -> dict | None:
    uid = os.getuid()
    rel_paths: set[str] = set()
    try:
        rel_paths.add(str(original_path.relative_to(mount_top)))
    except ValueError:
        pass
    try:
        rel_paths.add(str(original_path.resolve().relative_to(mount_top.resolve())))
    except (OSError, ValueError):
        pass
    for trash_dir in (mount_top / f".Trash-{uid}", mount_top / ".Trash" / str(uid)):
        found = _find_trashed_entry(
            trash_dir,
            original_path,
            expected_bytes,
            extra_expected_paths=rel_paths,
        )
        if found is not None:
            return found
    return None


class _CrossVolumeMount:
    """Provide a verified distinct-mount directory via env var or disposable tmpfs mount."""

    def __init__(self, home_trash_root: Path):
        self.home_trash_root = home_trash_root
        self.mount_top: Path | None = None
        self._mounted_tmpfs = False
        self._tmpdir: tempfile.TemporaryDirectory | None = None

    def _home_dev(self) -> int:
        probe = self.home_trash_root
        while not probe.exists() and probe.parent != probe:
            probe = probe.parent
        return os.stat(probe).st_dev

    def __enter__(self) -> Path:
        home_dev = self._home_dev()
        configured = (os.environ.get("PW_TEST_TRASH_SECONDARY_MOUNT") or "").strip()
        if configured:
            cand = Path(configured)
            if cand.is_dir() and os.stat(cand).st_dev != home_dev:
                self.mount_top = cand.resolve()
                return self.mount_top
            raise CaseUnavailable("cross-volume-mount-fixture-unavailable")
        sudo_bin = shutil.which("sudo")
        mount_bin = shutil.which("mount")
        if not sudo_bin or not mount_bin:
            raise CaseUnavailable("cross-volume-mount-fixture-unavailable")
        self._tmpdir = tempfile.TemporaryDirectory(prefix="pw-crossvol-trash-")
        mnt = Path(self._tmpdir.name).resolve()
        uid, gid = os.getuid(), os.getgid()
        res = subprocess.run(
            [sudo_bin, "-n", mount_bin, "-t", "tmpfs", "-o", f"size=16m,uid={uid},gid={gid},mode=0700", "tmpfs", str(mnt)],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            timeout=10,
            check=False,
        )
        if res.returncode != 0 or os.stat(mnt).st_dev == home_dev:
            self._tmpdir.cleanup()
            self._tmpdir = None
            raise CaseUnavailable("cross-volume-mount-fixture-unavailable")
        self._mounted_tmpfs = True
        self.mount_top = mnt
        return mnt

    def __exit__(self, *args) -> bool:
        if self._mounted_tmpfs and self.mount_top is not None:
            sudo_bin = shutil.which("sudo")
            umount_bin = shutil.which("umount")
            if sudo_bin and umount_bin:
                subprocess.run(
                    [sudo_bin, "-n", umount_bin, "-l", str(self.mount_top)],
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    timeout=10,
                    check=False,
                )
            self._mounted_tmpfs = False
        if self._tmpdir is not None:
            self._tmpdir.cleanup()
            self._tmpdir = None
        return False


def _find_visible_node(
    ui: DesktopUI,
    *,
    exact_name: str,
    roles: set[int] | None = None,
    timeout: float = 10.0,
):
    deadline = time.monotonic() + timeout
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        try:
            for identity, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if not ui.visible(node):
                        continue
                    if roles is not None and int(node.getRole()) not in roles:
                        continue
                    if (node.name or "").strip() == exact_name:
                        return identity, node
        except CaseUnavailable:
            raise
        except Exception as error:
            if retry_inventory(ui.app, error):
                time.sleep(0.05)
                continue
            raise CaseUnavailable("installed-trash-ui-inventory-unavailable") from None
        time.sleep(0.1)
    raise CaseUnavailable(f"installed-trash-control-not-found:{exact_name}")


def _click_visible_node(
    ui: DesktopUI,
    *,
    exact_name: str,
    roles: set[int] | None = None,
    timeout: float = 10.0,
) -> dict:
    identity, node = _find_visible_node(ui, exact_name=exact_name, roles=roles, timeout=timeout)
    role = int(node.getRole())
    action = node.queryAction()
    if action.nActions <= 0 or action.doAction(0) is not True:
        raise CaseFailed(f"installed app control {exact_name!r} refused AT-SPI doAction(0)")
    return {"pid": identity.get("pid"), "role": role, "name": exact_name}


def _right_click_node(env: dict[str, str], xdotool_bin: str, ui: DesktopUI, node) -> dict:
    app = getattr(ui, "app", None)
    obs = getattr(app, "observations", None)
    if isinstance(obs, dict) and isinstance(obs.get("session"), dict) and obs["session"].get("Type") == "x11":
        try:
            from .x11.ownership import activate_app_window
            activate_app_window(app)
        except Exception:
            pass
    coords = getattr(ui.api, "DESKTOP_COORDS", 0)
    try:
        ext = node.queryComponent().getExtents(coords)
    except Exception:
        raise CaseUnavailable("installed-trash-node-extents-unavailable") from None
    if getattr(ext, "width", 0) <= 0 or getattr(ext, "height", 0) <= 0:
        raise CaseUnavailable("installed-trash-node-extents-empty")
    cx = int(ext.x) + max(int(ext.width) // 2, 1)
    cy = int(ext.y) + max(int(ext.height) // 2, 1)
    try:
        result = subprocess.run(
            [xdotool_bin, "mousemove", str(cx), str(cy), "click", "3"],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
    except subprocess.TimeoutExpired:
        raise CaseUnavailable("xdotool-right-click-timed-out") from None
    if result.returncode != 0:
        raise CaseUnavailable(
            f"xdotool-right-click-failed: rc={result.returncode} stderr={result.stderr[:200]!r}"
        )
    return {"x": cx, "y": cy, "width": int(ext.width), "height": int(ext.height)}


def _dismiss_optional_modals(ui: DesktopUI) -> list[str]:
    dismissed: list[str] = []
    btn_roles = {int(ui.api.ROLE_PUSH_BUTTON)}
    for label in ("Continue", "Get started", "Skip"):
        try:
            _click_visible_node(ui, exact_name=label, roles=btn_roles, timeout=1.5)
            dismissed.append(label)
        except CaseUnavailable:
            continue
    return dismissed


def _create_trash_fixture(root: Path) -> Path:
    base = root / "workspace-fixtures"
    base.mkdir(mode=0o700, exist_ok=True)
    identity = base.lstat()
    if (
        not stat.S_ISDIR(identity.st_mode)
        or identity.st_uid != os.getuid()
        or identity.st_mode & 0o077
        or base.resolve() != base
    ):
        raise ValueError("trash fixture requires its physical private output directory")
    directory = Path(tempfile.mkdtemp(prefix="trash-", dir=base))
    canary = directory / CANARY_NAME
    canary.write_bytes(CANARY_CONTENT)
    return canary


def _trigger_move_to_trash_via_gui(
    ui: DesktopUI,
    *,
    target_name: str,
    env: dict[str, str],
    xdotool_bin: str,
) -> dict:
    obs: dict = {}
    obs["files_tab"] = _click_visible_node(
        ui,
        exact_name="Files",
        roles={int(ui.api.ROLE_PUSH_BUTTON), int(ui.api.ROLE_TOGGLE_BUTTON), int(ui.api.ROLE_PAGE_TAB)},
        timeout=10.0,
    )
    file_roles = {
        int(ui.api.ROLE_PUSH_BUTTON),
        int(ui.api.ROLE_TREE_ITEM),
        int(ui.api.ROLE_LIST_ITEM),
        int(ui.api.ROLE_TABLE_CELL),
    }
    identity, file_node = _find_visible_node(ui, exact_name=target_name, roles=file_roles, timeout=10.0)
    obs["file_node"] = {
        "pid": identity.get("pid"),
        "role": int(file_node.getRole()),
        "name": target_name,
    }
    obs["context_click"] = _right_click_node(env, xdotool_bin, ui, file_node)
    obs["context_menu_item"] = _click_visible_node(
        ui,
        exact_name="Move to trash",
        roles={int(ui.api.ROLE_MENU_ITEM), int(ui.api.ROLE_PUSH_BUTTON)},
        timeout=8.0,
    )
    obs["confirm_dialog_button"] = _click_visible_node(
        ui,
        exact_name="Move to trash",
        roles={int(ui.api.ROLE_PUSH_BUTTON)},
        timeout=8.0,
    )
    return obs


def execute_same_and_cross_volume_trash(binding: dict, root: Path) -> dict:
    """Exercise real installed-app Move to trash via protected GUI and verify XDG Trash."""
    xdotool_bin = shutil.which("xdotool")
    if not xdotool_bin:
        return retain(
            binding,
            "files",
            "same-and-cross-volume-trash",
            root,
            "unverified",
            {"reason": "xdotool-unavailable"},
        )

    canary = _create_trash_fixture(root)
    observations: dict = {
        "fixture_root": str(canary.parent),
        "canary_path": str(canary),
        "sub_assertions": {
            "installed_app_launch_and_health": "not_run",
            "same_volume_trash": "not_run",
            "cross_volume_trash": "unverified: secondary-mount-fixture-unavailable",
        },
    }
    streams: dict[str, bytes] = {}
    app = InstalledApp(binding)
    status = "failed"
    trashed_entry: dict | None = None
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            health = app.request("GET", "/health")
            observations["engine_health"] = health["status"]
            if health["status"] != 200:
                observations["sub_assertions"]["installed_app_launch_and_health"] = "failed"
                raise CaseFailed(f"installed app engine /health returned {health['status']}")
            observations["sub_assertions"]["installed_app_launch_and_health"] = "passed"

            env = dict(os.environ)
            env.update(session_environment(app.observations.get("session", {})))
            env["LC_ALL"] = "C"
            trash_root = _resolve_trash_root(env)
            observations["trash_root"] = str(trash_root)

            with DesktopUI(app) as ui:
                observations["dismissed_modals"] = _dismiss_optional_modals(ui)

                opened = run(binding, "pw", ["open", str(canary.parent)], timeout=30)
                observations["project_open"] = {
                    key: value for key, value in opened.items() if key not in {"stdout", "stderr"}
                }
                streams = {"project-open-" + name: opened[name][: 512 << 10] for name in ("stdout", "stderr")}
                if opened["exit_code"] or opened["timed_out"] or opened["output_limit"]:
                    raise CaseFailed("installed CLI refused the owned trash fixture project")

                try:
                    _click_visible_node(
                        ui,
                        exact_name="Create project",
                        roles={int(ui.api.ROLE_PUSH_BUTTON)},
                        timeout=2.0,
                    )
                    observations["project_confirm_clicked"] = True
                except CaseUnavailable:
                    observations["project_confirm_clicked"] = False

                try:
                    _click_visible_node(
                        ui,
                        exact_name="Files",
                        roles={int(ui.api.ROLE_PUSH_BUTTON)},
                        timeout=5.0,
                    )
                    observations["files_view_clicked"] = True
                except CaseUnavailable:
                    observations["files_view_clicked"] = False

                observations["gui_trash"] = _trigger_move_to_trash_via_gui(
                    ui,
                    target_name=canary.name,
                    env=env,
                    xdotool_bin=xdotool_bin,
                )

            deadline = time.monotonic() + 10.0
            while time.monotonic() < deadline:
                if not canary.exists():
                    trashed_entry = _find_trashed_entry(trash_root, canary, CANARY_CONTENT)
                    if trashed_entry is not None:
                        break
                time.sleep(0.1)

            observations["canary_removed_from_project"] = not canary.exists()
            if canary.exists():
                observations["sub_assertions"]["same_volume_trash"] = "failed"
                raise CaseFailed("installed app did not remove file after Move to trash confirmation")

            if trashed_entry is None:
                trashed_entry = _find_trashed_entry(trash_root, canary, CANARY_CONTENT)
            if trashed_entry is None:
                observations["sub_assertions"]["same_volume_trash"] = "failed"
                raise CaseFailed(
                    "installed app unlinked file or omitted valid XDG Trash .trashinfo instead of moving to Trash"
                )

            observations["trashed_entry"] = trashed_entry
            observations["sub_assertions"]["same_volume_trash"] = "passed"

            try:
                with _CrossVolumeMount(trash_root) as mount_top:
                    cv_proj = mount_top / "project"
                    cv_proj.mkdir(mode=0o700, exist_ok=True)
                    cv_canary = cv_proj / "qualification-crossvol-canary.txt"
                    cv_bytes = b"Painted Wolf Code cross-volume trash qualification canary.\n"
                    cv_canary.write_bytes(cv_bytes)
                    observations["cross_volume_mount"] = str(mount_top)
                    observations["cross_volume_canary"] = str(cv_canary)
                    cv_open = run(binding, "pw", ["open", str(cv_proj)], timeout=30)
                    if cv_open["exit_code"] or cv_open["timed_out"] or cv_open["output_limit"]:
                        raise CaseFailed("installed CLI refused the cross-volume trash fixture project")
                    with DesktopUI(app) as cv_ui:
                        try:
                            _click_visible_node(
                                cv_ui,
                                exact_name="Create project",
                                roles={int(cv_ui.api.ROLE_PUSH_BUTTON)},
                                timeout=2.0,
                            )
                        except CaseUnavailable:
                            pass
                        try:
                            _click_visible_node(
                                cv_ui,
                                exact_name="Files",
                                roles={int(cv_ui.api.ROLE_PUSH_BUTTON)},
                                timeout=5.0,
                            )
                        except CaseUnavailable:
                            pass
                        observations["cross_volume_gui_trash"] = _trigger_move_to_trash_via_gui(
                            cv_ui,
                            target_name=cv_canary.name,
                            env=env,
                            xdotool_bin=xdotool_bin,
                        )
                    cv_entry = None
                    cv_deadline = time.monotonic() + 10.0
                    while time.monotonic() < cv_deadline:
                        if not cv_canary.exists():
                            cv_entry = _find_cross_volume_trashed_entry(mount_top, cv_canary, cv_bytes)
                            if cv_entry is not None:
                                break
                        time.sleep(0.1)
                    if cv_canary.exists():
                        observations["sub_assertions"]["cross_volume_trash"] = "failed"
                        raise CaseFailed("installed app did not remove cross-volume file after Move to trash")
                    if cv_entry is None:
                        cv_entry = _find_cross_volume_trashed_entry(mount_top, cv_canary, cv_bytes)
                    if cv_entry is None:
                        observations["sub_assertions"]["cross_volume_trash"] = "failed"
                        raise CaseFailed("cross-volume Move to trash did not place entry in volume-local Trash")
                    if _find_trashed_entry(trash_root, cv_canary, cv_bytes) is not None:
                        observations["sub_assertions"]["cross_volume_trash"] = "failed"
                        raise CaseFailed("cross-volume Move to trash copied entry into home Trash across mounts")
                    observations["cross_volume_trashed_entry"] = cv_entry
                    observations["sub_assertions"]["cross_volume_trash"] = "passed"
            except CaseUnavailable as cv_err:
                observations["sub_assertions"]["cross_volume_trash"] = f"unverified: {cv_err}"
                observations["reason"] = str(cv_err)

            post_health = app.request("GET", "/health")
            observations["engine_health_after"] = post_health["status"]
            if post_health["status"] != 200:
                raise CaseFailed(f"installed app engine unhealthy after Move to trash: {post_health['status']}")

        if observations["sub_assertions"]["cross_volume_trash"] == "passed":
            status = "passed"
        else:
            observations.setdefault("reason", "cross-volume-mount-fixture-unavailable")
            status = "unverified"
    except CaseUnavailable as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations
        if trashed_entry is not None:
            for key in ("trash_file", "trash_info"):
                try:
                    Path(trashed_entry[key]).unlink(missing_ok=True)
                except OSError:
                    pass

    if status != "failed" and (
        not app.observations.get("capture_complete") or app.observations.get("output_limit")
    ):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(
        binding,
        "files",
        "same-and-cross-volume-trash",
        root,
        status,
        observations,
        {**app.streams(), **streams},
    )
