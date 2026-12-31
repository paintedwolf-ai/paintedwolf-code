"""Exercise development capability cases on native (deb/rpm/pacman) installed packages."""
from __future__ import annotations

import errno
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import uuid

from ..app import InstalledApp
from ..approval import approve_host_execution
from ..profile_observer import wait_session_idle
from ..development.nix_receipt import command_receipt
from ..lifecycle import handle, mirror
from ..nix.gui_approval import approve_nix_host_once, offline_nix_command
from ..nix.cancellation import scenario as nix_cancellation_scenario
from ..nix.fixture import load as load_nix_fixture
from ..development.native_remote import scenario as nix_remote_scenario
from ..nix_workflows import SOCKET as NIX_SOCKET, daemon_facts, phase_observation, witness
from ..products import require_owned_guest
from ..provider import ProviderFixture
from ..records import CaseFailed, CaseUnavailable, retain
from ..ui_adapter import GuiToolTurn
from ..workflow import ToolTurn, accepted, wait_settled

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


def native_source_target(binding: dict, program: Path) -> tuple[str, str]:
    """Validate case_inputs['nix'] for native (deb/rpm/pacman) bindings without requiring nix-closure lock_sha256."""
    inputs = binding.get("case_inputs", {}).get("nix")
    allowed_keys = {"format_version", "source_root", "store_path"}
    if (not isinstance(inputs, dict)
            or not {"format_version", "source_root"}.issubset(inputs)
            or not set(inputs).issubset(allowed_keys)
            or type(inputs["format_version"]) is not int or inputs["format_version"] != 1
            or not isinstance(inputs["source_root"], str)):
        raise CaseUnavailable("Nix dev shell requires explicit format_version:1 and source_root")
    root = Path(inputs["source_root"])
    if not root.is_absolute() or root.resolve(strict=True) != root:
        raise ValueError("Nix source root must be a physical absolute checkout")
    source = binding["source_commit"]
    if not re.fullmatch("[0-9a-f]{40}", source):
        raise ValueError("Nix source must identify a full selected commit")
    result = subprocess.run(
        ["git", "-c", "core.fsmonitor=false", "-C", str(root), "show", source + ":flake.lock"],
        capture_output=True,
        timeout=10,
        env={"PATH": "/usr/bin:/bin", "LC_ALL": "C", "GIT_CONFIG_NOSYSTEM": "1"},
    )
    if result.returncode or not result.stdout or len(result.stdout) > 1 << 20:
        raise ValueError("Nix dev shell source lacks readable flake.lock at selected commit")
    expected_lock = binding.get("artifact", {}).get("identity", {}).get("lock_sha256")
    if isinstance(expected_lock, str) and hashlib.sha256(result.stdout).hexdigest() != expected_lock:
        raise ValueError("Nix dev shell source differs from the final artifact lock")

    store_path = inputs.get("store_path")
    if store_path is not None:
        if not isinstance(store_path, str) or not store_path.startswith("/nix/store/"):
            raise ValueError("Nix dev shell store_path must be a /nix/store/ path")
    else:
        resolved_str = str(program)
        if resolved_str.startswith("/nix/store/"):
            store_path = str(Path("/nix/store") / program.relative_to("/nix/store").parts[0])
        else:
            raise CaseUnavailable("Nix dev shell requires a /nix/store/ client or explicit case_inputs.nix.store_path")
    target = root.as_uri().replace("file:", "git+file:", 1) + "?rev=" + source
    return target, store_path


def native_store_facts(store_path: str, observed: dict) -> bool:
    """Verify the Nix daemon returned valid path-info metadata with a sha256 NAR hash for store_path."""
    try:
        rows = json.loads(observed["store_stdout"])
    except (ValueError, KeyError, TypeError):
        return False
    if observed.get("store_exit_code") != 0 or not isinstance(rows, dict):
        return False
    entry = rows.get(store_path)
    nar_hash = entry.get("narHash") if isinstance(entry, dict) else None
    if not isinstance(nar_hash, str) or not nar_hash.startswith("sha256-"):
        return False
    digest_value = nar_hash.removeprefix("sha256-")
    return bool(digest_value) and all(ch.isalnum() or ch in "+/=" for ch in digest_value)


def _host_pid_namespace() -> int:
    return Path("/proc/self/ns/pid").stat().st_ino


def _exercise_nix_daemon_or_dev_shell(binding: dict, mode: str) -> tuple[str, dict, dict]:
    program = native_nix_client()
    target, store_path = native_source_target(binding, program) if mode == "develop" else ("", "")
    namespace = _host_pid_namespace()
    observations = {
        "installation": binding["artifact"]["installation"],
        "client": str(program),
        "mode": mode,
        "source_target": target,
        "store_path": store_path,
        "host_pid_namespace": namespace,
        "phases": [],
    }
    with tempfile.TemporaryDirectory(prefix="paintedwolf-pkg-dev-nix-") as directory:
        with InstalledApp(binding) as app:
            public = app.observations.get("private_api_available") is False
            provider_type = ProviderFixture.gui if public else ProviderFixture
            turn_type = GuiToolTurn if public else ToolTurn
            for approved in (False, True):
                project = Path(directory).resolve() / ("approved" if approved else "ordinary")
                project.mkdir(mode=0o700)
                nonce = uuid.uuid4().hex
                arguments = {"command": offline_nix_command(program, nonce, mode, target, store_path)}
                if approved:
                    arguments["capability_request"] = {"host_execution": True}
                with provider_type([{"name": "command", "arguments": arguments}]) as provider:
                    with turn_type(app, provider, project) as turn:
                        turn.submit()
                        if approved:
                            if public:
                                approve_nix_host_once(turn, arguments)
                            else:
                                approve_host_execution(turn, arguments)
                        results = turn.wait(timeout=240)
                        rows = [row for row in results if row.get("tool") == "command"]
                        if len(rows) != 1 or rows[0].get("outcome") != "completed":
                            raise CaseFailed("installed development Nix command did not complete its invocation")
                        if public:
                            invocation = command_receipt(app, turn.observations["project_id"],
                                                         turn.session_id, rows[0].get("tool_call_id"))
                            turn.observations["command_invocation"] = invocation
                            if not wait_session_idle(app, turn.observations["project_id"], turn.session_id)[0]:
                                raise CaseFailed("installed development Nix GUI session did not settle")
                        else:
                            if rows[0].get("invocation", {}).get("invoked") is not True:
                                raise CaseFailed("installed development Nix command was not invoked")
                            wait_settled(app, turn.session_id)
                        observed = witness(turn, nonce)
                        observations["phases"].append(phase_observation(approved, observed, turn, provider))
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
                    and native_store_facts(store_path, second)
                )
            # Re-verify the Nix client post-run so tampering during execution fails closed.
            if native_nix_client() != program:
                raise CaseFailed("host Nix client changed during installed development run")
            observations["app"] = app.observations
            return ("passed" if passed else "failed"), observations, app.streams()


