"""Installed Linux desktop drivers for recovery/interrupted-capture-and-restore and git/thin-launch-environment."""
from __future__ import annotations

import hashlib
import os
from pathlib import Path
import platform
import signal
import sqlite3
import stat
import subprocess
import tempfile
import threading
import time

from scripts.harness.supervise import stop_stack

from .app import InstalledApp
from .crash import kill_engine
from .desktop_ui import DesktopUI, interactive_window
from .process import LIMIT, identity as child_identity, probe_path, run as run_installed_binary
from .profile_observer import project_for_owned_root
from .records import CaseFailed, CaseUnavailable, retain

CASES = frozenset({
    ("recovery", "interrupted-capture-and-restore"),
    ("git", "thin-launch-environment"),
})

# Strictly stripped thin desktop environment: no user git/python/linker/agent overrides.
THIN_ENV_PATH = "/usr/bin:/bin"
STRIPPED_ENV_KEYS = (
    "GIT_EXEC_PATH",
    "GIT_TEMPLATE_DIR",
    "GIT_CONFIG_GLOBAL",
    "GIT_CONFIG_SYSTEM",
    "GIT_DIR",
    "GIT_WORK_TREE",
    "PYTHONPATH",
    "PYTHONHOME",
    "LD_LIBRARY_PATH",
    "LD_PRELOAD",
    "SSH_AUTH_SOCK",
)


def _thin_environment() -> dict[str, str]:
    return {
        "HOME": str(Path.home()),
        "PATH": THIN_ENV_PATH,
        "LC_ALL": "C",
    }


def _confirm_open_project_if_prompted(app: InstalledApp) -> bool:
    """Click an 'Open project' confirmation button via AT-SPI if the desktop presents one."""
    with DesktopUI(app) as ui:
        for _identity, window in ui.windows():
            for node in ui.descendants(window):
                if not ui.visible(node):
                    continue
                if node.getRole() != ui.api.ROLE_PUSH_BUTTON:
                    continue
                name = (getattr(node, "name", "") or "").strip().lower()
                if name == "open project":
                    try:
                        node.queryAction().doAction(0)
                        return True
                    except Exception:
                        return False
    return False


def _assert_capture_complete(app: InstalledApp, reason: str) -> None:
    if app.observations.get("capture_complete") is not True or app.observations.get("output_limit"):
        failure = CaseFailed(reason)
        failure.observations = {"desktop": app.observations}
        raise failure


def _poll_project_for_root(app: InstalledApp, project_dir: Path, *, timeout: float = 15.0) -> dict | None:
    deadline = time.monotonic() + timeout
    while True:
        record = project_for_owned_root(app, project_dir)
        if record is not None:
            return record
        if time.monotonic() >= deadline:
            return None
        time.sleep(0.25)


def _store_db_path() -> Path:
    return Path.home() / ".config" / "paintedwolf" / "store.db"


def _check_store_db_integrity(store_path: Path) -> str:
    """Run read-only PRAGMA integrity_check on the installed app's store.db."""
    if not store_path.is_file() or store_path.is_symlink():
        raise CaseFailed("interrupted-restore-store-db-missing")
    try:
        connection = sqlite3.connect(store_path.as_uri() + "?mode=ro", uri=True, timeout=2)
    except sqlite3.Error as error:
        failure = CaseFailed("interrupted-restore-store-db-corrupt")
        failure.observations = {"sqlite_error": str(error), "store_db": str(store_path)}
        raise failure from error
    try:
        connection.execute("PRAGMA query_only = ON")
        connection.execute("PRAGMA trusted_schema = OFF")
        rows = connection.execute("PRAGMA integrity_check").fetchall()
    except sqlite3.Error as error:
        failure = CaseFailed("interrupted-restore-store-db-corrupt")
        failure.observations = {"sqlite_error": str(error), "store_db": str(store_path)}
        raise failure from error
    finally:
        connection.close()
    if rows != [("ok",)]:
        failure = CaseFailed("interrupted-restore-store-db-corrupt")
        failure.observations = {"integrity_check": [row[0] for row in rows], "store_db": str(store_path)}
        raise failure
    return "ok"


