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
    """Mirrors real InstalledApp: capture_complete is ONLY populated inside stop() / __exit__."""

    def __init__(
        self,
        *,
        health_status: int = 200,
        capture_complete: bool = True,
        output_limit: bool = False,
        private_api_available: bool = False,
    ):
        self._health = health_status
        self._capture_complete_on_stop = capture_complete
        self._output_limit_on_stop = output_limit
        self.observations = {
            "private_api_available": private_api_available,
            "engine_identity": {"pid": 7777, "parent_pid": 7000, "start_time_ticks": 12345},
        }
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, *args):
        self.stop()
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health}

    def stop(self) -> None:
        self.stopped = True
        self.observations["capture_complete"] = self._capture_complete_on_stop
        self.observations["output_limit"] = self._output_limit_on_stop

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeProvider:
    @classmethod
    def gui(cls, calls):
        return cls(calls)

    def __init__(self, calls=None, *args, **kwargs):
        self.calls = calls or []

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
        self.session_id = "11111111-1111-4111-8111-111111111111"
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


class _FakeSleeper:
    def __init__(self, *, alive: bool = True):
        self.pid = 8888
        self._alive = alive

    def poll(self):
        return None if self._alive else 0

    def wait(self, timeout: float = 5):
        return 0

    def kill(self):
        self._alive = False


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
        all_four_invocations = [
            {"tool": name, "outcome": "completed", "tool_call_id": f"c-{i}"}
            for i, name in enumerate(dpg.TERMINAL_TOOLS)
        ]
        missing_close_invocations = all_four_invocations[:-1]

        observed = {"rows": all_four_invocations, "error": None}
        events: list[str] = []

        class FixtureProvider(_FakeProvider):
            def observed_lifecycle(self, rows):
                if observed["error"] is not None:
                    raise observed["error"]
                return rows == observed["rows"]

        class ApiTurn(_FakeTurn):
            def results(self):
                events.append("results")
                return list(all_four_invocations)

        def run_term(
            witness: dict | None,
            *,
            invocations_rows=None,
            health: int = 200,
            capture_complete: bool = True,
            private_api: bool = False,
            expected_rows=None,
            observation_error=None,
        ):
            app = _FakeApp(health_status=health, capture_complete=capture_complete, private_api_available=private_api)
            observed.update(rows=all_four_invocations if expected_rows is None else expected_rows,
                            error=observation_error)
            events.clear()

            def on_submit(ws: Path):
                if witness is not None:
                    (ws / "qualification-terminal.json").write_text(json.dumps(witness), encoding="utf-8")

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 5.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", return_value=app),
                mock.patch.object(dpg, "interactive_window", return_value={"visible": True}),
                mock.patch.object(dpg, "TerminalProvider", FixtureProvider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "ToolTurn", side_effect=lambda a, p, w: ApiTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "wait_settled", side_effect=lambda *a: events.append("settled")),
                mock.patch.object(dpg, "observe_invocations", return_value=all_four_invocations if invocations_rows is None else invocations_rows),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                try:
                    return dpg.terminal_interaction_gui(BINDING)
                finally:
                    # The private API turn is read only after the engine settles;
                    # the GUI path reads the profile and never the API turn.
                    self.assertEqual(events, ["settled", "results"] if private_api else [])

        status, obs, _ = run_term(good_witness)
        self.assertEqual(status, "passed")
        self.assertEqual(obs["sub_assertions"]["pty_confined_roundtrip"], "passed")
        self.assertEqual(obs["sub_assertions"]["terminal_close_completed"], "passed")

        # Incomplete evidence and failed terminal operations must be rejected.
        for bad_witness, kwargs in [
            (None, {}),
            ({**good_witness, "stdin_tty": False}, {}),
            ({**good_witness, "no_new_privs": 0}, {}),
            (good_witness, {"invocations_rows": missing_close_invocations}),
            (good_witness, {"invocations_rows": [dict(all_four_invocations[0], outcome="rejected")]}),
            (good_witness, {"health": 500}),
            (good_witness, {"capture_complete": False}),
            (good_witness, {"observation_error": ValueError("foreign row")}),
            (good_witness, {"private_api": True, "expected_rows": missing_close_invocations}),
        ]:
            with self.assertRaises(CaseFailed):
                run_term(bad_witness, **kwargs)
        status, obs, _ = run_term(good_witness, private_api=True)
        self.assertEqual((status, obs["via_gui"], obs["tool_result_count"]), ("passed", False, 4))

    # 2. processes/setsid-and-double-fork (BOTH normal AND engine_sigkill + unrelated survival)
    def test_setsid_and_double_fork_gui_passes_and_negative_controls_fail_closed(self):
        good_witness = {
            "namespace": 4026532200,
            "members": [{"inner_pid": 1, "start_ticks": "10"}, {"inner_pid": 2, "start_ticks": "11"}],
            "first_child_reaped": True,
        }
        captured = [{"pid": 9001, "start_ticks": "10"}, {"pid": 9002, "start_ticks": "11"}]
        outside_id = {"pid": 8888, "parent_pid": 1, "start_time_ticks": 555}

        def run_setsid(witness: dict, *, survivor_phase: str | None = None, unrelated_alive: bool = True):
            phase_idx = {"n": 0}
            killed = []
            cleaned = []

            def make_app(_b):
                return _FakeApp()

            def on_submit(ws: Path):
                (ws / "qualification-observation.json").write_text(json.dumps(witness), encoding="utf-8")

            def fake_kill(identity):
                killed.append(identity)
                return {"identity": identity, "signal": "SIGKILL", "exit_observed": True}

            def fake_state(m):
                cur = "normal" if phase_idx["n"] == 1 else "sigkill"
                if survivor_phase == cur and m["pid"] == 9002:
                    return "S"
                return None

            def fake_spawn():
                phase_idx["n"] += 1
                return _FakeSleeper(alive=unrelated_alive), outside_id

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 5.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", side_effect=make_app),
                mock.patch.object(dpg, "interactive_window", return_value={"visible": True}),
                mock.patch.object(dpg, "ProviderFixture", _FakeProvider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "capture_lifecycle", return_value=captured),
                mock.patch.object(dpg, "cleanup_lifecycle", side_effect=lambda rows: cleaned.append(list(rows))),
                mock.patch.object(dpg, "kill_engine", side_effect=fake_kill),
                mock.patch.object(dpg, "_spawn_unrelated_sleeper", side_effect=fake_spawn),
                mock.patch.object(dpg, "process_identity", return_value=outside_id),
                mock.patch.object(dpg, "process_state", side_effect=fake_state),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                res = dpg.setsid_and_double_fork_gui(BINDING)
                return res, killed, cleaned

        (status, obs, _), killed, cleaned = run_setsid(good_witness)
        self.assertEqual(status, "passed")
        self.assertEqual(len(killed), 1)
        self.assertEqual(len(cleaned), 2)
        self.assertEqual(obs["sub_assertions"]["setsid_descendants_reaped_normal"], "passed")
        self.assertEqual(obs["sub_assertions"]["setsid_descendants_reaped_sigkill"], "passed")

        # Broken-app negative controls: normal survivor, sigkill survivor, unrelated killed, first child not reaped
        with self.assertRaises(CaseFailed):
            run_setsid(good_witness, survivor_phase="normal")
        with self.assertRaises(CaseFailed):
            run_setsid(good_witness, survivor_phase="sigkill")
        with self.assertRaises(CaseFailed):
            run_setsid(good_witness, unrelated_alive=False)
        with self.assertRaises(CaseFailed):
            run_setsid({**good_witness, "first_child_reaped": False})

    # 3. processes/background-cancel
    def test_background_cancel_gui_launches_background_and_cleans_up(self):
        witness = {"namespace": 4026532200, "members": [{"inner_pid": 1, "start_ticks": "10"}], "first_child_reaped": True}
        captured = [{"pid": 9100, "start_ticks": "10"}]

        def run_cancel(*, click_ok: bool = True, survivor: bool = False):
            app = _FakeApp()
            seen_calls = []
            cleaned = []

            def make_provider(calls):
                seen_calls.extend(calls)
                return _FakeProvider(calls)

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
                    if click_ok and label == "Stop response":
                        return
                    raise CaseUnavailable("absent")

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 5.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", return_value=app),
                mock.patch.object(dpg, "interactive_window", return_value={"visible": True}),
                mock.patch.object(dpg, "ProviderFixture", side_effect=make_provider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "DesktopUI", _FakeUI),
                mock.patch.object(dpg, "capture_lifecycle", return_value=captured),
                mock.patch.object(dpg, "cleanup_lifecycle", side_effect=lambda rows: cleaned.append(list(rows))),
                mock.patch.object(dpg, "process_state", return_value="S" if survivor else None),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                return dpg.background_cancel_gui(BINDING), seen_calls, cleaned

        (status, obs, _), seen_calls, cleaned = run_cancel(click_ok=True, survivor=False)
        self.assertEqual(status, "passed")
        self.assertEqual(obs["cancel_button_clicked"], "Stop response")
        self.assertEqual(set(seen_calls[0]["arguments"]), {"command"})
        self.assertNotIn("background", seen_calls[0]["arguments"])
        self.assertNotIn("wait_ms", seen_calls[0]["arguments"])
        self.assertEqual(len(cleaned), 1)

        with self.assertRaises(CaseFailed):
            run_cancel(click_ok=True, survivor=True)

        with self.assertRaises(CaseUnavailable):
            run_cancel(click_ok=False, survivor=False)

    # 4. processes/host-execution-lifetime (BOTH normal AND engine_sigkill)
    def test_host_execution_lifetime_gui_passes_fails_on_survivor_and_unverified_without_approval(self):
        witness = {
            "namespace": 4026531836,
            "members": [{"inner_pid": 9200, "start_ticks": "10"}, {"inner_pid": 9201, "start_ticks": "11"}],
            "first_child_reaped": True,
        }
        captured = [{"pid": 9200, "start_ticks": "10"}, {"pid": 9201, "start_ticks": "11"}]
        outside_id = {"pid": 8888, "parent_pid": 1, "start_time_ticks": 555}

        def run_host(*, approve_ok: bool = True, survivor: bool = False):
            def on_submit(ws: Path):
                (ws / "qualification-observation.json").write_text(json.dumps(witness), encoding="utf-8")

            def approve(_turn, arguments):
                self.assertEqual(arguments.get("capability_request"), {"host_execution": True})
                self.assertIn("-I -c", arguments.get("command", ""))
                if not approve_ok:
                    raise CaseUnavailable("absent")
                return {"status": "approved", "via": "atspi_ui"}

            clock = {"t": 0.0}

            def fast_mono():
                clock["t"] += 5.0
                return clock["t"]

            with (
                mock.patch.object(dpg, "InstalledApp", side_effect=lambda _b: _FakeApp()),
                mock.patch.object(dpg, "interactive_window", return_value={"visible": True}),
                mock.patch.object(dpg, "ProviderFixture", _FakeProvider),
                mock.patch.object(dpg, "GuiToolTurn", side_effect=lambda a, p, w: _FakeTurn(a, p, w, on_submit=on_submit)),
                mock.patch.object(dpg, "approve_gui_host_once", side_effect=approve),
                mock.patch.object(dpg, "capture_lifecycle", return_value=captured),
                mock.patch.object(dpg, "cleanup_lifecycle"),
                mock.patch.object(dpg, "kill_engine", return_value={"signal": "SIGKILL", "exit_observed": True}),
                mock.patch.object(dpg, "_spawn_unrelated_sleeper", side_effect=lambda: (_FakeSleeper(), outside_id)),
                mock.patch.object(dpg, "process_identity", return_value=outside_id),
                mock.patch.object(dpg, "process_state", return_value="S" if survivor else None),
                mock.patch.object(dpg.time, "sleep", return_value=None),
                mock.patch.object(dpg.time, "monotonic", side_effect=fast_mono),
            ):
                return dpg.host_execution_lifetime_gui(BINDING)

        status, obs, _ = run_host(approve_ok=True, survivor=False)
        self.assertEqual(status, "passed")
        self.assertEqual(obs["normal"]["host_execution_approval"], {"status": "approved", "via": "atspi_ui"})
        self.assertEqual(obs["sub_assertions"]["host_execution_reaped_normal"], "passed")
        self.assertEqual(obs["sub_assertions"]["host_execution_reaped_sigkill"], "passed")

        with self.assertRaises(CaseFailed):
            run_host(approve_ok=True, survivor=True)

        with self.assertRaises(CaseUnavailable):
            run_host(approve_ok=False, survivor=False)

    def test_security_probes_table_routes_all_four_processes_cases(self):
        for key, fn in dpg.PROCESSES_GUI_PROBES.items():
            self.assertIs(security.PROBES[key], fn)