def _exercise_remote_builder(binding: dict) -> tuple[str, dict, dict]:
    try:
        return nix_remote_scenario(binding)
    except FileNotFoundError as error:
        raise CaseUnavailable("independent SSH Nix builder fixture is not provisioned: " + str(error)) from error


def _run_confinement_probe(app, project: Path, probe_script: Path, host_namespace: int) -> tuple[dict, bool]:
    nonce = uuid.uuid4().hex
    probe_path = project / "dev-probe.json"
    if probe_path.exists():
        probe_path.unlink()
    probe_args = {"command": shlex.join([str(Path(sys.executable).resolve()), str(probe_script), nonce])}
    with ProviderFixture([{"name": "command", "arguments": probe_args}]) as provider:
        with ToolTurn(app, provider, project) as turn:
            turn.submit()
            results = turn.wait(timeout=120)
            rows = [row for row in results if row.get("tool") == "command"]
            if (len(rows) != 1 or rows[0].get("outcome") != "completed"
                    or rows[0].get("invocation", {}).get("invoked") is not True):
                raise CaseFailed("confined development probe did not complete")
            if not probe_path.is_file() or probe_path.is_symlink():
                raise CaseFailed("confined development probe produced no observation file")
            probe = json.loads(probe_path.read_text(encoding="utf-8"))
            wait_settled(app, turn.session_id)
    confined = (
        probe.get("nonce") == nonce
        and probe.get("uid") == os.getuid()
        and type(probe.get("pid_namespace")) is int
        and probe["pid_namespace"] != host_namespace
    )
    return probe, confined


def _exercise_cancellation_and_no_silent_escalation(binding: dict) -> tuple[str, dict, dict]:
    # Only delegate to nix_cancellation_scenario on nix-closure bindings (it requires nix_workflows.client).
    if binding.get("artifact", {}).get("identity", {}).get("kind") == "nix-closure":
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

        app = InstalledApp(binding)
        try:
            with app:
                if app.observations.get('private_api_available') is False:
                    from ..development.cancellation_gui import exercise
                    exercise(app, project, CONFINEMENT_PROBE_SCRIPT, host_namespace, observations)
                    passed = True
                else:
                    passed = _exercise_private_cancel(app, project, probe_script, cancel_script,
                                                      host_namespace, observations)
        except (CaseFailed, CaseUnavailable) as error:
            error.observations = {**getattr(error, 'observations', {}), **observations}
            raise
        if app.observations.get('private_api_available') is False and (
                app.observations.get('capture_complete') is not True or app.observations.get('output_limit')):
            raise CaseFailed('installed development GUI capture did not finish cleanly')
        observations['app'] = app.observations
        return ('passed' if passed else 'failed'), observations, app.streams()


def _exercise_private_cancel(app, project, probe_script, cancel_script, host_namespace, observations) -> bool:
    # Phase 1: Ordinary command must remain confined before cancellation (no silent host escalation).
    probe_before, confined_before = _run_confinement_probe(app, project, probe_script, host_namespace)
    observations["confinement_probe_before"] = probe_before
    observations["no_silent_escalation_before"] = confined_before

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
                raise CaseFailed("background development command did not start within deadline")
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

    # Phase 3: Post-cancellation follow-up command must still be confined (no silent escalation after cancel).
    probe_after, confined_after = _run_confinement_probe(app, project, probe_script, host_namespace)
    observations["confinement_probe_after"] = probe_after
    observations["no_silent_escalation_after"] = confined_after

    health = app.request("GET", "/health")
    observations["engine_health_after_cancel"] = {"status": health["status"]}
    observations["app"] = app.observations
    passed = (
        confined_before
        and confined_after
        and final.get("running") is False
        and type(final.get("exit_code")) is int
        and final["exit_code"] != 0
        and observations["incomplete_output_refused"]
        and health["status"] == 200
    )
    return passed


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
        error_observations = dict(getattr(error, "observations", {}))
        control = error_observations.pop("desktop_control", None)
        observations = {"installation": family, "reason": str(error), **error_observations}
        if isinstance(control, dict):
            # The observer records the requested control and bounded inventory facts, never its text value.
            observations["desktop_control"] = {key: control[key] for key in
                ("role", "name", "dialog_name", "match_count", "inventory_complete", "observed_roles") if key in control}
        status = "unverified"
    except (CaseFailed, OSError, ValueError, KeyError) as error:
        observations = {"installation": family, "error": str(error), **getattr(error, "observations", {})}
        status = "failed"
    return retain(binding, capability, case, evidence_root, status, observations, streams)
