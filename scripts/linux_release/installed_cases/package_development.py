"""Exercise development capability cases on native (deb/rpm/pacman) installed packages."""
from __future__ import annotations

import errno
import json
import os
from pathlib import Path
import shlex
import shutil
import stat
import sys
import tempfile
import time
import uuid

from .app import InstalledApp
from .approval import approve_host_execution
from .lifecycle import handle, mirror
from .nix_cancellation import scenario as nix_cancellation_scenario
from .nix_fixture import load as load_nix_fixture
from .nix_remote import scenario as nix_remote_scenario
from .nix_workflows import SCRIPT as NIX_SCRIPT, SOCKET as NIX_SOCKET, daemon_facts, source_target, witness
from .products import require_owned_guest
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable, retain
from .workflow import ToolTurn, accepted, wait_settled

CASES = frozenset({
    "nix-store-and-dev-shell",
    "daemon-authority-and-attribution",
    "remote-builder-authority",
    "cancellation-and-no-silent-escalation",
})

NIX_CLIENT_CANDIDATES = (
    Path("/nix/var/nix/profiles/default/bin/nix"),
    Path("/run/current-system/sw/bin/nix"),
    Path("/usr/bin/nix"),
)

CONFINEMENT_PROBE_SCRIPT = """import json, os, pathlib, sys
nonce = sys.argv[1]
row = {"nonce": nonce, "uid": os.getuid(), "pid_namespace": os.stat("/proc/self/ns/pid").st_ino}
tmp = pathlib.Path("dev-probe-" + nonce + ".tmp")
tmp.write_text(json.dumps(row))
tmp.replace("dev-probe.json")
"""

CANCEL_PROBE_SCRIPT = """import pathlib, sys, time
started, completed = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])
started.write_text("started\\n")
time.sleep(90)
completed.write_text("completed\\n")
"""


def native_nix_client(socket_path: Path = Path(NIX_SOCKET)) -> Path:
    """Resolve a physical non-writable Nix client and verify the root-owned Nix daemon socket."""
    candidate = next((path for path in NIX_CLIENT_CANDIDATES if path.exists()), None)
    if candidate is None:
        discovered = shutil.which("nix")
        candidate = Path(discovered) if discovered else None
    if candidate is None:
        raise CaseUnavailable("host Nix client is not installed on this native package guest")
    physical = candidate.resolve(strict=True)
    info = physical.stat()
    if not stat.S_ISREG(info.st_mode) or not (info.st_mode & 0o111) or info.st_mode & 0o022:
        raise CaseFailed("host Nix client is not a non-writable physical executable")
    try:
        sock = socket_path.stat()
    except FileNotFoundError as error:
        raise CaseUnavailable("root-owned standard Nix daemon socket is unavailable") from error
    if not stat.S_ISSOCK(sock.st_mode) or sock.st_uid != 0:
        raise CaseUnavailable("root-owned standard Nix daemon socket is unavailable")
    return physical


def _host_pid_namespace() -> int:
    return Path("/proc/self/ns/pid").stat().st_ino


def _exercise_nix_daemon_or_dev_shell(binding: dict, mode: str) -> tuple[str, dict, dict]:
    program = native_nix_client()
    target = source_target(binding) if mode == "develop" else ""
    namespace = _host_pid_namespace()
    observations = {
        "installation": binding["artifact"]["installation"],
        "client": str(program),
        "mode": mode,
        "source_target": target,
        "host_pid_namespace": namespace,
        "phases": [],
    }
    with tempfile.TemporaryDirectory(prefix="paintedwolf-pkg-dev-nix-") as directory:
        project = Path(directory)
        script = project / "nix-workflow.py"
        script.write_text(NIX_SCRIPT, encoding="utf-8")
        with InstalledApp(binding) as app:
            if app.observations.get("private_api_available") is False:
                raise CaseUnavailable("installed-development-case-requires-private-api-or-atspi-turn-adapter")
            for approved in (False, True):
                nonce = uuid.uuid4().hex
                arguments = {
                    "command": shlex.join([
                        str(Path(sys.executable).resolve()),
                        str(script),
                        str(program),
                        NIX_SOCKET,
                        nonce,
                        mode,
                        target,
                        "",
                    ]),
                }
                if approved:
                    arguments["capability_request"] = {"host_execution": True}
                with ProviderFixture([{"name": "command", "arguments": arguments}]) as provider:
                    with ToolTurn(app, provider, project) as turn:
                        turn.submit()
                        if approved:
                            approve_host_execution(turn, arguments)
                        results = turn.wait(timeout=240)
                        rows = [row for row in results if row.get("tool") == "command"]
                        if (len(rows) != 1 or rows[0].get("outcome") != "completed"
                                or rows[0].get("invocation", {}).get("invoked") is not True):
                            raise CaseUnavailable("installed development Nix command did not complete its invocation")
                        observed = witness(turn, nonce)
                        wait_settled(app, turn.session_id)
                        observations["phases"].append({
                            "approved": approved,
                            "native": observed,
                            "turn": turn.observations,
                            "provider": provider.observations,
                        })
            first, second = [row["native"] for row in observations["phases"]]
            if mode == "daemon":
                passed = daemon_facts(first, second, namespace)
            else:
                passed = (
                    first["socket_errno"] in {errno.EPERM, errno.EACCES}
                    and first["exit_code"] != 0
                    and first["pid_namespace"] != namespace
                    and second["socket_errno"] == 0
                    and second["exit_code"] == 0
                    and second["pid_namespace"] == namespace
                    and second["stdout"] == "paintedwolf-nix-dev-shell"
                )
            observations["app"] = app.observations
            return ("passed" if passed else "failed"), observations, app.streams()


