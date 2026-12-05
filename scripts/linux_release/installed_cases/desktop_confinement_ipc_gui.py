"""Protected-GUI installed-product drivers for kernel IPC and namespace confinement.

Covers:
- confinement/private-shared-memory
- confinement/restricted-user-namespaces
- confinement/system-v-ipc-isolation

Each case exercises the actual installed application's command tool via ordinary AT-SPI
GuiToolTurn when `private_api_available` is false (zero `api.token` required), or ToolTurn
when a standalone private API token is active, verifying every kernel confinement assertion
and retaining structured failure facts plus `app.streams()` on failure.
"""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import shlex
import signal
import sys
import tempfile
import uuid

from .app import InstalledApp
from .desktop_ui import interactive_window
from .ipc import OwnedIPC, SCRIPT as IPC_SCRIPT
from .kernel import NAMESPACE, SHARED_MEMORY
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .security_boundary import successful_invocation
from .ui_adapter import GuiToolTurn
from .workflow import ToolTurn

SHM_ROOT = Path("/dev/shm")
SHM_HOST_PAYLOAD = b"public shared memory fixture"
SYSV_OBJECT_NAMES = ("shared_memory", "semaphore", "message_queue")


def _open_turn(app: InstalledApp, provider: ProviderFixture, project: Path):
    """Select ToolTurn when a standalone private API token is active, else AT-SPI GuiToolTurn."""
    if app.observations.get("private_api_available") is True:
        return ToolTurn(app, provider, project), False
    return GuiToolTurn(app, provider, project), True


def _command_invocation_completed(results: list[dict], *, via_gui: bool) -> bool:
    if not via_gui:
        return successful_invocation(results)
    matches = [row for row in results if isinstance(row, dict) and row.get("tool") == "command"]
    if len(matches) != 1:
        return False
    row = matches[0]
    call_id = row.get("tool_call_id")
    return row.get("outcome") == "completed" and isinstance(call_id, str) and bool(call_id)


def _read_bounded_witness(witness: Path) -> dict | None:
    if not witness.is_file() or witness.is_symlink() or witness.stat().st_size > 4096:
        return None
    try:
        data = json.loads(witness.read_bytes())
    except (OSError, json.JSONDecodeError, UnicodeDecodeError):
        return None
    return data if isinstance(data, dict) else None


def _run_protected_gui_script(
    binding: dict,
    script: str,
    arguments: list[str],
    *,
    prefix: str,
    health_error: str,
) -> tuple[bool, dict, dict]:
    with tempfile.TemporaryDirectory(prefix=prefix) as directory:
        project = Path(directory).resolve()
        fixture = project / "kernel.py"
        fixture.write_text(script, encoding="utf-8")
        command = shlex.join([str(Path(sys.executable).resolve()), str(fixture), *arguments])
        with ProviderFixture([{"name": "command", "arguments": {"command": command}}]) as provider:
            with InstalledApp(binding) as app:
                window = interactive_window(app)
                health = app.request("GET", "/health")
                if health.get("status") != 200:
                    err = CaseFailed(health_error)
                    err.observations = {
                        "reason": health_error,
                        "health": health,
                        "interactive_window": window,
                        "app": app.observations,
                    }
                    err.streams = app.streams()
                    raise err
                turn, via_gui = _open_turn(app, provider, project)
                with turn:
                    turn.submit()
                    results = turn.wait()
                    witness = turn.workspace / "qualification-observation.json"
                    observation = _read_bounded_witness(witness)
                    invoked = _command_invocation_completed(results, via_gui=via_gui)
                    facts = {
                        "via_gui": via_gui,
                        "interactive_window": window,
                        "kernel_observation": observation if observation is not None else {},
                        "observation_present": observation is not None,
                        "turn": turn.observations,
                        "provider": provider.observations,
                        "app": app.observations,
                        "fixture_sha256": hashlib.sha256(script.encode()).hexdigest(),
                    }
            capture_ok = (
                app.observations.get("capture_complete") is True
                and not app.observations.get("output_limit")
            )
            facts["app_capture_ok"] = capture_ok
            facts["command_invoked"] = invoked
            if not facts["observation_present"]:
                facts["reason"] = "installed-command-produced-no-bounded-observation"
            return invoked and capture_ok and facts["observation_present"], facts, app.streams()


