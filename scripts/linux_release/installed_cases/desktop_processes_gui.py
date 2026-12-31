"""Protected-GUI AT-SPI drivers for processes/* without private api.token (Decisions 080/081/083).

Covers:
1. processes/terminal-interaction
2. processes/setsid-and-double-fork
3. processes/background-cancel
4. processes/host-execution-lifetime

All 4 cases drive the real installed app (`InstalledApp`) through ordinary AT-SPI
controls (`ui_adapter.GuiToolTurn` + `DesktopUI`, falling back to `ToolTurn` when
`private_api_available` is True) against an ephemeral mock OpenAI-compatible
`ProviderFixture`, and verify externally visible OS-level outcomes (PTY confinement
witness + full open/send/read/close lifecycle, `/proc` PID namespace & `setsid`
double-fork descendant cleanup on both normal completion and engine `SIGKILL` with
unrelated-process survival, background cancel termination, and host-execution
lifetime bounds on both normal completion and engine `SIGKILL`).
"""
from __future__ import annotations

import json
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import time

from .app import InstalledApp, process_identity
from .approval import approve_host_execution
from .crash import kill_engine
from .desktop_ui import DesktopUI, interactive_window
from .gui_host_approval import approve_gui_host_once
from .lifecycle import (
    SCRIPT as LIFECYCLE_SCRIPT,
    capture as capture_lifecycle,
    cleanup as cleanup_lifecycle,
    state as process_state,
)
from .profile_observer import invocations as observe_invocations
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .terminal import (
    CALL_TOOLS as TERMINAL_CALL_TOOLS,
    INPUT as TERMINAL_INPUT,
    SCRIPT as TERMINAL_SCRIPT,
    TOOLS as TERMINAL_TOOLS,
    TerminalProvider,
    transcript_results as terminal_transcript_results,
)
from .ui_adapter import GuiToolTurn
from .workflow import ToolTurn

PROCESSES_GUI_CASES = frozenset({
    ("processes", "terminal-interaction"),
    ("processes", "setsid-and-double-fork"),
    ("processes", "background-cancel"),
    ("processes", "host-execution-lifetime"),
})

_CANCEL_BUTTON_LABELS = ("Stop response", "Stop", "Cancel", "Stop generating", "Cancel turn")


def _open_turn(app: InstalledApp, provider: ProviderFixture, workspace: Path):
    """Use ToolTurn when standalone private API token is active, else ordinary AT-SPI GuiToolTurn."""
    if app.observations.get("private_api_available") is True:
        return ToolTurn(app, provider, workspace), False
    return GuiToolTurn(app, provider, workspace), True


def _wait_for_json_witness(path: Path, timeout: float = 30.0) -> dict:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if path.is_file() and not path.is_symlink():
            try:
                return json.loads(path.read_text(encoding="utf-8"))
            except (OSError, json.JSONDecodeError):
                pass
        time.sleep(0.1)
    raise CaseFailed(f"installed command did not produce expected witness file: {path.name}")


def _wait_processes_gone(members: list[dict], timeout: float = 15.0) -> list[dict]:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        alive = [m for m in members if process_state(m) is not None]
        if not alive:
            return []
        time.sleep(0.1)
    return [m for m in members if process_state(m) is not None]


def _click_any_ui_button(app: InstalledApp, labels: tuple[str, ...], timeout: float = 15.0) -> str:
    deadline = time.monotonic() + timeout
    with DesktopUI(app) as ui:
        while time.monotonic() < deadline:
            for label in labels:
                try:
                    ui.click(label)
                    return label
                except CaseUnavailable:
                    continue
            time.sleep(0.1)
    raise CaseUnavailable(f"installed-gui-control-unavailable:{'/'.join(labels)}")


def _assert_engine_healthy(app: InstalledApp, obs: dict, *, key: str = "engine_health") -> None:
    health = app.request("GET", "/health")
    obs[key] = health["status"]
    if health["status"] != 200:
        raise CaseFailed(f"installed app engine /health returned {health['status']}")


def _assert_capture_complete(app: InstalledApp) -> None:
    """Must be called AFTER app.stop() / exiting `with app:` so capture_complete is populated."""
    if not app.observations.get("capture_complete") or app.observations.get("output_limit"):
        raise CaseFailed("installed app capture incomplete or hit output limit")


