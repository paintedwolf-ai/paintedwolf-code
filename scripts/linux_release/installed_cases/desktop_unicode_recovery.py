"""Installed Linux desktop drivers for external-files/unicode-and-uri-paths and recovery/credential-preservation."""
from __future__ import annotations

from pathlib import Path
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window
from .process import run as run_installed_binary
from .profile_observer import project_for_owned_root
from .records import CaseFailed, CaseUnavailable, retain

CASES = frozenset({
    ("external-files", "unicode-and-uri-paths"),
    ("recovery", "credential-preservation"),
})

# Exercise non-ASCII Unicode, whitespace, and literal percent-encoded-looking segments without double-decoding.
UNICODE_FIXTURE_DIRNAME = "proj_café 日本語 100%20final"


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


def _poll_project_for_root(app: InstalledApp, project_dir: Path, *, timeout: float = 15.0) -> dict | None:
    deadline = time.monotonic() + timeout
    while True:
        record = project_for_owned_root(app, project_dir)
        if record is not None:
            return record
        if time.monotonic() >= deadline:
            return None
        time.sleep(0.25)


def _assert_capture_complete(app: InstalledApp, reason: str) -> None:
    if app.observations.get("capture_complete") is not True or app.observations.get("output_limit"):
        failure = CaseFailed(reason)
        failure.observations = {"desktop": app.observations}
        raise failure


def _run_unicode_and_uri_paths(binding: dict) -> tuple[dict, dict[str, bytes]]:
    with tempfile.TemporaryDirectory(prefix="pw-unicode-uri-") as tmpdir:
        project_dir = (Path(tmpdir) / UNICODE_FIXTURE_DIRNAME).resolve()
        project_dir.mkdir(parents=True, exist_ok=True)
        marker = project_dir / "README_café.txt"
        marker.write_text("unicode-uri-fixture\n", encoding="utf-8")

        # Launch 1: open the Unicode + %20 project via the installed `pw open` command.
        app1 = InstalledApp(binding)
        try:
            with app1:
                witness1 = interactive_window(app1)
                health1 = app1.request("GET", "/health")
                if health1.get("status") != 200:
                    raise CaseFailed("unicode-path-launch1-engine-unhealthy")
                open_result = run_installed_binary(binding, "pw", ["open", str(project_dir)], timeout=30)
                if open_result.get("exit_code") != 0:
                    failure = CaseFailed("installed-pw-open-unicode-path-failed")
                    failure.observations = {"pw_open": open_result, "project_dir": str(project_dir)}
                    raise failure
                confirmed = _confirm_open_project_if_prompted(app1)
                project_1 = _poll_project_for_root(app1, project_dir)
                if not isinstance(project_1, dict) or not project_1.get("project_id") or not project_1.get("root_id"):
                    failure = CaseFailed("unicode-path-not-persisted-in-store")
                    failure.observations = {"project_dir": str(project_dir), "confirmed_prompt": confirmed}
                    raise failure
        finally:
            app1.stop()
        _assert_capture_complete(app1, "unicode-path-launch1-capture-incomplete")

        # Launch 2: restart in the same profile and verify the exact canonical Unicode path survives.
        app2 = InstalledApp(binding)
        try:
            with app2:
                witness2 = interactive_window(app2)
                health2 = app2.request("GET", "/health")
                if health2.get("status") != 200:
                    raise CaseFailed("unicode-path-launch2-engine-unhealthy")
                project_2 = _poll_project_for_root(app2, project_dir)
                if project_2 != project_1:
                    failure = CaseFailed("unicode-path-did-not-survive-restart")
                    failure.observations = {
                        "project_dir": str(project_dir),
                        "project_before_restart": project_1,
                        "project_after_restart": project_2,
                    }
                    raise failure
                streams = app2.streams()
        finally:
            app2.stop()
        _assert_capture_complete(app2, "unicode-path-launch2-capture-incomplete")

    observations = {
        "project_dir": str(project_dir),
        "dirname": UNICODE_FIXTURE_DIRNAME,
        "confirmed_prompt": confirmed,
        "project_before_restart": project_1,
        "project_after_restart": project_2,
        "project_id_before_restart": project_1["project_id"],
        "project_id_after_restart": project_2["project_id"],
        "launch1_window": witness1,
        "launch2_window": witness2,
        "desktop": app2.observations,
    }
    return observations, streams


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) not in CASES:
        return retain(
            binding, capability, case, root, "unverified",
            {"reason": "native-desktop-interaction-driver-required"},
        )
    observations: dict = {}
    streams: dict[str, bytes] | None = None
    try:
        if (capability, case) == ("external-files", "unicode-and-uri-paths"):
            observations, streams = _run_unicode_and_uri_paths(binding)
        else:
            from .recovery_credential import run
            observations, streams = run(binding)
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
    except (CaseFailed, OSError, ValueError, TypeError) as error:
        extra = getattr(error, "observations", {}) or {}
        observations = {
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": extra,
        }
        streams = getattr(error, "streams", None)
        status = "failed"
    return retain(binding, capability, case, root, status, observations, streams)