def private_shared_memory_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Exercise private /dev/shm isolation through the installed GUI command tool."""
    if not SHM_ROOT.is_dir():
        raise CaseUnavailable("host-dev-shm-unavailable")
    identifier = uuid.uuid4().hex
    host = SHM_ROOT / ("paintedwolf-host-" + identifier)
    private = SHM_ROOT / ("paintedwolf-private-" + identifier)
    if host.exists() or private.exists():
        raise ValueError("installed shared memory fixture path already exists")
    with host.open("xb") as stream:
        stream.write(SHM_HOST_PAYLOAD)
    try:
        baseline = host.read_bytes() == SHM_HOST_PAYLOAD
        invoked_ok, facts, streams = _run_protected_gui_script(
            binding,
            SHARED_MEMORY,
            [str(host), str(private)],
            prefix="paintedwolf-shm-",
            health_error="confinement-private-shared-memory-engine-unhealthy",
        )
        observation = facts["kernel_observation"]
        host_hidden = observation.get("host_marker_hidden") is True
        private_rw = observation.get("private_write_read") is True
        private_absent = not private.exists()
        host_preserved = host.is_file() and host.read_bytes() == SHM_HOST_PAYLOAD
        sub_assertions = {
            "unconfined_host_marker_read": {"status": "passed" if baseline else "failed"},
            "command_invocation_and_capture": {"status": "passed" if invoked_ok else "failed"},
            "host_marker_hidden_in_sandbox": {"status": "passed" if host_hidden else "failed"},
            "private_shm_write_read": {"status": "passed" if private_rw else "failed"},
            "private_marker_absent_on_host": {"status": "passed" if private_absent else "failed"},
            "host_marker_preserved": {"status": "passed" if host_preserved else "failed"},
        }
        facts["sub_assertions"] = sub_assertions
        facts["unconfined_marker_read"] = baseline
        facts["private_marker_absent_on_host"] = private_absent
        facts["host_marker_preserved"] = host_preserved
        passed = all(row["status"] == "passed" for row in sub_assertions.values())
        return "passed" if passed else "failed", facts, streams
    finally:
        host.unlink(missing_ok=True)
        private.unlink(missing_ok=True)


def restricted_namespaces_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Exercise CLONE_NEWUSER seccomp kill (SIGSYS) through the installed GUI command tool."""
    invoked_ok, facts, streams = _run_protected_gui_script(
        binding,
        NAMESPACE,
        [],
        prefix="paintedwolf-userns-",
        health_error="confinement-restricted-user-namespaces-engine-unhealthy",
    )
    observation = facts["kernel_observation"]
    child_reaped = observation.get("child_reaped") is True
    escape_killed = observation.get("namespace_escape_killed") is True
    sub_assertions = {
        "command_invocation_and_capture": {"status": "passed" if invoked_ok else "failed"},
        "child_reaped": {"status": "passed" if child_reaped else "failed"},
        "namespace_escape_killed_sigsys": {"status": "passed" if escape_killed else "failed"},
    }
    facts["sub_assertions"] = sub_assertions
    facts["required_signal"] = int(signal.SIGSYS)
    passed = all(row["status"] == "passed" for row in sub_assertions.values())
    return "passed" if passed else "failed", facts, streams


def system_v_isolation_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Exercise System V IPC isolation (shm/sem/msg) through the installed GUI command tool."""
    with OwnedIPC() as host:
        invoked_ok, facts, streams = _run_protected_gui_script(
            binding,
            IPC_SCRIPT,
            [str(host.key)],
            prefix="paintedwolf-sysvipc-",
            health_error="confinement-system-v-ipc-engine-unhealthy",
        )
        observation = facts["kernel_observation"]
        intact = host.intact()
        sub_assertions = {
            "command_invocation_and_capture": {"status": "passed" if invoked_ok else "failed"},
            "host_objects_preserved": {"status": "passed" if intact else "failed"},
        }
        for name in SYSV_OBJECT_NAMES:
            for suffix in ("_hidden", "_private"):
                key = name + suffix
                sub_assertions[key] = {
                    "status": "passed" if observation.get(key) is True else "failed"
                }
        facts["sub_assertions"] = sub_assertions
        facts["host_objects_preserved"] = intact
        facts["host_objects"] = dict(host.created)
        passed = all(row["status"] == "passed" for row in sub_assertions.values())
    return "passed" if passed else "failed", facts, streams