def _run_interrupted_capture_and_restore(binding: dict) -> tuple[dict, dict[str, bytes]]:
    if 'recovery' in binding.get('case_inputs', {}):
        from .interrupted_recovery import run
        return run(binding)
    with tempfile.TemporaryDirectory(prefix="pw-interrupted-restore-") as tmpdir:
        project_dir = (Path(tmpdir) / "restore-fixture").resolve()
        project_dir.mkdir(parents=True, exist_ok=True)
        (project_dir / "README.md").write_text("interrupted-restore-fixture\n", encoding="utf-8")

        # Launch 1: establish healthy installed app, persist a real owned root/project, then SIGKILL engine.
        app1 = InstalledApp(binding)
        try:
            with app1:
                witness1 = interactive_window(app1)
                health1 = app1.request("GET", "/health")
                if health1.get("status") != 200:
                    raise CaseFailed("interrupted-restore-launch1-engine-unhealthy")
                open_result = run_installed_binary(binding, "pw", ["open", str(project_dir)], timeout=30)
                if open_result.get("exit_code") != 0:
                    failure = CaseFailed("interrupted-restore-pw-open-failed")
                    failure.observations = {"pw_open": open_result, "project_dir": str(project_dir)}
                    raise failure
                confirmed = _confirm_open_project_if_prompted(app1)
                before_record = _poll_project_for_root(app1, project_dir)
                if not isinstance(before_record, dict) or not before_record.get("project_id") or not before_record.get("root_id"):
                    failure = CaseFailed("interrupted-restore-project-not-persisted")
                    failure.observations = {"project_dir": str(project_dir), "confirmed_prompt": confirmed}
                    raise failure
                engine_identity = app1.observations.get("engine_identity")
                if not isinstance(engine_identity, dict) or not isinstance(engine_identity.get("pid"), int):
                    raise CaseFailed("interrupted-restore-missing-engine-identity")
                crash_receipt = kill_engine(engine_identity)
        finally:
            app1.stop()
        _assert_capture_complete(app1, "interrupted-restore-launch1-capture-incomplete")

        # Launch 2: relaunch in the same $HOME profile and verify healthy recovery + DB integrity + durable project.
        app2 = InstalledApp(binding)
        try:
            with app2:
                witness2 = interactive_window(app2)
                health2 = app2.request("GET", "/health")
                if health2.get("status") != 200:
                    raise CaseFailed("interrupted-restore-relaunch-engine-unhealthy")
                integrity = _check_store_db_integrity(_store_db_path())
                after_record = _poll_project_for_root(app2, project_dir)
                if after_record != before_record:
                    failure = CaseFailed("interrupted-restore-project-not-preserved")
                    failure.observations = {
                        "project_dir": str(project_dir),
                        "before_sigkill": before_record,
                        "after_relaunch": after_record,
                    }
                    raise failure
                streams = app2.streams()
        finally:
            app2.stop()
        _assert_capture_complete(app2, "interrupted-restore-launch2-capture-incomplete")

    observations = {
        "project_dir": str(project_dir),
        "confirmed_prompt": confirmed,
        "before_sigkill": before_record,
        "after_relaunch": after_record,
        "sigkill_receipt": crash_receipt,
        "store_db_integrity_check": integrity,
        "launch1_window": witness1,
        "launch2_window": witness2,
        "sub_assertions": {
            "sigkill_crash_and_relaunch": {"status": "passed"},
            "store_db_integrity_check": {"status": "passed", "result": integrity},
            "durable_project_root_preservation": {"status": "passed"},
            "mid_checkpoint_capture_interrupt": {
                "status": "unverified",
                "reason": "recovery-point-checkpoint-trigger-api-not-wired",
            },
        },
        "desktop": app2.observations,
    }
    unavailable = CaseUnavailable("recovery-point-checkpoint-trigger-api-not-wired")
    unavailable.observations = observations
    unavailable.streams = streams
    raise unavailable


