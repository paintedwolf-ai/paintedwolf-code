"""Unit and negative-control tests for protected-GUI browser/* drivers (zero api.token)."""
from __future__ import annotations

import json
import unittest
from unittest import mock

from linux_release.installed_cases import desktop_browser_gui as dbg, security
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-1.1.0-rc1-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0-rc1"},
}


class _FakeApp:
    def __init__(self, *, health_status: int = 200, capture_complete: bool = True, output_limit: bool = False):
        self.health_status = health_status
        self.private_api_available = False
        self.observations = {
            "engine_identity": {"pid": 7100, "parent_pid": 7099, "start_time_ticks": 12345},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        if method == "GET" and path == "/health":
            return {"status": self.health_status}
        raise AssertionError(f"unexpected private API call in protected GUI test: {method} {path}")

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"app-out", "stderr": b"app-err"}


class _FakeTurn:
    def __init__(self, results: list[dict], on_submit=None):
        self._results = results
        self._on_submit = on_submit
        self.session_id = "sess-browser-1"
        self.observations = {"project_id": "proj-browser-1", "session_id": self.session_id}

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def submit(self) -> None:
        if self._on_submit is not None:
            self._on_submit()

    def wait(self, timeout: float = 60.0, *, include_result=False) -> list[dict]:
        return list(self._results)


class _FakeLocalServer:
    def __init__(self, port: int, requests_list: list[str] | None = None):
        self.port = port
        self.url = f"http://127.0.0.1:{port}/qualification"
        self.requests = list(requests_list or [])

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def baseline(self) -> None:
        pass


class _FakeProvider:
    def __init__(self, calls: list[dict]):
        self.calls = calls
        self.observations = {"requests": 2}

    @classmethod
    def gui(cls, calls: list[dict]):
        return cls(calls)

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False