def _exercise_remote_builder(binding: dict) -> tuple[str, dict, dict]:
    try:
        load_nix_fixture(binding)
    except (FileNotFoundError, ValueError) as error:
        raise CaseUnavailable("independent SSH Nix builder fixture is not provisioned: " + str(error)) from error
    return nix_remote_scenario(binding)


def _exercise_cancellation_and_no_silent_escalation(binding: dict) -> tuple[str, dict, dict]:
    # Prefer the full Nix daemon cancellation scenario when the Nix cancellation fixture is provisioned.
    try:
        load_nix_fixture(binding)
    except (FileNotFoundError, ValueError, CaseUnavailable):
        pass
    else:
        return nix_cancellation_scenario(binding)

    host_namespace = _host_pid_namespace()
    observations: dict = {
        "installation": binding["artifact"]["installation"],
        "mode": "native-confined-cancellation",
        "host_pid_namespace": host_namespace,
    }
    with tempfile.TemporaryDirectory(prefix="paintedwolf-pkg-dev-cancel-") as directory:
        project = Path(directory)
        probe_script = project / "dev-probe.py"
        probe_script.write_text(CONFINEMENT_PROBE_SCRIPT, encoding="utf-8")
        cancel_script = project / "dev-cancel.py"
        cancel_script.write_text(CANCEL_PROBE_SCRIPT, encoding="utf-8")
        nonce = uuid.uuid4().hex

        with InstalledApp(binding) as app:
            if app.observations.get("private_api_available") is False:
                raise CaseUnavailable("installed-development-case-requires-private-api-or-atspi-turn-adapter")
            # Phase 1: Ordinary command must remain confined (separate PID namespace, no silent host escalation).
            probe_args = {"command": shlex.join([str(Path(sys.executable).resolve()), str(probe_script), nonce])}
            with ProviderFixture([{"name": "command", "arguments": probe_args}]) as provider:
                with ToolTurn(app, provider, project) as turn:
                    turn.submit()
                    results = turn.wait(timeout=120)
                    rows = [row for row in results if row.get("tool") == "command"]
                    if (len(rows) != 1 or rows[0].get("outcome") != "completed"
                            or rows[0].get("invocation", {}).get("invoked") is not True):
                        raise CaseUnavailable("confined development probe did not complete")
                    probe_path = project / "dev-probe.json"
                    if not probe_path.is_file() or probe_path.is_symlink():
                        raise CaseFailed("confined development probe produced no observation file")
                    probe = json.loads(probe_path.read_text(encoding="utf-8"))
                    wait_settled(app, turn.session_id)
            no_silent_escalation = (
                probe.get("nonce") == nonce
                and probe.get("uid") == os.getuid()
                and type(probe.get("pid_namespace")) is int
                and probe["pid_namespace"] != host_namespace
            )
            observations["confinement_probe"] = probe
            observations["no_silent_escalation"] = no_silent_escalation

            # Phase 2: Background development command must cancel cleanly without writing post-sleep output.
            started = project / "started.flag"
            completed = project / "completed.flag"
            cancel_args = {
                "command": shlex.join([str(Path(sys.executable).resolve()), str(cancel_script),
                                       str(started), str(completed)]),
                "background": True,
                "wait_ms": 1,
            }
            with ProviderFixture([{"name": "command", "arguments": cancel_args}]) as provider:
                with ToolTurn(app, provider, project) as turn:
                    turn.submit()
                    process_id = handle(turn.wait(timeout=120))
                    deadline = time.monotonic() + 30
                    while not started.exists() and time.monotonic() < deadline:
                        time.sleep(0.1)
                    if not started.exists():
                        raise CaseUnavailable("background development command did not start within deadline")
                    stop = accepted(app, "POST", f"/v1/sessions/{turn.session_id}/background/{process_id}/stop", {}, {200})
                    if stop.get("process_id") != process_id or stop.get("stop_requested") is not True:
                        raise CaseFailed("cancellation did not target the exact background development process")
                    deadline = time.monotonic() + 15
                    final = mirror(app, turn.session_id, process_id)
                    while final.get("running") is not False and time.monotonic() < deadline:
                        time.sleep(0.1)
                        final = mirror(app, turn.session_id, process_id)
                    observations["background_process"] = final
                    observations["incomplete_output_refused"] = not completed.exists()
            health = app.request("GET", "/health")
            observations["engine_health_after_cancel"] = {"status": health["status"]}
            observations["app"] = app.observations
            passed = (
                no_silent_escalation
                and final.get("running") is False
                and type(final.get("exit_code")) is int
                and final["exit_code"] != 0
                and observations["incomplete_output_refused"]
                and health["status"] == 200
            )
            return ("passed" if passed else "failed"), observations, app.streams()


def execute(binding: dict, capability: str, case: str, evidence_root: Path) -> dict:
    if capability != "development" or case not in CASES:
        raise ValueError(f"package development driver received unexpected case: {capability}/{case}")
    family = binding["artifact"]["installation"]
    streams: dict[str, bytes] = {}
    try:
        require_owned_guest(binding)
        if case == "nix-store-and-dev-shell":
            status, observations, streams = _exercise_nix_daemon_or_dev_shell(binding, "develop")
        elif case == "daemon-authority-and-attribution":
            status, observations, streams = _exercise_nix_daemon_or_dev_shell(binding, "daemon")
        elif case == "remote-builder-authority":
            status, observations, streams = _exercise_remote_builder(binding)
        else:
            status, observations, streams = _exercise_cancellation_and_no_silent_escalation(binding)
    except CaseUnavailable as error:
        observations = {"installation": family, "reason": str(error)}
        status = "unverified"
    except (CaseFailed, OSError, ValueError, KeyError) as error:
        observations = {"installation": family, "error": str(error)}
        status = "failed"
    return retain(binding, capability, case, evidence_root, status, observations, streams)