def _run_thin_installed_binary(
    binding: dict,
    role: str,
    arguments: list[str],
    *,
    cwd: Path | None = None,
    timeout: int = 60,
) -> dict:
    """Execute one sealed installed binary under a strictly stripped PATH=/usr/bin:/bin environment."""
    if platform.system() != "Linux":
        raise ValueError("installed native thin-environment probes require Linux")
    path = probe_path(binding, role)
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    process = None
    try:
        info = os.fstat(descriptor)
        expected = binding["images"][str(path)]
        digest = hashlib.sha256()
        while block := os.read(descriptor, 1 << 20):
            digest.update(block)
        if (digest.hexdigest(), info.st_size, stat.S_IMODE(info.st_mode), info.st_dev, info.st_ino) != (
            expected["sha256"],
            expected["bytes"],
            expected["mode"],
            expected["device"],
            expected["inode"],
        ):
            raise ValueError("native thin-environment image changed before descriptor execution")
        environment = _thin_environment()
        process = subprocess.Popen(
            [str(path), *arguments],
            executable=f"/proc/self/fd/{descriptor}",
            pass_fds=(descriptor,),
            cwd=str(cwd) if cwd is not None else None,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=environment,
            start_new_session=True,
        )
        launch_identity = child_identity(process.pid)
        overflow = threading.Event()
        streams = {"stdout": bytearray(), "stderr": bytearray()}

        def kill_owned_group():
            if process.poll() is None:
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass

        def capture(name, stream):
            with stream:
                while block := stream.read(64 << 10):
                    if len(streams[name]) + len(block) > LIMIT:
                        overflow.set()
                        kill_owned_group()
                        return
                    streams[name].extend(block)

        readers = [
            threading.Thread(target=capture, args=(name, getattr(process, name)), daemon=True)
            for name in streams
        ]
        for reader in readers:
            reader.start()
        timed_out = False
        try:
            process.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            timed_out = True
            kill_owned_group()
            process.wait()
        for reader in readers:
            reader.join(timeout=2)
        if any(reader.is_alive() for reader in readers):
            stop_stack(process)
            for reader in readers:
                reader.join(timeout=2)
            raise ValueError("thin-environment probe left a descendant holding its evidence channels")
        probe_path(binding, role)
        return {
            "launch_identity": launch_identity,
            "exit_code": process.returncode,
            "timed_out": timed_out,
            "output_limit": overflow.is_set(),
            "env_keys": sorted(environment.keys()),
            "path_env": environment["PATH"],
            "stdout": bytes(streams["stdout"]),
            "stderr": bytes(streams["stderr"]),
        }
    finally:
        os.close(descriptor)
        if process is not None:
            stop_stack(process)


def _assert_thin_probe_ok(result: dict, failure_reason: str, *, probe_name: str) -> str:
    if result.get("exit_code") != 0 or result.get("timed_out") or result.get("output_limit"):
        failure = CaseFailed(failure_reason)
        failure.observations = {
            "probe": probe_name,
            "exit_code": result.get("exit_code"),
            "timed_out": result.get("timed_out"),
            "output_limit": result.get("output_limit"),
            "stderr": (result.get("stderr") or b"").decode("utf-8", errors="replace")[:1024],
        }
        raise failure
    return (result.get("stdout") or b"").decode("utf-8", errors="replace").strip()


