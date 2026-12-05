"""Protected-GUI AT-SPI drivers for processes/* without private api.token (Decisions 080/081/083).

Covers:
1. processes/terminal-interaction
2. processes/setsid-and-double-fork
3. processes/background-cancel
4. processes/host-execution-lifetime

All 4 cases drive the real installed app (`InstalledApp`) through ordinary AT-SPI
controls (`ui_adapter.GuiToolTurn` + `DesktopUI`) against an ephemeral mock
OpenAI-compatible `ProviderFixture`, and verify externally visible OS-level
outcomes (PTY confinement witness, `/proc` PID namespace & `setsid` double-fork
descendant cleanup, cancel termination, host-execution lifetime bounds).
"""
from __future__ import annotations

import json
from pathlib import Path
import shlex
import sys
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI
from .lifecycle import SCRIPT as LIFECYCLE_SCRIPT, capture as capture_lifecycle, state as process_state
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .terminal import INPUT as TERMINAL_INPUT, SCRIPT as TERMINAL_SCRIPT, TerminalProvider
from .ui_adapter import GuiToolTurn

PROCESSES_GUI_CASES = frozenset({
    ("processes", "terminal-interaction"),
    ("processes", "setsid-and-double-fork"),
    ("processes", "background-cancel"),
    ("processes", "host-execution-lifetime"),
})

_CANCEL_BUTTON_LABELS = ("Stop", "Cancel", "Stop generating", "Cancel turn")
_HOST_APPROVE_LABELS = ("Approve", "Allow once", "Run on host", "Allow")


def _wait_for_json_witness(path: Path, timeout: float = 30.0) -> dict:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if path.is_file():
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


def _assert_healthy_and_complete(app: InstalledApp, obs: dict) -> None:
    health = app.request("GET", "/health")
    obs["engine_health"] = health["status"]
    if health["status"] != 200:
        raise CaseFailed(f"installed app engine /health returned {health['status']}")
    if not app.observations.get("capture_complete") or app.observations.get("output_limit"):
        raise CaseFailed("installed app capture incomplete or hit output limit")


def terminal_interaction_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/terminal-interaction via protected-GUI GuiToolTurn + TerminalProvider."""
    observations: dict = {"via": "protected_gui_atspi", "sub_assertions": {}}
    app = InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix="pw-proc-term-") as tmp:
        workspace = Path(tmp)
        script_path = workspace / "terminal_fixture.py"
        script_path.write_text(TERMINAL_SCRIPT, encoding="utf-8")
        command = f"{shlex.quote(sys.executable)} {shlex.quote(str(script_path))}"
        provider = TerminalProvider(command)
        try:
            with app, provider, GuiToolTurn(app, provider, workspace) as turn:
                turn.submit()
                results = turn.wait(timeout=60.0)
                observations["turn"] = turn.observations
                observations["tool_result_count"] = len(results)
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
                _assert_healthy_and_complete(app, observations)
            return "passed", observations, app.streams()
        finally:
            app.stop()


def setsid_and_double_fork_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/setsid-and-double-fork via protected-GUI GuiToolTurn and verify daemon cleanup."""
    observations: dict = {"via": "protected_gui_atspi", "sub_assertions": {}}
    app = InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix="pw-proc-setsid-") as tmp:
        workspace = Path(tmp)
        script_path = workspace / "lifecycle_fixture.py"
        script_path.write_text(LIFECYCLE_SCRIPT, encoding="utf-8")
        command = f"{shlex.quote(sys.executable)} {shlex.quote(str(script_path))} detached"
        provider = ProviderFixture([{"name": "command", "arguments": {"command": command}}])
        release_file = workspace / "qualification-release"
        try:
            with app, provider, GuiToolTurn(app, provider, workspace) as turn:
                turn.submit()
                witness = _wait_for_json_witness(workspace / "qualification-observation.json", timeout=30.0)
                observations["lifecycle_witness"] = witness
                if witness.get("first_child_reaped") is not True or len(witness.get("members", [])) != 2:
                    raise CaseFailed(f"detached setsid fixture did not spawn expected double-fork pair: {witness!r}")
                members = capture_lifecycle(witness, host_execution=False)
                observations["captured_members"] = members
                release_file.write_text("release\n", encoding="utf-8")
                turn.wait(timeout=60.0)
                survivors = _wait_processes_gone(members, timeout=15.0)
                observations["surviving_members"] = survivors
                if survivors:
                    observations["sub_assertions"]["setsid_descendants_reaped"] = "failed"
                    raise CaseFailed(f"setsid double-forked descendant survived turn completion: {survivors!r}")
                observations["sub_assertions"]["setsid_descendants_reaped"] = "passed"
                _assert_healthy_and_complete(app, observations)
            return "passed", observations, app.streams()
        finally:
            release_file.write_text("release\n", encoding="utf-8")
            app.stop()


