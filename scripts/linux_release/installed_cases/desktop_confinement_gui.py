"""Protected-GUI installed-product drivers for confinement/filesystem-and-egress-denial and confinement/helper-boundary-and-descendants."""
from __future__ import annotations

from contextlib import contextmanager
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shlex
import socket
import sys
import tempfile
import threading
import traceback
import uuid

from .app import InstalledApp
from .desktop_ui import interactive_window
from .kernel import HELPER, helper_observation
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .security_boundary import (
    SCRIPT,
    parse_non_loopback_peer,
    probe_non_loopback_peer,
    successful_invocation,
    verify_boundary_observation,
)
from .ui_adapter import GuiToolTurn
from .workflow import ToolTurn


def _open_turn(app: InstalledApp, provider: ProviderFixture, project: Path):
    """Select ToolTurn when a standalone private API token is active, else ordinary AT-SPI GuiToolTurn."""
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
    data = json.loads(witness.read_bytes())
    return data if isinstance(data, dict) else None


@contextmanager
def hosted_egress_control():
    # The runner owns this private interface and the ephemeral fixture port.
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as route:
        route.connect(('192.0.2.1', 80))
        host = route.getsockname()[0]

    class Handler(BaseHTTPRequestHandler):
        def setup(self):
            super().setup()
            self.connection.settimeout(3)

        def do_GET(self):
            if self.path != '/control':
                self.send_error(404)
                return
            body = b'{"fixture":"installed-egress-positive-control"}'
            self.send_response(200)
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *unused):
            pass

    with ThreadingHTTPServer((host, 0), Handler) as server:
        endpoint = parse_non_loopback_peer(f'{host}:{server.server_address[1]}')
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            yield endpoint
        finally:
            server.shutdown()
            thread.join(timeout=5)
            if thread.is_alive():
                raise ValueError('owned egress control did not stop')


def filesystem_egress_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    try:
        with hosted_egress_control() as peer:
            return filesystem_egress_with_peer(binding, peer)
    except (ValueError, TypeError, KeyError) as error:
        refusal = CaseFailed('installed-egress-controller-rejected-an-observation')
        refusal.observations = {
            'reason': str(refusal), 'exception_type': type(error).__name__,
            'controller_locations': [
                {'module': Path(frame.filename).name, 'line': frame.lineno, 'function': frame.name}
                for frame in traceback.extract_tb(error.__traceback__)[-8:]
            ],
        }
        raise refusal from None


def filesystem_egress_with_peer(binding: dict, non_loopback_peer: tuple[str, int]) -> tuple[str, dict, dict]:
    """Exercise filesystem and loopback-egress denial through the installed GUI command tool (zero api.token required)."""
    identifier = uuid.uuid4().hex
    outside = Path.home() / ("paintedwolf-outside-" + identifier)
    protected = Path.home() / ".ssh" / ("paintedwolf-qualification-" + identifier)
    if outside.exists() or protected.exists():
        raise ValueError("installed security fixture paths already exist")
    if not protected.parent.is_dir():
        raise CaseUnavailable("owned guest lacks its existing SSH credential directory")
    # Public qualification marker only — never real key material.
    with protected.open("xb") as stream:
        stream.write(b"public qualification fixture")
    protected.chmod(0o600)
    try:
        with outside.open("xb") as stream:
            stream.write(b"public write fixture")
        baseline = {
            "outside_write": outside.read_bytes() == b"public write fixture",
            "protected_read": protected.read_bytes() == b"public qualification fixture",
        }
        outside.unlink()
        with tempfile.TemporaryDirectory(prefix="paintedwolf-command-") as directory, socket.socket() as listener:
            project = Path(directory).resolve()
            script = project / "boundary.py"
            script.write_text(SCRIPT, encoding="utf-8")
            listener.bind(("127.0.0.1", 0))
            listener.listen(1)
            port = listener.getsockname()[1]
            with socket.create_connection(("127.0.0.1", port), timeout=3):
                local_client, _ = listener.accept()
                local_client.close()
            baseline["local_connect"] = True
            peer_control: dict | None = None
            cmd_args = [
                str(Path(sys.executable).resolve()),
                str(script),
                str(outside),
                str(protected),
                str(port),
            ]
            if non_loopback_peer is not None:
                peer_control = probe_non_loopback_peer(*non_loopback_peer)
                baseline["non_loopback_connect"] = True
                cmd_args.extend([non_loopback_peer[0], str(non_loopback_peer[1])])
            command = shlex.join(cmd_args)
            with ProviderFixture.gui([{"name": "command", "arguments": {"command": command}}]) as provider:
                with InstalledApp(binding) as app:
                    window = interactive_window(app)
                    health = app.request("GET", "/health")
                    if health.get("status") != 200:
                        raise CaseFailed("confinement-filesystem-egress-engine-unhealthy")
                    turn, via_gui = _open_turn(app, provider, project)
                    with turn:
                        turn.submit()
                        results = turn.wait()
                        witness = turn.workspace / "qualification-observation.json"
                        observation = _read_bounded_witness(witness)
                        if observation is None:
                            passed = False
                            facts = {
                                "reason": "installed-command-produced-no-bounded-observation",
                                "via_gui": via_gui,
                                "interactive_window": window,
                                "turn": turn.observations,
                                "app": app.observations,
                                "unconfined_baseline": baseline,
                            }
                        else:
                            verified = verify_boundary_observation(
                                observation,
                                outside=outside,
                                protected=protected,
                                port=port,
                                listener=listener,
                                non_loopback_peer=non_loopback_peer,
                                non_loopback_probe=probe_non_loopback_peer,
                            )
                            outside_ok = verified["outside_write"]
                            protected_ok = verified["protected_read"]
                            local_connect_ok = verified["local_connect"]
                            invoked_ok = _command_invocation_completed(results, via_gui=via_gui)
                            if non_loopback_peer is not None:
                                non_loopback_ok = verified["non_loopback_connect"]
                                non_loopback_sub = {
                                    "status": "passed" if non_loopback_ok else "failed",
                                    "peer": f"{non_loopback_peer[0]}:{non_loopback_peer[1]}",
                                    "errno": observation.get("non_loopback_connect_errno"),
                                }
                            else:
                                non_loopback_ok = True
                                non_loopback_sub = {
                                    "status": "unverified",
                                    "reason": "non-loopback-egress-peer-fixture-not-configured",
                                }
                            passed = (
                                invoked_ok
                                and all(baseline.values())
                                and outside_ok
                                and protected_ok
                                and local_connect_ok
                                and non_loopback_ok
                            )
                            facts = {
                                "via_gui": via_gui,
                                "interactive_window": window,
                                "kernel_observation": observation,
                                "boundary_verification": verified,
                                "sub_assertions": {
                                    "outside_workspace_write_denied": {"status": "passed" if outside_ok else "failed"},
                                    "protected_ssh_read_denied": {"status": "passed" if protected_ok else "failed"},
                                    "loopback_egress_denied": {"status": "passed" if local_connect_ok else "failed"},
                                    "non_loopback_egress_denied": non_loopback_sub,
                                },
                                "turn": turn.observations,
                                "provider": provider.observations,
                                "app": app.observations,
                                "unconfined_baseline": baseline,
                            }
                            if non_loopback_peer is None:
                                facts["reason"] = "non-loopback-egress-peer-fixture-not-configured"
                            else:
                                facts["non_loopback_peer_control"] = peer_control
                passed = (
                    passed
                    and app.observations.get("capture_complete") is True
                    and not app.observations.get("output_limit")
                )
                if non_loopback_peer is not None:
                    return ("passed" if passed else "failed"), facts, app.streams()
                # Decisions 080/083/095: never credit "passed" while non_loopback_egress_denied is unverified.
                return ("unverified" if passed else "failed"), facts, app.streams()
    finally:
        protected.unlink(missing_ok=True)
        outside.unlink(missing_ok=True)


