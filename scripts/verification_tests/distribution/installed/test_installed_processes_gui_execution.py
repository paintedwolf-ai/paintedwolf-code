"""Unit and broken-app negative-control tests for protected-GUI processes/* drivers."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

from linux_release.installed_cases import desktop_processes_gui as dpg, security
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0"},
}


class _FakeApp:
    def __init__(self, *, health_status: int = 200, capture_complete: bool = True, output_limit: bool = False):
        self._health = health_status
        self.observations = {"capture_complete": capture_complete, "output_limit": output_limit}
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health}

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeProvider:
    def __init__(self, *args, **kwargs):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False


class _FakeTurn:
    def __init__(self, app, provider, workspace: Path, *, on_submit=None):
        self.app = app
        self.provider = provider
        self.workspace = workspace
        self._on_submit = on_submit
        self.observations = {"via": "atspi_ui_adapter"}

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def submit(self):
        if self._on_submit is not None:
            self._on_submit(self.workspace)

    def wait(self, timeout: float = 60.0):
        return [{"tool": "ok"}]


class ProcessesGuiDriverTests(unittest.TestCase):
    # 1. processes/terminal-interaction
    def test_terminal_interaction_gui_passes_and_negative_controls_fail_closed(self):
        good_witness = {
            "input": dpg.TERMINAL_INPUT,
            "stdin_tty": True,
            "stdout_tty": True,
            "no_new_privs": 1,
            "seccomp": 2,
            "effective_capabilities": 0,
        }

        def run_term(witness: dict | None, *, health: int = 200, capture_complete: bool = True):
            app = _FakeApp(health_status=health, capture_complete=capture_complete)

            def on_submit(ws: Path):
                if witness is not None:
                    (ws / "qualification-terminal.json").write_text(json.dumps(witness), encoding="utf-8")

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 10.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", return_value=app),
                mock.patch.object(dpg, "TerminalProvider", _FakeProvider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                return dpg.terminal_interaction_gui(BINDING)

        status, obs, _ = run_term(good_witness)
        self.assertEqual(status, "passed")
        self.assertEqual(obs["sub_assertions"]["pty_confined_roundtrip"], "passed")

        # Negative controls: missing witness, non-TTY, NoNewPrivs=0, unhealthy engine, incomplete capture
        for bad_witness, kwargs in [
            (None, {}),
            ({**good_witness, "stdin_tty": False}, {}),
            ({**good_witness, "no_new_privs": 0}, {}),
            (good_witness, {"health": 500}),
            (good_witness, {"capture_complete": False}),
        ]:
            with self.assertRaises(CaseFailed):
                run_term(bad_witness, **kwargs)

    # 2. processes/setsid-and-double-fork
    def test_setsid_and_double_fork_gui_passes_and_surviving_daemon_fails_closed(self):
        good_witness = {
            "namespace": 4026532200,
            "members": [{"inner_pid": 1, "start_ticks": "10"}, {"inner_pid": 2, "start_ticks": "11"}],
            "first_child_reaped": True,
        }
        captured = [{"pid": 9001, "start_ticks": "10"}, {"pid": 9002, "start_ticks": "11"}]

        def run_setsid(witness: dict, *, survivor: bool = False):
            app = _FakeApp()

            def on_submit(ws: Path):
                (ws / "qualification-observation.json").write_text(json.dumps(witness), encoding="utf-8")

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 10.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", return_value=app),
                mock.patch.object(dpg, "ProviderFixture", _FakeProvider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "capture_lifecycle", return_value=captured),
                mock.patch.object(dpg, "process_state", side_effect=lambda m: "S" if (survivor and m["pid"] == 9002) else None),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                return dpg.setsid_and_double_fork_gui(BINDING)

        status, obs, _ = run_setsid(good_witness, survivor=False)
        self.assertEqual(status, "passed")
        self.assertEqual(obs["sub_assertions"]["setsid_descendants_reaped"], "passed")

        # Broken-app negative control: setsid daemon survives turn completion -> CaseFailed
        with self.assertRaises(CaseFailed):
            run_setsid(good_witness, survivor=True)

        # Broken-app negative control: first child not reaped -> CaseFailed
        with self.assertRaises(CaseFailed):
            run_setsid({**good_witness, "first_child_reaped": False}, survivor=False)

    # 3. processes/background-cancel
    def test_background_cancel_gui_passes_fails_on_survivor_and_unverified_without_cancel_button(self):
        witness = {"namespace": 4026532200, "members": [{"inner_pid": 1, "start_ticks": "10"}], "first_child_reaped": True}
        captured = [{"pid": 9100, "start_ticks": "10"}]

        def run_cancel(*, click_ok: bool = True, survivor: bool = False):
            app = _FakeApp()

            def on_submit(ws: Path):
                (ws / "qualification-observation.json").write_text(json.dumps(witness), encoding="utf-8")

            class _FakeUI:
                def __init__(self, a):
                    pass

                def __enter__(self):
                    return self

                def __exit__(self, *args):
                    return False

                def click(self, label: str):
                    if click_ok and label == "Stop":
                        return
                    raise CaseUnavailable("absent")

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 10.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", return_value=app),
                mock.patch.object(dpg, "ProviderFixture", _FakeProvider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "DesktopUI", _FakeUI),
                mock.patch.object(dpg, "capture_lifecycle", return_value=captured),
                mock.patch.object(dpg, "process_state", return_value="S" if survivor else None),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                return dpg.background_cancel_gui(BINDING)

        status, obs, _ = run_cancel(click_ok=True, survivor=False)
        self.assertEqual(status, "passed")
        self.assertEqual(obs["cancel_button_clicked"], "Stop")

        with self.assertRaises(CaseFailed):
            run_cancel(click_ok=True, survivor=True)

        with self.assertRaises(CaseUnavailable):
            run_cancel(click_ok=False, survivor=False)

    # 4. processes/host-execution-lifetime
    def test_host_execution_lifetime_gui_passes_fails_on_survivor_and_unverified_without_approval(self):
        witness = {"namespace": 4026531836, "members": [{"inner_pid": 9200, "start_ticks": "10"}], "first_child_reaped": True}
        captured = [{"pid": 9200, "start_ticks": "10"}]

        def run_host(*, approve_ok: bool = True, survivor: bool = False):
            app = _FakeApp()

            def on_submit(ws: Path):
                (ws / "qualification-observation.json").write_text(json.dumps(witness), encoding="utf-8")

            class _FakeUI:
                def __init__(self, a):
                    pass

                def __enter__(self):
                    return self

                def __exit__(self, *args):
                    return False

                def click(self, label: str):
                    if approve_ok and label == "Approve":
                        return
                    raise CaseUnavailable("absent")

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 10.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", return_value=app),
                mock.patch.object(dpg, "ProviderFixture", _FakeProvider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "DesktopUI", _FakeUI),
                mock.patch.object(dpg, "capture_lifecycle", return_value=captured),
                mock.patch.object(dpg, "process_state", return_value="S" if survivor else None),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                return dpg.host_execution_lifetime_gui(BINDING)

        status, obs, _ = run_host(approve_ok=True, survivor=False)
        self.assertEqual(status, "passed")
        self.assertEqual(obs["approval_button_clicked"], "Approve")

        with self.assertRaises(CaseFailed):
            run_host(approve_ok=True, survivor=True)

        with self.assertRaises(CaseUnavailable):
            run_host(approve_ok=False, survivor=False)

    def test_security_probes_table_routes_all_four_processes_cases(self):
        for key, fn in dpg.PROCESSES_GUI_PROBES.items():
            self.assertIs(security.PROBES[key], fn)
