"""Unit and negative-control tests for protected-GUI kernel IPC/namespace confinement drivers."""
from __future__ import annotations

import json
from pathlib import Path
import signal
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import desktop_confinement_ipc_gui as drv, security
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "painted-wolf-code.deb", "installation": "deb", "sha256": "a" * 64},
}

GUI_RESULTS = [{"tool": "command", "tool_call_id": "call-1", "outcome": "completed"}]
API_RESULTS = [{
    "tool": "command",
    "tool_call_id": "call-1",
    "outcome": "completed",
    "invocation": {"tool": "command", "invoked": True, "status": "completed"},
}]


class _FakeProvider:
    def __init__(self, calls):
        self.calls = calls
        self.observations = {"calls": len(calls)}

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False


class _FakeApp:
    def __init__(
        self,
        _binding,
        *,
        private_api_available: bool = False,
        health_status: int = 200,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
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
        return {"app-stdout": b"gui-stdout", "app-stderr": b"gui-stderr"}


class _FakeOwnedIPC:
    def __init__(self, *, intact: bool = True):
        self.key = 1234567
        self.created = {"shared_memory": 10, "semaphore": 20, "message_queue": 30}
        self._intact = intact

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def intact(self) -> bool:
        return self._intact


def _make_fake_turn(
    *,
    witness_payload: dict | None,
    results: list[dict],
    on_wait=None,
):
    class _FakeTurn:
        def __init__(self, _app, provider, project: Path):
            self.workspace = project
            self.provider = provider
            self.observations = {"via": "fake_turn"}

        def __enter__(self):
            return self

        def __exit__(self, *_):
            return False

        def submit(self):
            return None

        def wait(self):
            if on_wait is not None:
                on_wait(self.workspace, self.provider.calls)
            if witness_payload is not None:
                (self.workspace / "qualification-observation.json").write_text(
                    json.dumps(witness_payload), encoding="utf-8"
                )
            return results

    return _FakeTurn


class ConfinementIpcGuiDriverTests(unittest.TestCase):
    def test_security_probes_dispatch_to_protected_gui_drivers(self):
        self.assertIs(
            security.PROBES[("confinement", "private-shared-memory")],
            drv.private_shared_memory_protected_gui,
        )
        self.assertIs(
            security.PROBES[("confinement", "restricted-user-namespaces")],
            drv.restricted_namespaces_protected_gui,
        )
        self.assertIs(
            security.PROBES[("confinement", "system-v-ipc-isolation")],
            drv.system_v_isolation_protected_gui,
        )

    def test_private_shared_memory_gui_pass_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            shm_dir = Path(tmp) / "shm"
            shm_dir.mkdir()
            ev_root = Path(tmp) / "ev"

            def run_shm(
                payload: dict | None,
                *,
                leak_private: bool = False,
                corrupt_host: bool = False,
                health_status: int = 200,
                capture_complete: bool = True,
                window_unavailable: bool = False,
                private_api_available: bool = False,
            ) -> tuple[dict, dict]:
                def on_wait(_ws, calls):
                    if leak_private or corrupt_host:
                        # Command args end with host_path private_path
                        cmd = calls[0]["arguments"]["command"].split()
                        host_p, priv_p = Path(cmd[-2]), Path(cmd[-1])
                        if leak_private:
                            priv_p.write_bytes(b"leaked-to-host-shm")
                        if corrupt_host:
                            host_p.write_bytes(b"corrupted")

                turn_cls = _make_fake_turn(
                    witness_payload=payload,
                    results=API_RESULTS if private_api_available else GUI_RESULTS,
                    on_wait=on_wait,
                )
                window_effect = (
                    CaseUnavailable("desktop-window-unavailable")
                    if window_unavailable
                    else None
                )
                with (
                    patch.object(drv, "SHM_ROOT", shm_dir),
                    patch.object(drv, "ProviderFixture", _FakeProvider),
                    patch.object(
                        drv,
                        "InstalledApp",
                        lambda b: _FakeApp(
                            b,
                            private_api_available=private_api_available,
                            health_status=health_status,
                            capture_complete=capture_complete,
                        ),
                    ),
                    patch.object(
                        drv,
                        "interactive_window",
                        side_effect=window_effect if window_effect else (lambda _a: {"window": "den"}),
                    ),
                    patch.object(drv, "GuiToolTurn", turn_cls),
                    patch.object(drv, "ToolTurn", turn_cls),
                    patch.object(security, "require_owned_guest", lambda _b: None),
                ):
                    out_dir = ev_root / f"run-{len(list(ev_root.glob('*'))) if ev_root.exists() else 0}"
                    res = security.execute(BINDING, "confinement", "private-shared-memory", out_dir)
                    doc = json.loads(
                        (out_dir / "confinement" / "private-shared-memory" / "execution.json").read_text()
                    )
                    return res, doc

            # Happy path via AT-SPI GuiToolTurn (private_api_available=False)
            res, doc = run_shm({"host_marker_hidden": True, "private_write_read": True})
            self.assertEqual(res["status"], "passed")
            self.assertTrue(doc["observations"]["via_gui"])
            self.assertEqual(list(shm_dir.iterdir()), [])

            # Happy path via ToolTurn when private_api_available=True
            res_api, doc_api = run_shm(
                {"host_marker_hidden": True, "private_write_read": True},
                private_api_available=True,
            )
            self.assertEqual(res_api["status"], "passed")
            self.assertFalse(doc_api["observations"]["via_gui"])

            # Negative control: host marker visible inside sandbox
            res, doc = run_shm({"host_marker_hidden": False, "private_write_read": True})
            self.assertEqual(res["status"], "failed")
            self.assertEqual(
                doc["observations"]["sub_assertions"]["host_marker_hidden_in_sandbox"]["status"], "failed"
            )

            # Negative control: private marker leaked onto host /dev/shm
            res, doc = run_shm({"host_marker_hidden": True, "private_write_read": True}, leak_private=True)
            self.assertEqual(res["status"], "failed")
            self.assertEqual(
                doc["observations"]["sub_assertions"]["private_marker_absent_on_host"]["status"], "failed"
            )
            self.assertEqual(list(shm_dir.iterdir()), [])

            # Negative control: host marker corrupted
            res, doc = run_shm({"host_marker_hidden": True, "private_write_read": True}, corrupt_host=True)
            self.assertEqual(res["status"], "failed")
            self.assertEqual(
                doc["observations"]["sub_assertions"]["host_marker_preserved"]["status"], "failed"
            )

            # Negative control: missing bounded witness
            res, doc = run_shm(None)
            self.assertEqual(res["status"], "failed")
            self.assertEqual(
                doc["observations"]["reason"], "installed-command-produced-no-bounded-observation"
            )

            # Negative control: unhealthy engine retains failure facts & streams
            res, doc = run_shm({"host_marker_hidden": True, "private_write_read": True}, health_status=503)
            self.assertEqual(res["status"], "failed")
            self.assertEqual(
                doc["observations"]["reason"], "confinement-private-shared-memory-engine-unhealthy"
            )

            # Negative control: incomplete app capture
            res, _ = run_shm({"host_marker_hidden": True, "private_write_read": True}, capture_complete=False)
            self.assertEqual(res["status"], "failed")

            # Desktop unavailable -> honest unverified (never corrupted to failed)
            res, _ = run_shm({"host_marker_hidden": True, "private_write_read": True}, window_unavailable=True)
            self.assertEqual(res["status"], "unverified")

            # Missing /dev/shm -> honest unverified
            with (
                patch.object(drv, "SHM_ROOT", Path(tmp) / "absent-shm"),
                patch.object(security, "require_owned_guest", lambda _b: None),
            ):
                res = security.execute(BINDING, "confinement", "private-shared-memory", ev_root / "no-shm")
                self.assertEqual(res["status"], "unverified")

    def test_restricted_user_namespaces_gui_pass_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            ev_root = Path(tmp) / "ev"

            def run_ns(
                payload: dict | None,
                *,
                window_unavailable: bool = False,
                output_limit: bool = False,
            ) -> tuple[dict, dict]:
                turn_cls = _make_fake_turn(witness_payload=payload, results=GUI_RESULTS)
                window_effect = (
                    CaseUnavailable("desktop-window-unavailable")
                    if window_unavailable
                    else None
                )
                with (
                    patch.object(drv, "ProviderFixture", _FakeProvider),
                    patch.object(
                        drv,
                        "InstalledApp",
                        lambda b: _FakeApp(b, private_api_available=False, output_limit=output_limit),
                    ),
                    patch.object(
                        drv,
                        "interactive_window",
                        side_effect=window_effect if window_effect else (lambda _a: {"window": "den"}),
                    ),
                    patch.object(drv, "GuiToolTurn", turn_cls),
                    patch.object(security, "require_owned_guest", lambda _b: None),
                ):
                    out_dir = ev_root / f"run-{len(list(ev_root.glob('*'))) if ev_root.exists() else 0}"
                    res = security.execute(BINDING, "confinement", "restricted-user-namespaces", out_dir)
                    doc = json.loads(
                        (out_dir / "confinement" / "restricted-user-namespaces" / "execution.json").read_text()
                    )
                    return res, doc

            # Happy path
            res, doc = run_ns({"child_reaped": True, "namespace_escape_killed": True})
            self.assertEqual(res["status"], "passed")
            self.assertTrue(doc["observations"]["via_gui"])
            self.assertEqual(doc["observations"]["required_signal"], int(signal.SIGSYS))

            # Negative control: unshare(CLONE_NEWUSER) unexpectedly succeeds
            res, doc = run_ns({"child_reaped": True, "namespace_escape_killed": False})
            self.assertEqual(res["status"], "failed")
            self.assertEqual(
                doc["observations"]["sub_assertions"]["namespace_escape_killed_sigsys"]["status"], "failed"
            )

            # Negative control: child not reaped
            res, _ = run_ns({"child_reaped": False, "namespace_escape_killed": True})
            self.assertEqual(res["status"], "failed")

            # Negative control: missing witness
            res, _ = run_ns(None)
            self.assertEqual(res["status"], "failed")

            # Negative control: output limit exceeded
            res, _ = run_ns({"child_reaped": True, "namespace_escape_killed": True}, output_limit=True)
            self.assertEqual(res["status"], "failed")

            # Desktop unavailable -> honest unverified
            res, _ = run_ns({"child_reaped": True, "namespace_escape_killed": True}, window_unavailable=True)
            self.assertEqual(res["status"], "unverified")

    def test_system_v_ipc_isolation_gui_pass_and_negative_controls(self):
        good_payload = {
            "shared_memory_hidden": True,
            "shared_memory_private": True,
            "semaphore_hidden": True,
            "semaphore_private": True,
            "message_queue_hidden": True,
            "message_queue_private": True,
        }
        with tempfile.TemporaryDirectory() as tmp:
            ev_root = Path(tmp) / "ev"

            def run_ipc(
                payload: dict | None,
                *,
                intact: bool = True,
                window_unavailable: bool = False,
            ) -> tuple[dict, dict]:
                turn_cls = _make_fake_turn(witness_payload=payload, results=GUI_RESULTS)
                window_effect = (
                    CaseUnavailable("desktop-window-unavailable")
                    if window_unavailable
                    else None
                )
                with (
                    patch.object(drv, "OwnedIPC", lambda: _FakeOwnedIPC(intact=intact)),
                    patch.object(drv, "ProviderFixture", _FakeProvider),
                    patch.object(drv, "InstalledApp", lambda b: _FakeApp(b, private_api_available=False)),
                    patch.object(
                        drv,
                        "interactive_window",
                        side_effect=window_effect if window_effect else (lambda _a: {"window": "den"}),
                    ),
                    patch.object(drv, "GuiToolTurn", turn_cls),
                    patch.object(security, "require_owned_guest", lambda _b: None),
                ):
                    out_dir = ev_root / f"run-{len(list(ev_root.glob('*'))) if ev_root.exists() else 0}"
                    res = security.execute(BINDING, "confinement", "system-v-ipc-isolation", out_dir)
                    doc = json.loads(
                        (out_dir / "confinement" / "system-v-ipc-isolation" / "execution.json").read_text()
                    )
                    return res, doc

            # Happy path
            res, doc = run_ipc(dict(good_payload))
            self.assertEqual(res["status"], "passed")
            self.assertTrue(doc["observations"]["via_gui"])
            self.assertTrue(doc["observations"]["host_objects_preserved"])

            # Negative controls: each SysV key leak or private failure must fail closed
            for key in good_payload:
                with self.subTest(broken_key=key):
                    bad = dict(good_payload)
                    bad[key] = False
                    res, doc = run_ipc(bad)
                    self.assertEqual(res["status"], "failed")
                    self.assertEqual(doc["observations"]["sub_assertions"][key]["status"], "failed")

            # Negative control: host SysV objects tampered
            res, doc = run_ipc(dict(good_payload), intact=False)
            self.assertEqual(res["status"], "failed")
            self.assertEqual(
                doc["observations"]["sub_assertions"]["host_objects_preserved"]["status"], "failed"
            )

            # Negative control: missing bounded witness
            res, _ = run_ipc(None)
            self.assertEqual(res["status"], "failed")

            # Desktop unavailable -> honest unverified
            res, _ = run_ipc(dict(good_payload), window_unavailable=True)
            self.assertEqual(res["status"], "unverified")