def _wait_terminal_lifecycle_completed(app: InstalledApp, session_id: str, timeout: float = 60.0) -> list[dict]:
    """Wait until terminal_open, terminal_send, terminal_read, and terminal_close all complete."""
    required = set(TERMINAL_TOOLS)
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        rows = observe_invocations(app, session_id, TERMINAL_TOOLS, include_result=True)
        failed = [r for r in rows if r.get("outcome") != "completed"]
        if failed:
            raise CaseFailed(f"installed terminal tool invocation failed: {failed!r}")
        completed_tools = {r.get("tool") for r in rows if r.get("outcome") == "completed"}
        if required <= completed_tools:
            return rows
        time.sleep(0.15)
    raise CaseFailed("installed terminal lifecycle did not complete terminal_open/send/read/close before timeout")


def _verify_terminal_transcript(provider: TerminalProvider, results: list[dict], *, via_gui: bool) -> dict[str, str]:
    """Validate every terminal phase result including terminal_close content and provider completion."""
    if not via_gui:
        try:
            transcript = terminal_transcript_results(results)
        except ValueError as exc:
            raise CaseFailed(str(exc)) from exc
    else:
        transcript = {}
        for row in results:
            identifier = row.get("tool_call_id")
            tool = row.get("tool")
            content = row.get("content")
            if (
                not isinstance(identifier, str)
                or identifier in transcript
                or TERMINAL_CALL_TOOLS.get(identifier) != tool
                or row.get("outcome") != "completed"
                or not isinstance(content, str)
                or not content
            ):
                raise CaseFailed("terminal transcript omitted actual unique completed invocations")
            transcript[identifier] = content
    try:
        remaining = provider.step(transcript)
    except ValueError as exc:
        raise CaseFailed(str(exc)) from exc
    if remaining is not None:
        raise CaseFailed("terminal fixture settled before its full actual lifecycle")
    return transcript