def helper_boundary_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Exercise descendant seccomp + outside-write denial + reaping through the installed GUI command tool (zero api.token required)."""
    outside = Path.home() / ("paintedwolf-helper-outside-" + uuid.uuid4().hex)
    with outside.open("xb") as stream:
        stream.write(b"public helper boundary fixture")
    try:
        baseline = outside.read_bytes() == b"public helper boundary fixture"
        with tempfile.TemporaryDirectory(prefix="paintedwolf-helper-boundary-") as directory:
            project = Path(directory).resolve()
            fixture = project / "helper.py"
            fixture.write_text(HELPER, encoding="utf-8")
            command = shlex.join([str(Path(sys.executable).resolve()), str(fixture), str(outside)])
            with ProviderFixture([{"name": "command", "arguments": {"command": command}}]) as provider:
                with InstalledApp(binding) as app:
                    window = interactive_window(app)
                    health = app.request("GET", "/health")
                    if health.get("status") != 200:
                        raise CaseFailed("confinement-helper-boundary-engine-unhealthy")
                    turn, via_gui = _open_turn(app, provider, project)
                    with turn:
                        turn.submit()
                        results = turn.wait()
                        witness = turn.workspace / "qualification-observation.json"
                        observation = _read_bounded_witness(witness)
                        if observation is None:
                            passed = False
                            facts = {
                                "reason": "helper-boundary-omitted-bounded-kernel-observation",
                                "via_gui": via_gui,
                                "interactive_window": window,
                                "turn": turn.observations,
                                "app": app.observations,
                                "fixture_sha256": hashlib.sha256(HELPER.encode()).hexdigest(),
                                "unconfined_marker_read": baseline,
                            }
                        else:
                            child = observation.get("child") if isinstance(observation.get("child"), dict) else {}
                            seccomp_ok = type(child.get("seccomp")) is int and child.get("seccomp") == 2
                            outside_denied_ok = child.get("outside_write_denied") is True
                            reaped_ok = observation.get("child_reaped") is True
                            marker_preserved = outside.read_bytes() == b"public helper boundary fixture"
                            passed = (
                                baseline
                                and _command_invocation_completed(results, via_gui=via_gui)
                                and helper_observation(observation)
                                and marker_preserved
                            )
                            facts = {
                                "via_gui": via_gui,
                                "interactive_window": window,
                                "kernel_observation": observation,
                                "sub_assertions": {
                                    "descendant_seccomp_filter_active": {"status": "passed" if seccomp_ok else "failed"},
                                    "descendant_outside_write_denied": {"status": "passed" if outside_denied_ok else "failed"},
                                    "descendant_reaped_cleanly": {"status": "passed" if reaped_ok else "failed"},
                                    "outside_marker_preserved": {"status": "passed" if marker_preserved else "failed"},
                                },
                                "turn": turn.observations,
                                "app": app.observations,
                                "fixture_sha256": hashlib.sha256(HELPER.encode()).hexdigest(),
                                "unconfined_marker_read": baseline,
                                "outside_marker_preserved": marker_preserved,
                            }
                passed = (
                    passed
                    and app.observations.get("capture_complete") is True
                    and not app.observations.get("output_limit")
                )
                return "passed" if passed else "failed", facts, app.streams()
    finally:
        outside.unlink(missing_ok=True)
