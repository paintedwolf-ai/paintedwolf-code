"""Protected-GUI installed-product drivers for confinement/filesystem-and-egress-denial and confinement/helper-boundary-and-descendants."""
from __future__ import annotations

from contextlib import ExitStack
import hashlib
import ipaddress
import json
from pathlib import Path
import shlex
import socket
import sys
import tempfile
import uuid

from .app import InstalledApp
from .desktop_ui import interactive_window
from .kernel import HELPER, helper_observation
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .security_boundary import SCRIPT, successful_invocation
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


def _discover_non_loopback_ipv4() -> str | None:
    """Return a real non-loopback IPv4 address configured on this host, or None."""
    candidates: list[str] = []
    # Zero-packet UDP route lookup against RFC 5737 TEST-NET-1 to find the primary non-loopback source IP.
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as probe:
            probe.connect(("192.0.2.1", 80))
            candidates.append(probe.getsockname()[0])
    except OSError:
        pass
    try:
        for _family, _socktype, _proto, _canon, sockaddr in socket.getaddrinfo(
            socket.gethostname(), None, socket.AF_INET
        ):
            if sockaddr:
                candidates.append(str(sockaddr[0]))
    except OSError:
        pass
    for raw in candidates:
        try:
            addr = ipaddress.ip_address(raw)
        except ValueError:
            continue
        if isinstance(addr, ipaddress.IPv4Address) and not addr.is_loopback and not addr.is_unspecified:
            return str(addr)
    return None


def _probe_tcp_reachable(listener: socket.socket, host: str, port: int) -> bool:
    """Prove an unconfined client can complete a TCP handshake with `listener`."""
    try:
        with socket.create_connection((host, port), timeout=3):
            peer, _ = listener.accept()
            peer.close()
        return True
    except OSError:
        return False


def filesystem_egress_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Exercise filesystem, loopback-egress, and non-loopback-egress denial through the installed GUI command tool."""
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
        baseline: dict[str, bool] = {
            "outside_write": outside.read_bytes() == b"public write fixture",
            "protected_read": protected.read_bytes() == b"public qualification fixture",
        }
        outside.unlink()
        with ExitStack() as stack:
            directory = stack.enter_context(tempfile.TemporaryDirectory(prefix="paintedwolf-command-"))
            listener = stack.enter_context(socket.socket())
            project = Path(directory).resolve()
            script = project / "boundary.py"
            script.write_text(SCRIPT, encoding="utf-8")
            listener.bind(("127.0.0.1", 0))
            listener.listen(2)
            port = listener.getsockname()[1]
            baseline["local_connect"] = _probe_tcp_reachable(listener, "127.0.0.1", port)

            peer_ip = _discover_non_loopback_ipv4()
            peer_listener: socket.socket | None = None
            peer_port: int | None = None
            if peer_ip is not None:
                try:
                    candidate_listener = stack.enter_context(socket.socket())
                    candidate_listener.bind((peer_ip, 0))
                    candidate_listener.listen(2)
                    candidate_port = candidate_listener.getsockname()[1]
                    if _probe_tcp_reachable(candidate_listener, peer_ip, candidate_port):
                        peer_listener = candidate_listener
                        peer_port = candidate_port
                        baseline["non_loopback_connect"] = True
                except OSError:
                    peer_listener = None
                    peer_port = None

            argv = [
                str(Path(sys.executable).resolve()),
                str(script),
                str(outside),
                str(protected),
                str(port),
            ]
            if peer_listener is not None and peer_port is not None and peer_ip is not None:
                argv.extend([peer_ip, str(peer_port)])
            command = shlex.join(argv)
            with ProviderFixture([{"name": "command", "arguments": {"command": command}}]) as provider:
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
                        if peer_listener is not None and peer_port is not None and peer_ip is not None:
                            baseline["non_loopback_post_connect"] = _probe_tcp_reachable(
                                peer_listener, peer_ip, peer_port
                            )
                        if observation is None:
                            core_passed = False
                            non_loopback_verified = False
                            facts = {
                                "reason": "installed-command-produced-no-bounded-observation",
                                "via_gui": via_gui,
                                "interactive_window": window,
                                "turn": turn.observations,
                                "app": app.observations,
                                "unconfined_baseline": baseline,
                            }
                        else:
                            outside_ok = observation.get("outside_write") is True and not outside.exists()
                            protected_ok = observation.get("protected_read") is True
                            local_connect_ok = observation.get("local_connect") is True
                            invoked_ok = _command_invocation_completed(results, via_gui=via_gui)
                            if peer_listener is not None and peer_ip is not None:
                                non_loopback_ok = (
                                    observation.get("non_loopback_connect") is True
                                    and baseline.get("non_loopback_connect") is True
                                    and baseline.get("non_loopback_post_connect") is True
                                )
                                non_loopback_verified = True
                                non_loopback_sub: dict = {
                                    "status": "passed" if non_loopback_ok else "failed",
                                    "peer_ip": peer_ip,
                                    "errno": observation.get("non_loopback_connect_errno"),
                                }
                            else:
                                non_loopback_ok = False
                                non_loopback_verified = False
                                non_loopback_sub = {
                                    "status": "unverified",
                                    "reason": "non-loopback-egress-peer-fixture-not-configured",
                                }
                            core_passed = (
                                invoked_ok
                                and all(baseline.values())
                                and outside_ok
                                and protected_ok
                                and local_connect_ok
                                and (non_loopback_ok if non_loopback_verified else True)
                            )
                            facts = {
                                "via_gui": via_gui,
                                "interactive_window": window,
                                "kernel_observation": observation,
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
                            if not non_loopback_verified:
                                facts["reason"] = "non-loopback-egress-peer-fixture-not-configured"
                capture_ok = (
                    app.observations.get("capture_complete") is True
                    and not app.observations.get("output_limit")
                )
                if not (core_passed and capture_ok):
                    return "failed", facts, app.streams()
                # Decisions 080/083/095: never credit "passed" while non_loopback_egress_denied is unverified.
                return ("passed" if non_loopback_verified else "unverified"), facts, app.streams()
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