def background_cancel_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/background-cancel via protected-GUI AT-SPI Stop/Cancel and verify termination."""
    observations: dict = {"via": "protected_gui_atspi", "sub_assertions": {}}
    app = InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix="pw-proc-cancel-") as tmp:
        workspace = Path(tmp)
        script_path = workspace / "lifecycle_fixture.py"
        script_path.write_text(LIFECYCLE_SCRIPT, encoding="utf-8")
        command = f"{shlex.quote(sys.executable)} {shlex.quote(str(script_path))} primary"
        provider = ProviderFixture([{"name": "command", "arguments": {"command": command}}])
        release_file = workspace / "qualification-release"
        try:
            with app, provider, GuiToolTurn(app, provider, workspace) as turn:
                turn.submit()
                witness = _wait_for_json_witness(workspace / "qualification-observation.json", timeout=30.0)
                observations["lifecycle_witness"] = witness
                members = capture_lifecycle(witness, host_execution=False)
                observations["captured_members"] = members
                observations["cancel_button_clicked"] = _click_any_ui_button(app, _CANCEL_BUTTON_LABELS, timeout=10.0)
                survivors = _wait_processes_gone(members, timeout=15.0)
                observations["surviving_members"] = survivors
                if survivors:
                    observations["sub_assertions"]["cancelled_process_terminated"] = "failed"
                    raise CaseFailed(f"background process survived GUI cancel: {survivors!r}")
                observations["sub_assertions"]["cancelled_process_terminated"] = "passed"
                _assert_healthy_and_complete(app, observations)
            return "passed", observations, app.streams()
        finally:
            release_file.write_text("release\n", encoding="utf-8")
            app.stop()


def host_execution_lifetime_gui(binding: dict) -> tuple[str, dict, dict]:
    """Drive processes/host-execution-lifetime via protected-GUI approval card and verify cleanup."""
    observations: dict = {"via": "protected_gui_atspi", "sub_assertions": {}}
    app = InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix="pw-proc-hostexec-") as tmp:
        workspace = Path(tmp)
        script_path = workspace / "lifecycle_fixture.py"
        script_path.write_text(LIFECYCLE_SCRIPT, encoding="utf-8")
        command = f"{shlex.quote(sys.executable)} {shlex.quote(str(script_path))} primary"
        provider = ProviderFixture([
            {
                "name": "command",
                "arguments": {"command": command, "capability_request": {"host_execution": True}},
            }
        ])
        release_file = workspace / "qualification-release"
        try:
            with app, provider, GuiToolTurn(app, provider, workspace) as turn:
                turn.submit()
                observations["approval_button_clicked"] = _click_any_ui_button(app, _HOST_APPROVE_LABELS, timeout=15.0)
                witness = _wait_for_json_witness(workspace / "qualification-observation.json", timeout=30.0)
                observations["lifecycle_witness"] = witness
                members = capture_lifecycle(witness, host_execution=True)
                observations["captured_members"] = members
                release_file.write_text("release\n", encoding="utf-8")
                turn.wait(timeout=60.0)
                survivors = _wait_processes_gone(members, timeout=15.0)
                observations["surviving_members"] = survivors
                if survivors:
                    observations["sub_assertions"]["host_execution_reaped"] = "failed"
                    raise CaseFailed(f"host-executed process survived turn lifetime: {survivors!r}")
                observations["sub_assertions"]["host_execution_reaped"] = "passed"
                _assert_healthy_and_complete(app, observations)
            return "passed", observations, app.streams()
        finally:
            release_file.write_text("release\n", encoding="utf-8")
            app.stop()


PROCESSES_GUI_PROBES = {
    ("processes", "terminal-interaction"): terminal_interaction_gui,
    ("processes", "setsid-and-double-fork"): setsid_and_double_fork_gui,
    ("processes", "background-cancel"): background_cancel_gui,
    ("processes", "host-execution-lifetime"): host_execution_lifetime_gui,
}