def _run_thin_launch_environment(binding: dict) -> tuple[dict, dict[str, bytes]]:
    install_root = Path(binding["install_root"]).resolve()

    with tempfile.TemporaryDirectory(prefix="pw-thin-env-git-") as tmpdir:
        repo_dir = (Path(tmpdir) / "thin-repo").resolve()
        repo_dir.mkdir(parents=True, exist_ok=True)

        # 1. Exercise sealed bundled git under strictly stripped PATH=/usr/bin:/bin (NOT host PATH git).
        git_ver = _run_thin_installed_binary(binding, "git-observer", ["--version"])
        git_version_text = _assert_thin_probe_ok(git_ver, "bundled-git-thin-env-failed", probe_name="git-version")
        if "git version" not in git_version_text.lower():
            raise CaseFailed("bundled-git-version-unexpected")

        exec_res = _run_thin_installed_binary(binding, "git-observer", ["--exec-path"])
        exec_path_text = _assert_thin_probe_ok(exec_res, "bundled-git-exec-path-failed", probe_name="git-exec-path")
        try:
            resolved_exec = Path(exec_path_text).resolve()
            is_inside_install_root = resolved_exec.is_relative_to(install_root)
        except OSError:
            is_inside_install_root = False
        if not is_inside_install_root:
            failure = CaseFailed("bundled-git-exec-path-outside-install-root")
            failure.observations = {"exec_path": exec_path_text, "install_root": str(install_root)}
            raise failure

        # 2. Prove bundled git operates cleanly on a real repository under the thin environment.
        _assert_thin_probe_ok(
            _run_thin_installed_binary(binding, "git-observer", ["init"], cwd=repo_dir),
            "bundled-git-init-thin-env-failed",
            probe_name="git-init",
        )
        _assert_thin_probe_ok(
            _run_thin_installed_binary(
                binding,
                "git-observer",
                ["-c", "user.name=PW Release", "-c", "user.email=release@paintedwolf.invalid", "commit", "--allow-empty", "-m", "thin-env-commit"],
                cwd=repo_dir,
            ),
            "bundled-git-commit-thin-env-failed",
            probe_name="git-commit",
        )
        head_sha = _assert_thin_probe_ok(
            _run_thin_installed_binary(binding, "git-observer", ["rev-parse", "--verify", "HEAD"], cwd=repo_dir),
            "bundled-git-rev-parse-thin-env-failed",
            probe_name="git-rev-parse",
        )
        if len(head_sha) != 40:
            raise CaseFailed("bundled-git-head-sha-invalid")

        # 3. Exercise sealed bundled git-lfs under the same stripped thin environment.
        lfs_res = _run_thin_installed_binary(binding, "git-lfs-observer", ["version"])
        lfs_version_text = _assert_thin_probe_ok(lfs_res, "bundled-git-lfs-thin-env-failed", probe_name="git-lfs-version")
        if "git-lfs/" not in lfs_version_text.lower():
            raise CaseFailed("bundled-git-lfs-version-unexpected")

        # 4. Launch real installed desktop app and open the git repo via installed `pw` under the thin environment.
        app = InstalledApp(binding)
        try:
            with app:
                witness = interactive_window(app)
                health = app.request("GET", "/health")
                if health.get("status") != 200:
                    raise CaseFailed("thin-launch-engine-unhealthy")
                open_res = _run_thin_installed_binary(binding, "pw", ["open", str(repo_dir)], timeout=30)
                _assert_thin_probe_ok(open_res, "installed-pw-thin-env-launch-failed", probe_name="pw-open")
                confirmed = _confirm_open_project_if_prompted(app)
                project_record = _poll_project_for_root(app, repo_dir)
                if not isinstance(project_record, dict) or not project_record.get("project_id"):
                    failure = CaseFailed("thin-launch-git-repo-not-persisted")
                    failure.observations = {"repo_dir": str(repo_dir), "confirmed_prompt": confirmed}
                    raise failure
                streams = app.streams()
        finally:
            app.stop()
        _assert_capture_complete(app, "thin-launch-capture-incomplete")

    observations = {
        "thin_env_path": THIN_ENV_PATH,
        "stripped_env_keys": list(STRIPPED_ENV_KEYS),
        "install_root": str(install_root),
        "bundled_git_version": git_version_text,
        "bundled_git_exec_path": exec_path_text,
        "bundled_git_head_sha": head_sha,
        "bundled_git_lfs_version": lfs_version_text,
        "repo_dir": str(repo_dir),
        "confirmed_prompt": confirmed,
        "project_record": project_record,
        "interactive_window": witness,
        "desktop": app.observations,
    }
    return observations, streams


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) not in CASES:
        return retain(
            binding,
            capability,
            case,
            root,
            "unverified",
            {"reason": "native-desktop-interaction-driver-required"},
        )
    observations: dict = {}
    streams: dict[str, bytes] | None = None
    try:
        if (capability, case) == ("recovery", "interrupted-capture-and-restore"):
            observations, streams = _run_interrupted_capture_and_restore(binding)
        else:
            observations, streams = _run_thin_launch_environment(binding)
        status = "passed"
    except CaseUnavailable as error:
        extra = getattr(error, "observations", {}) or {}
        observations = {
            **extra,
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": extra,
        }
        streams = getattr(error, "streams", None)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        extra = getattr(error, "observations", {}) or {}
        observations = {
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": extra,
        }
        streams = getattr(error, "streams", None)
        status = "failed"
    return retain(binding, capability, case, root, status, observations, streams)