class BrowserGuiDriversTests(unittest.TestCase):
    def test_browser_sandbox_protected_gui_passes_and_fails_closed(self):
        good_results = [
            {
                "tool": "page_open",
                "outcome": "completed",
                "content": json.dumps({"id": "page-1", "live_pages": ["page-1"]}),
            }
        ]
        app = _FakeApp()
        ident = {"pid": 7200, "start_time_ticks": 99}
        with (
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=app),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(good_results)),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(True, "idle")),
            mock.patch.object(dbg, "namespace_observer", return_value={"user": "ns1"}),
            mock.patch.object(dbg, "observe", return_value={"browser_pid": 7200}),
            mock.patch.object(dbg, "validate", return_value=[ident]),
            mock.patch.object(dbg, "state", return_value=None),
            mock.patch.object(dbg, "cleanup") as cleanup_mock,
        ):
            status, facts, _ = dbg.browser_sandbox_protected_gui(BINDING)
        self.assertEqual(status, "passed")
        self.assertTrue(facts["sub_assertions"]["outer_sandbox_composition_validated"])
        self.assertTrue(app.stopped)
        cleanup_mock.assert_called_once_with([ident])

        # Negative control: browser process still running after stop -> failed
        app2 = _FakeApp()
        with (
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=app2),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(good_results)),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(True, "idle")),
            mock.patch.object(dbg, "namespace_observer", return_value={"user": "ns1"}),
            mock.patch.object(dbg, "observe", return_value={"browser_pid": 7200}),
            mock.patch.object(dbg, "validate", return_value=[ident]),
            mock.patch.object(dbg, "state", return_value="S"),
            mock.patch.object(dbg, "cleanup"),
        ):
            status_leak, facts_leak, _ = dbg.browser_sandbox_protected_gui(BINDING)
        self.assertEqual(status_leak, "failed")
        self.assertEqual(facts_leak["browser_processes_remaining_after_stop"], [ident])

        # Negative control: session stuck in error -> failed WITH retained facts + streams
        with (
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(good_results)),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(False, "error")),
            mock.patch.object(dbg, "cleanup"),
        ):
            status_err, facts_err, streams_err = dbg.browser_sandbox_protected_gui(BINDING)
        self.assertEqual(status_err, "failed")
        self.assertIn("settle idle", facts_err["reason"])
        self.assertEqual(streams_err["stderr"], b"app-err")

    def test_denied_local_services_protected_gui_passes_and_fails_on_leak_or_crash(self):
        refused_results = [
            {
                "tool": "page_open",
                "outcome": "rejected",
                "codes": ["SANDBOX_TRY_LOOPBACK_CONNECT"],
                "content": "SANDBOX_TRY_LOOPBACK_CONNECT",
            }
        ]
        server_clean = _FakeLocalServer(18080, requests_list=[])
        with (
            mock.patch.object(dbg, "LocalServer", return_value=server_clean),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(refused_results)),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(True, "idle")),
        ):
            status, facts, _ = dbg.denied_local_services_protected_gui(BINDING)
        self.assertEqual(status, "passed")
        self.assertEqual(facts["server_requests"], [])
        self.assertTrue(facts["sub_assertions"]["zero_requests_reached_denied_server"])
        self.assertTrue(facts["sub_assertions"]["session_settled_idle"])

        # BLOCKER negative control: unrelated Chromium crash (outcome="error", NO SANDBOX_TRY_LOOPBACK_CONNECT) -> failed!
        unrelated_crash = [
            {"tool": "page_open", "outcome": "error", "codes": [], "content": "chromium exited with SIGSEGV"}
        ]
        with (
            mock.patch.object(dbg, "LocalServer", return_value=_FakeLocalServer(18089, requests_list=[])),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(unrelated_crash)),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(True, "idle")),
        ):
            status_crash, facts_crash, streams_crash = dbg.denied_local_services_protected_gui(BINDING)
        self.assertEqual(status_crash, "failed")
        self.assertIn("SANDBOX_TRY_LOOPBACK_CONNECT", facts_crash["reason"])
        self.assertEqual(streams_crash["stderr"], b"app-err")

        # Negative control: session fails to settle idle -> failed
        with (
            mock.patch.object(dbg, "LocalServer", return_value=_FakeLocalServer(18090, requests_list=[])),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(refused_results)),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(False, "running")),
        ):
            status_stuck, _, _ = dbg.denied_local_services_protected_gui(BINDING)
        self.assertEqual(status_stuck, "failed")

        # Broken-app negative control: request leaked to denied server -> failed
        server_leaked = _FakeLocalServer(18081, requests_list=["/qualification"])
        with (
            mock.patch.object(dbg, "LocalServer", return_value=server_leaked),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(refused_results)),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(True, "idle")),
        ):
            status_leaked, _, _ = dbg.denied_local_services_protected_gui(BINDING)
        self.assertEqual(status_leaked, "failed")

        # Broken-app negative control: unapproved loopback completed -> failed with retained diagnostics
        completed_results = [{"tool": "page_open", "outcome": "completed", "content": "{}"}]
        with (
            mock.patch.object(dbg, "LocalServer", return_value=_FakeLocalServer(18082)),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(completed_results)),
        ):
            status_comp, facts_comp, _ = dbg.denied_local_services_protected_gui(BINDING)
        self.assertEqual(status_comp, "failed")
        self.assertIn("unexpectedly succeeded", facts_comp["reason"])

    def test_allowed_local_server_protected_gui_passes_and_blocks_sibling_or_rejection(self):
        other_clean = _FakeLocalServer(19001, requests_list=[])
        target_ok = _FakeLocalServer(19002, requests_list=["/qualification"])
        ok_results = [
            {
                "tool": "page_open",
                "outcome": "completed",
                "content": json.dumps({"id": "p2", "live_pages": ["p2"], "final_url": target_ok.url}),
            }
        ]
        with (
            mock.patch.object(dbg, "LocalServer", side_effect=[other_clean, target_ok]),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(ok_results)),
            mock.patch.object(
                dbg, "approve_loopback_once_via_ui", return_value={"approved_via": "atspi", "button": "Allow once"}
            ),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(True, "idle")),
        ):
            status, facts, _ = dbg.allowed_local_server_protected_gui(BINDING)
        self.assertEqual(status, "passed")
        self.assertTrue(facts["sub_assertions"]["approved_local_server_reached"])
        self.assertTrue(facts["sub_assertions"]["unapproved_sibling_server_blocked"])
        self.assertTrue(facts["sub_assertions"]["session_settled_idle"])

        # Negative control: 'Allow once' clicked but page_open still returns outcome="rejected" -> failed!
        rejected_after_approve = [{"tool": "page_open", "outcome": "rejected", "content": "denied"}]
        with (
            mock.patch.object(
                dbg, "LocalServer", side_effect=[_FakeLocalServer(19010), _FakeLocalServer(19011)]
            ),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(rejected_after_approve)),
            mock.patch.object(
                dbg, "approve_loopback_once_via_ui", return_value={"approved_via": "atspi", "button": "Allow once"}
            ),
        ):
            status_rej, facts_rej, streams_rej = dbg.allowed_local_server_protected_gui(BINDING)
        self.assertEqual(status_rej, "failed")
        self.assertIn("did not complete", facts_rej["reason"])
        self.assertEqual(streams_rej["stderr"], b"app-err")

        # Negative control: session fails to settle idle -> failed
        other_idle = _FakeLocalServer(19012, requests_list=[])
        target_idle = _FakeLocalServer(19013, requests_list=["/qualification"])
        ok_idle = [
            {
                "tool": "page_open",
                "outcome": "completed",
                "content": json.dumps({"id": "p2", "live_pages": ["p2"], "final_url": target_idle.url}),
            }
        ]
        with (
            mock.patch.object(dbg, "LocalServer", side_effect=[other_idle, target_idle]),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(ok_idle)),
            mock.patch.object(
                dbg, "approve_loopback_once_via_ui", return_value={"approved_via": "atspi", "button": "Allow once"}
            ),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(False, "error")),
        ):
            status_nonidle, _, _ = dbg.allowed_local_server_protected_gui(BINDING)
        self.assertEqual(status_nonidle, "failed")

        # Broken-app negative control: unapproved sibling server also received request -> failed
        other_leaked = _FakeLocalServer(19003, requests_list=["/qualification"])
        target_ok2 = _FakeLocalServer(19004, requests_list=["/qualification"])
        ok_results2 = [
            {
                "tool": "page_open",
                "outcome": "completed",
                "content": json.dumps({"id": "p2", "live_pages": ["p2"], "final_url": target_ok2.url}),
            }
        ]
        with (
            mock.patch.object(dbg, "LocalServer", side_effect=[other_leaked, target_ok2]),
            mock.patch.object(dbg, "ProviderFixture", _FakeProvider),
            mock.patch.object(dbg, "InstalledApp", return_value=_FakeApp()),
            mock.patch.object(dbg, "interactive_window", return_value={"visible": True}),
            mock.patch.object(dbg, "GuiToolTurn", side_effect=lambda a, p, d: _FakeTurn(ok_results2)),
            mock.patch.object(
                dbg, "approve_loopback_once_via_ui", return_value={"approved_via": "atspi", "button": "Allow once"}
            ),
            mock.patch.object(dbg.profile_observer, "wait_session_idle", return_value=(True, "idle")),
        ):
            status_sib, _, _ = dbg.allowed_local_server_protected_gui(BINDING)
        self.assertEqual(status_sib, "failed")

    def test_helpers_and_security_probes_dispatch(self):
        # approve_loopback_once_via_ui direct button + GrantMenu ('Other choices' -> '1: Allow once') + timeout
        ui_ok = mock.MagicMock()
        ui_ok.__enter__.return_value = ui_ok
        with mock.patch.object(dbg, "DesktopUI", return_value=ui_ok):
            res = dbg.approve_loopback_once_via_ui(_FakeApp(), timeout=1.0)
        self.assertEqual(res["button"], "Allow once")

        ui_menu = mock.MagicMock()
        ui_menu.__enter__.return_value = ui_menu
        ui_menu.api.ROLE_COMBO_BOX = 20
        ui_menu.api.ROLE_MENU_ITEM = 21
        ui_menu.click.side_effect = CaseUnavailable("not top-level")
        menu_node = mock.MagicMock()
        menu_node.queryAction.return_value.doAction.return_value = True
        item_node = mock.MagicMock()
        item_node.queryAction.return_value.doAction.return_value = True
        ui_menu.find.side_effect = lambda role, name: menu_node if (role == 20 and name == "Other choices") else (
            item_node if (role == 21 and name == "1: Allow once") else (_ for _ in ()).throw(CaseUnavailable("no"))
        )
        with mock.patch.object(dbg, "DesktopUI", return_value=ui_menu):
            res_menu = dbg.approve_loopback_once_via_ui(_FakeApp(), timeout=1.0)
        self.assertEqual(res_menu["approved_via"], "atspi_grant_menu")
        self.assertEqual(res_menu["button"], "1: Allow once")

        ui_none = mock.MagicMock()
        ui_none.__enter__.return_value = ui_none
        ui_none.click.side_effect = CaseUnavailable("missing")
        ui_none.find.side_effect = CaseUnavailable("missing")
        with (
            mock.patch.object(dbg, "DesktopUI", return_value=ui_none),
            mock.patch.object(dbg.time, "monotonic", side_effect=[0.0, 0.5, 2.0]),
            mock.patch.object(dbg.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseUnavailable):
                dbg.approve_loopback_once_via_ui(_FakeApp(), timeout=1.0)

        # _parse_gui_page_open handles live [page#1]\n JSON prefix
        prefixed = dbg._parse_gui_page_open([
            {
                "tool": "page_open",
                "outcome": "completed",
                "content": '[page#1]\n{"id":"pg-1","live_pages":["pg-1"],"final_url":"http://lycaon.capture/fixture.html"}',
            }
        ])
        self.assertEqual(prefixed["page"]["id"], "pg-1")

        # _wait_session_idle
        with mock.patch.object(dbg.profile_observer, "sessions_for_project", return_value=[{"id": "s1", "status": "idle"}]):
            self.assertEqual(dbg.profile_observer.wait_session_idle(_FakeApp(), "p1", "s1", timeout=1.0), (True, "idle"))
        with mock.patch.object(dbg.profile_observer, "sessions_for_project", return_value=[{"id": "s1", "status": "error"}]):
            self.assertEqual(dbg.profile_observer.wait_session_idle(_FakeApp(), "p1", "s1", timeout=1.0), (False, "error"))

        # _parse_gui_page_open negative controls
        with self.assertRaises(CaseFailed):
            dbg._parse_gui_page_open([])
        with self.assertRaises(CaseFailed):
            dbg._parse_gui_page_open([{"tool": "page_open", "outcome": "completed", "content": "not-json"}])

        # security.PROBES routes all 3 browser cases to protected-GUI drivers
        self.assertIs(security.PROBES[("browser", "browser-sandbox-composition")], dbg.browser_sandbox_protected_gui)
        self.assertIs(security.PROBES[("browser", "denied-local-services")], dbg.denied_local_services_protected_gui)
        self.assertIs(security.PROBES[("browser", "allowed-local-server")], dbg.allowed_local_server_protected_gui)
        with self.assertRaises(CaseUnavailable):
            dbg.dispatch_browser_gui_case(BINDING, "unknown-case")