def _spawn_unrelated_sleeper() -> tuple[subprocess.Popen, dict]:
    proc = subprocess.Popen(
        [str(Path(sys.executable).resolve()), "-c", "import time; time.sleep(120)"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        start_new_session=True,
    )
    return proc, process_identity(proc.pid)


def terminal_interaction_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/terminal-interaction via protected-GUI GuiToolTurn + TerminalProvider."""
    observations: dict = {"via": "protected_gui_atspi", "sub_assertions": {}}
    app = InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix="pw-proc-term-") as tmp:
        workspace = Path(tmp).resolve()
        script_path = workspace / "terminal_fixture.py"
        script_path.write_text(TERMINAL_SCRIPT, encoding="utf-8")
        command = f"{shlex.quote(sys.executable)} {shlex.quote(str(script_path))}"
        provider = TerminalProvider(command)
        try:
            with app:
                observations["interactive_window"] = interactive_window(app)
                _assert_engine_healthy(app, observations, key="engine_health_before")
                turn, via_gui = _open_turn(app, provider, workspace)
                observations["via_gui"] = via_gui
                with provider, turn:
                    turn.submit()
                    if via_gui:
                        results = _wait_terminal_lifecycle_completed(app, turn.session_id, timeout=60.0)
                    else:
                        results = turn.wait(timeout=60.0)
                    observations["turn"] = turn.observations
                    observations["tool_result_count"] = len(results)
                    _verify_terminal_transcript(provider, results, via_gui=via_gui)
                    witness = _wait_for_json_witness(workspace / "qualification-terminal.json", timeout=15.0)
                    observations["terminal_witness"] = witness
                    if (
                        witness.get("input") != TERMINAL_INPUT
                        or witness.get("stdin_tty") is not True
                        or witness.get("stdout_tty") is not True
                        or witness.get("no_new_privs") != 1
                        or not isinstance(witness.get("seccomp"), int)
                        or witness["seccomp"] <= 0
                        or witness.get("effective_capabilities") != 0
                    ):
                        observations["sub_assertions"]["pty_confined_roundtrip"] = "failed"
                        raise CaseFailed(f"terminal PTY witness violated confinement or IO contract: {witness!r}")
                    observations["sub_assertions"]["pty_confined_roundtrip"] = "passed"
                    observations["sub_assertions"]["terminal_close_completed"] = "passed"
                    _assert_engine_healthy(app, observations, key="engine_health")
            app.stop()
            _assert_capture_complete(app)
            observations["desktop"] = app.observations
            return "passed", observations, app.streams()
        finally:
            app.stop()


def _run_lifetime_phase(
    binding: dict,
    *,
    host_execution: bool,
    sigkill_engine: bool,
) -> tuple[dict, dict[str, bytes]]:
    observations: dict = {
        "via": "protected_gui_atspi",
        "host_execution": host_execution,
        "sigkill_engine": sigkill_engine,
    }
    owned_for_cleanup: list[dict] = []
    unrelated: subprocess.Popen | None = None
    app = InstalledApp(binding)
    try:
        with tempfile.TemporaryDirectory(prefix="pw-proc-life-") as tmp:
            workspace = Path(tmp).resolve()
            mode = "detached" if (not host_execution or sigkill_engine) else "primary"
            if host_execution:
                # Bind the fixture bytes into the command covered by the one-shot decision.
                command = shlex.join([str(Path(sys.executable).resolve()), "-I", "-c", LIFECYCLE_SCRIPT, mode])
                arguments = {"command": command, "capability_request": {"host_execution": True}}
            else:
                script_path = workspace / "lifecycle_fixture.py"
                script_path.write_text(LIFECYCLE_SCRIPT, encoding="utf-8")
                arguments = {"command": shlex.join([sys.executable, str(script_path), mode])}
            release_file = workspace / "qualification-release"

            unrelated, outside_id = _spawn_unrelated_sleeper()
            owned_for_cleanup.append({"pid": outside_id["pid"], "start_ticks": str(outside_id["start_time_ticks"])})
            observations["unrelated_identity"] = outside_id

            try:
                with app:
                    observations["interactive_window"] = interactive_window(app)
                    _assert_engine_healthy(app, observations, key="engine_health_before")
                    make_provider = ProviderFixture if app.observations.get("private_api_available") is True else ProviderFixture.gui
                    provider = make_provider([{"name": "command", "arguments": arguments}])
                    turn, via_gui = _open_turn(app, provider, workspace)
                    observations["via_gui"] = via_gui
                    with provider, turn:
                        turn.submit()
                        if host_execution:
                            if via_gui:
                                observations["host_execution_approval"] = approve_gui_host_once(turn, arguments)
                            else:
                                approve_host_execution(turn, arguments)
                                observations["host_execution_approval"] = turn.observations["host_execution_approval"]
                        witness = _wait_for_json_witness(workspace / "qualification-observation.json", timeout=30.0)
                        observations["lifecycle_witness"] = witness
                        if mode == "detached" and (
                            witness.get("first_child_reaped") is not True
                            or len(witness.get("members", [])) != 2
                        ):
                            raise CaseFailed(f"detached setsid fixture did not spawn expected double-fork pair: {witness!r}")
                        members = capture_lifecycle(witness, host_execution=host_execution)
                        owned_for_cleanup.extend(members)
                        observations["captured_members"] = members

                        if sigkill_engine:
                            engine_id = app.observations.get("engine_identity")
                            if not isinstance(engine_id, dict) or not isinstance(engine_id.get("pid"), int):
                                raise CaseFailed("installed engine identity unavailable for SIGKILL crash cleanup")
                            observations["engine_crash"] = kill_engine(engine_id)
                            turn.session_id = None
                            if via_gui:
                                turn.provider_label = None
                        else:
                            release_file.write_text("release\n", encoding="utf-8")
                            turn.wait(timeout=60.0)

                        survivors = _wait_processes_gone(members, timeout=15.0)
                        observations["surviving_members"] = survivors
                        if survivors:
                            raise CaseFailed(f"descendant survived lifecycle boundary: {survivors!r}")

                        unrelated_survived = (
                            unrelated.poll() is None and process_identity(unrelated.pid) == outside_id
                        )
                        observations["unrelated_survives"] = unrelated_survived
                        if not unrelated_survived:
                            raise CaseFailed("unrelated host process did not survive command cleanup")

                        if not sigkill_engine:
                            _assert_engine_healthy(app, observations, key="engine_health")
                app.stop()
                _assert_capture_complete(app)
                observations["desktop"] = app.observations
                return observations, app.streams()
            finally:
                release_file.write_text("release\n", encoding="utf-8")
                app.stop()
    finally:
        cleanup_lifecycle(owned_for_cleanup)
        if unrelated is not None:
            try:
                unrelated.wait(timeout=5)
            except subprocess.TimeoutExpired:
                unrelated.kill()
                unrelated.wait(timeout=5)


def setsid_and_double_fork_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/setsid-and-double-fork: BOTH normal cleanup AND engine SIGKILL crash cleanup."""
    normal_obs, normal_streams = _run_lifetime_phase(binding, host_execution=False, sigkill_engine=False)
    crash_obs, crash_streams = _run_lifetime_phase(binding, host_execution=False, sigkill_engine=True)
    streams = {f"normal-{k}": v for k, v in normal_streams.items()}
    streams.update({f"crash-{k}": v for k, v in crash_streams.items()})
    observations = {
        "via": "protected_gui_atspi",
        "normal": normal_obs,
        "engine_sigkill": crash_obs,
        "sub_assertions": {
            "setsid_descendants_reaped_normal": "passed",
            "setsid_descendants_reaped_sigkill": "passed",
            "unrelated_process_survived": "passed",
        },
    }
    return "passed", observations, streams


def host_execution_lifetime_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/host-execution-lifetime: BOTH normal cleanup AND engine SIGKILL crash cleanup."""
    normal_obs, normal_streams = _run_lifetime_phase(binding, host_execution=True, sigkill_engine=False)
    crash_obs, crash_streams = _run_lifetime_phase(binding, host_execution=True, sigkill_engine=True)
    streams = {f"normal-{k}": v for k, v in normal_streams.items()}
    streams.update({f"crash-{k}": v for k, v in crash_streams.items()})
    observations = {
        "via": "protected_gui_atspi",
        "normal": normal_obs,
        "engine_sigkill": crash_obs,
        "sub_assertions": {
            "host_execution_reaped_normal": "passed",
            "host_execution_reaped_sigkill": "passed",
            "unrelated_process_survived": "passed",
        },
    }
    return "passed", observations, streams


def background_cancel_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/background-cancel via AT-SPI Stop response and verify termination."""
    observations: dict = {"via": "protected_gui_atspi", "sub_assertions": {}}
    owned_for_cleanup: list[dict] = []
    app = InstalledApp(binding)
    try:
        with tempfile.TemporaryDirectory(prefix="pw-proc-cancel-") as tmp:
            workspace = Path(tmp).resolve()
            script_path = workspace / "lifecycle_fixture.py"
            script_path.write_text(LIFECYCLE_SCRIPT, encoding="utf-8")
            command = f"{shlex.quote(sys.executable)} {shlex.quote(str(script_path))} primary"
            provider = ProviderFixture([
                {
                    "name": "command",
                    "arguments": {"command": command},
                }
            ])
            release_file = workspace / "qualification-release"
            try:
                with app:
                    observations["interactive_window"] = interactive_window(app)
                    _assert_engine_healthy(app, observations, key="engine_health_before")
                    turn, via_gui = _open_turn(app, provider, workspace)
                    observations["via_gui"] = via_gui
                    with provider, turn:
                        turn.submit()
                        witness = _wait_for_json_witness(workspace / "qualification-observation.json", timeout=30.0)
                        observations["lifecycle_witness"] = witness
                        members = capture_lifecycle(witness, host_execution=False)
                        owned_for_cleanup.extend(members)
                        observations["captured_members"] = members
                        observations["cancel_button_clicked"] = _click_any_ui_button(
                            app, _CANCEL_BUTTON_LABELS, timeout=10.0
                        )
                        survivors = _wait_processes_gone(members, timeout=15.0)
                        observations["surviving_members"] = survivors
                        if survivors:
                            observations["sub_assertions"]["cancelled_process_terminated"] = "failed"
                            raise CaseFailed(f"background process survived GUI cancel: {survivors!r}")
                        observations["sub_assertions"]["cancelled_process_terminated"] = "passed"
                        _assert_engine_healthy(app, observations, key="engine_health")
                app.stop()
                _assert_capture_complete(app)
                observations["desktop"] = app.observations
                return "passed", observations, app.streams()
            finally:
                release_file.write_text("release\n", encoding="utf-8")
                app.stop()
    finally:
        cleanup_lifecycle(owned_for_cleanup)


PROCESSES_GUI_PROBES = {
    ("processes", "terminal-interaction"): terminal_interaction_gui,
    ("processes", "setsid-and-double-fork"): setsid_and_double_fork_gui,
    ("processes", "background-cancel"): background_cancel_gui,
    ("processes", "host-execution-lifetime"): host_execution_lifetime_gui,
}
