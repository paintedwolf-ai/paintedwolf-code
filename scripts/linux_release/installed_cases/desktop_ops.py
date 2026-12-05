"""Fail-closed installed desktop operational drivers with real installed-product outcomes."""
from __future__ import annotations

from pathlib import Path
import json
import subprocess

from ..campaign.environment import graphical_session
from ..campaign.runtime import file_identity
from .app import InstalledApp, process_identity, session_environment
from .desktop_ui import interactive_window
from .products import require_owned_guest
from .records import CaseFailed, CaseUnavailable, retain

_LAUNCHER_REFUSAL_TIMEOUT = 15

OPS_CASES = {
    ("installation", "launcher-arguments"),
}


def _verify_app_alive(app: InstalledApp) -> dict:
    expected = app.observations.get("launch_identity")
    if isinstance(expected, dict) and type(expected.get("pid")) is int:
        try:
            actual = process_identity(expected["pid"])
        except (FileNotFoundError, ProcessLookupError):
            raise CaseFailed("installed desktop exited during native operation") from None
        if actual != expected:
            raise CaseFailed("installed desktop identity changed during native operation")
    interactive = interactive_window(app)
    health = app.request("GET", "/health")
    if health.get("status") != 200:
        raise CaseFailed("installed application engine became unhealthy during native operation")
    return {"interactive": interactive, "engine_health": health["status"]}


def _verified_launcher_path(binding: dict) -> Path:
    launcher_spec = binding.get("launcher")
    if not isinstance(launcher_spec, dict) or not isinstance(launcher_spec.get("path"), str):
        raise CaseUnavailable("installed-launcher-binding-unavailable")
    expected = dict(launcher_spec)
    path = Path(expected.pop("path"))
    if not path.is_file():
        raise CaseUnavailable("installed-launcher-binary-unavailable")
    current = file_identity(path)
    current.pop("header", None)
    if current != expected:
        raise CaseFailed("installed launcher changed since final artifact binding")
    return path


def _is_expected_den_refusal_stderr(stderr: bytes) -> bool:
    """Accept either silent Den exit(1) stderr or pw-launch's guardian exit(1) telemetry record."""
    if stderr == b"":
        return True
    lines = [line.strip() for line in stderr.decode("utf-8", errors="replace").splitlines() if line.strip()]
    if not lines:
        return True
    try:
        records = [json.loads(line) for line in lines]
    except json.JSONDecodeError:
        return False
    return all(isinstance(row, dict) for row in records) and any(
        row.get("cause") == "desktop_pidfd_ready"
        and (row.get("observation") or {}).get("exit") == {"code": 1, "status": 1, "wait_status": 256}
        for row in records
    )


def _drive_launcher_arguments(binding: dict) -> tuple[dict, dict[str, bytes]]:
    """Verify the actual installed launcher forwards arguments fail-closed to Den and launches normally."""
    require_owned_guest(binding)
    launcher_path = _verified_launcher_path(binding)
    session = graphical_session()
    env = session_environment(session)

    # 1. Negative stimulus: Den main.rs rejects `--apply-update` with extra/invalid args via exit(1).
    #    pw-launch must forward args[1:] intact so the installed product exits non-zero promptly.
    invalid_args = ["--apply-update", "invalid-update-id", "invalid-installation", "unexpected-extra-arg"]
    try:
        refusal = subprocess.run(
            [str(launcher_path), *invalid_args],
            env=env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=_LAUNCHER_REFUSAL_TIMEOUT,
            check=False,
        )
    except subprocess.TimeoutExpired:
        raise CaseFailed("installed launcher hung instead of rejecting malformed --apply-update arguments") from None
    except OSError as error:
        raise CaseUnavailable("installed-launcher-execution-unavailable") from error

    if refusal.returncode == 0:
        raise CaseFailed("installed launcher accepted malformed --apply-update arguments with exit code 0")
    if refusal.returncode != 1 or refusal.stdout != b"" or not _is_expected_den_refusal_stderr(refusal.stderr):
        stderr_preview = refusal.stderr.decode("utf-8", errors="replace").strip()[:200]
        raise CaseFailed(
            f"installed launcher failed with unexpected exit/output instead of Den's malformed-argument refusal "
            f"(rc={refusal.returncode}, stderr={stderr_preview!r})"
        )

    # 2. Normal launch stimulus: empty arguments launch the interactive installed desktop cleanly.
    app = InstalledApp(binding, arguments=[])
    try:
        with app:
            normal_state = _verify_app_alive(app)
    finally:
        app.stop()
    if not app.observations.get("capture_complete") or app.observations.get("output_limit"):
        raise CaseFailed("normal launcher startup capture was incomplete")

    return (
        {
            "driver": "installation-launcher-arguments",
            "launcher_path": str(launcher_path),
            "malformed_apply_update_exit_code": refusal.returncode,
            "malformed_apply_update_rejected": True,
            "normal_launch": normal_state,
            "desktop": app.observations,
        },
        app.streams(),
    )


def execute_ops_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) not in OPS_CASES:
        return retain(binding, capability, case, root, "unverified",
                      {"reason": "native-desktop-interaction-driver-required"})

    observations: dict = {}
    streams: dict[str, bytes] = {}
    status = "failed"
    try:
        observations, streams = _drive_launcher_arguments(binding)
        status = "passed"
    except (OSError, ValueError) as error:
        observations = {
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": getattr(error, "observations", {}),
        }
        status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
    return retain(binding, capability, case, root, status, observations, streams)
