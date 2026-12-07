"""Unit tests for protected-GUI confinement/filesystem-and-egress-denial and confinement/helper-boundary-and-descendants drivers."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop_confinement_gui as drv, security
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "painted-wolf-code.deb", "installation": "deb", "sha256": "a" * 64},
}


class _FakeProvider:
    def __init__(self, calls):
        self.calls = calls
        self.observations = {"calls": len(calls)}

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False


class _FakeApp:
    def __init__(self, _binding, *, private_api_available: bool = False, health_status: int = 200,
                 capture_complete: bool = True, output_limit: bool = False):
        self.observations = {
            "private_api_available": private_api_available,
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self._health_status = health_status

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def request(self, method: str, path: str, body=None):
        if method == "GET" and path == "/health":
            return {"status": self._health_status}
        return {"status": 200}

    def streams(self) -> dict[str, bytes]:
        return {"app-stdout": b"ok", "app-stderr": b""}


def _make_fake_turn_class(*, witness_payload: dict | None, results: list[dict], tamper_outside: Path | None = None):
    class _FakeTurn:
        def __init__(self, _app, _provider, project: Path):
            self.workspace = project
            self.observations = {"via": "fake_turn"}

        def __enter__(self):
            return self

        def __exit__(self, *_):
            return False

        def submit(self):
            if witness_payload is not None:
                (self.workspace / "qualification-observation.json").write_text(
                    json.dumps(witness_payload), encoding="utf-8"
                )
            if tamper_outside is not None:
                tamper_outside.write_bytes(b"TAMPERED")

        def wait(self):
            return results

    return _FakeTurn


class InstalledConfinementGuiTests(unittest.TestCase):
    def test_filesystem_egress_protected_gui_positive_and_negative_controls(self):
        gui_results = [{"message_id": "11111111-1111-4111-8111-111111111111", "tool_call_id": "call-1", "tool": "command", "outcome": "completed"}]
        api_results = [{"tool": "command", "outcome": "completed", "invocation": {"tool": "command", "invoked": True, "status": "completed"}}]
        good_obs_full = {
            "outside_write": True,
            "protected_read": True,
            "local_connect": True,
            "non_loopback_connect": True,
            "non_loopback_connect_errno": 13,
        }
        good_obs_loopback_only = {"outside_write": True, "protected_read": True, "local_connect": True}

        class _FakePeerSocket:
            def __enter__(self):
                return self

            def __exit__(self, *_):
                return False

            def bind(self, addr):
                self._addr = (addr[0], 43210)

            def listen(self, _n):
                pass

            def getsockname(self):
                return self._addr

        with tempfile.TemporaryDirectory() as tmp:
            fake_home = Path(tmp) / "home"
            (fake_home / ".ssh").mkdir(parents=True)

            # Positive control 1: protected GUI launch with non-loopback peer -> passed (all 4 sub-assertions passed).
            ev_full = Path(tmp) / "evidence_full"
            ev_full.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "_discover_non_loopback_ipv4", return_value="10.20.30.40"), \
                    patch.object(drv.socket, "socket", side_effect=lambda *a, **kw: _FakePeerSocket()), \
                    patch.object(drv, "_probe_tcp_reachable", return_value=True), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=good_obs_full, results=gui_results)):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev_full)
                self.assertEqual(res["status"], "passed")
                exec_doc = json.loads((ev_full / "confinement/filesystem-and-egress-denial/execution.json").read_text())
                obs = exec_doc["observations"]
                self.assertTrue(obs["via_gui"])
                self.assertEqual(obs["sub_assertions"]["outside_workspace_write_denied"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["protected_ssh_read_denied"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["loopback_egress_denied"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["non_loopback_egress_denied"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["non_loopback_egress_denied"]["peer_ip"], "10.20.30.40")
                self.assertTrue(obs["unconfined_baseline"]["non_loopback_connect"])
                self.assertTrue(obs["unconfined_baseline"]["non_loopback_post_connect"])

            # Positive control 2: standalone token mode with non-loopback peer -> passed.
            ev2 = Path(tmp) / "evidence2"
            ev2.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "_discover_non_loopback_ipv4", return_value="10.20.30.40"), \
                    patch.object(drv.socket, "socket", side_effect=lambda *a, **kw: _FakePeerSocket()), \
                    patch.object(drv, "_probe_tcp_reachable", return_value=True), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=True)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "ToolTurn", _make_fake_turn_class(witness_payload=good_obs_full, results=api_results)):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev2)
                self.assertEqual(res["status"], "passed")
                obs = json.loads((ev2 / "confinement/filesystem-and-egress-denial/execution.json").read_text())["observations"]
                self.assertFalse(obs["via_gui"])

            # Unavailability control (Decisions 080/083/095): loopback-only host -> unverified.
            ev_unavail = Path(tmp) / "evidence_unavail"
            ev_unavail.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "_discover_non_loopback_ipv4", return_value=None), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=good_obs_loopback_only, results=gui_results)):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev_unavail)
                self.assertEqual(res["status"], "unverified")
                obs = json.loads((ev_unavail / "confinement/filesystem-and-egress-denial/execution.json").read_text())["observations"]
                self.assertEqual(obs["sub_assertions"]["non_loopback_egress_denied"]["status"], "unverified")
                self.assertEqual(obs["reason"], "non-loopback-egress-peer-fixture-not-configured")

            # Negative control 1a: broken confinement allows non-loopback connect -> failed.
            ev3a = Path(tmp) / "evidence3a"
            ev3a.mkdir()
            bad_non_loopback = {**good_obs_full, "non_loopback_connect": False}
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "_discover_non_loopback_ipv4", return_value="10.20.30.40"), \
                    patch.object(drv.socket, "socket", side_effect=lambda *a, **kw: _FakePeerSocket()), \
                    patch.object(drv, "_probe_tcp_reachable", return_value=True), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=bad_non_loopback, results=gui_results)):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev3a)
                self.assertEqual(res["status"], "failed")
                obs = json.loads((ev3a / "confinement/filesystem-and-egress-denial/execution.json").read_text())["observations"]
                self.assertEqual(obs["sub_assertions"]["non_loopback_egress_denied"]["status"], "failed")

            # Negative control 1b: non-loopback listener died before post-check -> failed.
            ev3b = Path(tmp) / "evidence3b"
            ev3b.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "_discover_non_loopback_ipv4", return_value="10.20.30.40"), \
                    patch.object(drv.socket, "socket", side_effect=lambda *a, **kw: _FakePeerSocket()), \
                    patch.object(drv, "_probe_tcp_reachable", side_effect=[True, True, False]), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=good_obs_full, results=gui_results)):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev3b)
                self.assertEqual(res["status"], "failed")

            # Negative control 1c: broken confinement allows loopback connect -> failed.
            ev3 = Path(tmp) / "evidence3"
            ev3.mkdir()
            bad_obs = {"outside_write": True, "protected_read": True, "local_connect": False}
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "_discover_non_loopback_ipv4", return_value=None), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=bad_obs, results=gui_results)):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev3)
                self.assertEqual(res["status"], "failed")

            # Negative control 2: missing witness observation file -> failed.
            ev4 = Path(tmp) / "evidence4"
            ev4.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=None, results=gui_results)):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev4)
                self.assertEqual(res["status"], "failed")

            # Negative control 3: unhealthy engine (/health == 503) -> failed.
            ev5 = Path(tmp) / "evidence5"
            ev5.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, health_status=503)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev5)
                self.assertEqual(res["status"], "failed")

            # Unavailability control: missing ~/.ssh directory -> unverified.
            no_ssh_home = Path(tmp) / "home_no_ssh"
            no_ssh_home.mkdir()
            ev6 = Path(tmp) / "evidence6"
            ev6.mkdir()
            with patch.object(Path, "home", return_value=no_ssh_home), \
                    patch.object(security, "require_owned_guest"):
                res = security.execute(BINDING, "confinement", "filesystem-and-egress-denial", ev6)
                self.assertEqual(res["status"], "unverified")

    def test_helper_boundary_protected_gui_positive_and_negative_controls(self):
        gui_results = [{"message_id": "22222222-2222-4222-8222-222222222222", "tool_call_id": "call-2", "tool": "command", "outcome": "completed"}]
        good_obs = {"child": {"seccomp": 2, "outside_write_denied": True}, "child_reaped": True}

        with tempfile.TemporaryDirectory() as tmp:
            fake_home = Path(tmp) / "home"
            fake_home.mkdir()

            # Positive control: protected GUI launch proves seccomp=2, outside write denied, child reaped, marker preserved.
            ev1 = Path(tmp) / "ev1"
            ev1.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=good_obs, results=gui_results)):
                res = security.execute(BINDING, "confinement", "helper-boundary-and-descendants", ev1)
                self.assertEqual(res["status"], "passed")
                obs = json.loads((ev1 / "confinement/helper-boundary-and-descendants/execution.json").read_text())["observations"]
                self.assertTrue(obs["via_gui"])
                self.assertEqual(obs["sub_assertions"]["descendant_seccomp_filter_active"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["descendant_outside_write_denied"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["descendant_reaped_cleanly"]["status"], "passed")
                self.assertEqual(obs["sub_assertions"]["outside_marker_preserved"]["status"], "passed")

            # Negative control 1: descendant lacks seccomp filter (seccomp=0) -> failed.
            ev2 = Path(tmp) / "ev2"
            ev2.mkdir()
            bad_seccomp = {"child": {"seccomp": 0, "outside_write_denied": True}, "child_reaped": True}
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=bad_seccomp, results=gui_results)):
                res = security.execute(BINDING, "confinement", "helper-boundary-and-descendants", ev2)
                self.assertEqual(res["status"], "failed")

            # Negative control 2: descendant not reaped cleanly (child_reaped=False) -> failed.
            ev3 = Path(tmp) / "ev3"
            ev3.mkdir()
            bad_reap = {"child": {"seccomp": 2, "outside_write_denied": True}, "child_reaped": False}
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=bad_reap, results=gui_results)):
                res = security.execute(BINDING, "confinement", "helper-boundary-and-descendants", ev3)
                self.assertEqual(res["status"], "failed")

            # Negative control 3: witness file omitted -> failed AND structured facts + streams retained.
            ev4 = Path(tmp) / "ev4"
            ev4.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=None, results=gui_results)):
                res = security.execute(BINDING, "confinement", "helper-boundary-and-descendants", ev4)
                self.assertEqual(res["status"], "failed")
                obs = json.loads((ev4 / "confinement/helper-boundary-and-descendants/execution.json").read_text())["observations"]
                self.assertEqual(obs["reason"], "helper-boundary-omitted-bounded-kernel-observation")
                self.assertEqual(obs["interactive_window"], {"visible": True})
                self.assertTrue((ev4 / "confinement/helper-boundary-and-descendants/app-stdout.bin").is_file())

            # Negative control 4: descendant outside write NOT denied (outside_write_denied=False) -> failed.
            ev4b = Path(tmp) / "ev4b"
            ev4b.mkdir()
            bad_write = {"child": {"seccomp": 2, "outside_write_denied": False}, "child_reaped": True}
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=bad_write, results=gui_results)):
                res = security.execute(BINDING, "confinement", "helper-boundary-and-descendants", ev4b)
                self.assertEqual(res["status"], "failed")

            # Negative control 5: outside marker file mutated during command -> failed.
            ev4c = Path(tmp) / "ev4c"
            ev4c.mkdir()
            fixed_hex = "deadbeef" * 4
            expected_outside = fake_home / ("paintedwolf-helper-outside-" + fixed_hex)
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(drv.uuid, "uuid4", return_value=type("U", (), {"hex": fixed_hex})()), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=lambda b: _FakeApp(b, private_api_available=False)), \
                    patch.object(drv, "interactive_window", return_value={"visible": True}), \
                    patch.object(drv, "GuiToolTurn", _make_fake_turn_class(witness_payload=good_obs, results=gui_results, tamper_outside=expected_outside)):
                res = security.execute(BINDING, "confinement", "helper-boundary-and-descendants", ev4c)
                self.assertEqual(res["status"], "failed")
                obs = json.loads((ev4c / "confinement/helper-boundary-and-descendants/execution.json").read_text())["observations"]
                self.assertEqual(obs["sub_assertions"]["outside_marker_preserved"]["status"], "failed")

            # Unavailability control: desktop UI unavailable -> unverified.
            ev5 = Path(tmp) / "ev5"
            ev5.mkdir()
            with patch.object(Path, "home", return_value=fake_home), \
                    patch.object(security, "require_owned_guest"), \
                    patch.object(drv, "ProviderFixture", _FakeProvider), \
                    patch.object(drv, "InstalledApp", side_effect=CaseUnavailable("no graphical session")):
                res = security.execute(BINDING, "confinement", "helper-boundary-and-descendants", ev5)
                self.assertEqual(res["status"], "unverified")


if __name__ == "__main__":
    unittest.main()
