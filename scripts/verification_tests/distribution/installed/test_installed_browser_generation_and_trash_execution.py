"""Unit tests for generation-aware browser observer binding and non-blocking trash right-click."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
import types
import unittest
from unittest import mock

from linux_release.campaign.runtime import file_identity
from linux_release.installed_cases import browser, browser_boundary, desktop_browser_gui, workspace_trash
from linux_release.installed_cases.records import CaseUnavailable

ENGINE = {"pid": 11, "parent_pid": 10, "start_time_ticks": 30}
HOST = {"user": 1, "mnt": 2, "pid": 3, "net": 4}


def _browser_witness() -> dict:
    return {
        "engine": ENGINE,
        "browsers": [
            {
                "identity": {"pid": 12, "parent_pid": 11, "start_time_ticks": 40},
                "ancestors": [{"pid": 12, "parent_pid": 11, "start_time_ticks": 40}],
                "namespaces": {"user": 11, "mnt": 12, "pid": 13, "net": 14},
                "uids": [1000, 1000, 1000, 1000],
                "no_new_privs": 1,
                "seccomp": 2,
                "capabilities": {name: 0 for name in browser_boundary.CAPS},
            }
        ],
    }


class BrowserGenerationObserverTests(unittest.TestCase):
    def _make_sealed_install(self, root: Path, gen_id: str, *, gen_content: bytes | None = None):
        logical = root / "engine-root" / "browser" / "chrome-headless-shell"
        logical.parent.mkdir(parents=True, exist_ok=True)
        logical.write_bytes(b"#!/bin/sh\nexit 0\n")
        logical.chmod(0o755)
        logical_ident = file_identity(logical)
        logical_ident.pop("header", None)

        gen_bin = root / "generations" / gen_id / "engine-root" / "browser" / "chrome-headless-shell"
        gen_bin.parent.mkdir(parents=True, exist_ok=True)
        gen_bin.write_bytes(b"#!/bin/sh\nexit 0\n" if gen_content is None else gen_content)
        gen_bin.chmod(0o755)
        gen_ident = file_identity(gen_bin)
        gen_ident.pop("header", None)

        binding = {
            "install_root": str(root),
            "images": {str(logical): logical_ident},
        }
        return binding, logical_ident, gen_ident

    def test_expected_browser_image_uses_selected_generation_inode_when_digest_matches(self):
        gen_id = "a" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, logical_ident, gen_ident = self._make_sealed_install(Path(tmp), gen_id)
            self.assertNotEqual(logical_ident["inode"], gen_ident["inode"])
            logical_result = browser_boundary._expected_browser_image(binding)
            gen_result = browser_boundary._expected_browser_image(binding, selected_generation_id=gen_id)

        self.assertEqual(logical_result, [logical_ident["device"], logical_ident["inode"], logical_ident["bytes"]])
        self.assertEqual(gen_result, [gen_ident["device"], gen_ident["inode"], gen_ident["bytes"]])

    def test_expected_browser_image_rejects_tampered_generation_binary(self):
        gen_id = "b" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), gen_id, gen_content=b"#!/bin/sh\necho tampered\n")
            with self.assertRaisesRegex(ValueError, "differs from the sealed candidate image"):
                browser_boundary._expected_browser_image(binding, selected_generation_id=gen_id)

    def test_expected_browser_image_rejects_malformed_and_empty_generation_id(self):
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), "c" * 64)
            for bad in ("../escape", "", "g" * 64):
                with self.assertRaisesRegex(ValueError, "malformed selected_generation_id"):
                    browser_boundary._expected_browser_image(binding, selected_generation_id=bad)

    def test_expected_browser_image_rejects_symlink_escape_outside_generation_root(self):
        gen_id = "d" * 64
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            binding, _, _ = self._make_sealed_install(root, gen_id)
            outside = root / "outside-chrome"
            outside.write_bytes(b"#!/bin/sh\nexit 0\n")
            outside.chmod(0o755)
            gen_bin = root / "generations" / gen_id / "engine-root" / "browser" / "chrome-headless-shell"
            gen_bin.unlink()
            gen_bin.symlink_to(outside)
            with self.assertRaisesRegex(ValueError, "escapes generation root"):
                browser_boundary._expected_browser_image(binding, selected_generation_id=gen_id)

    def test_observe_passes_generation_inode_and_rejects_mid_observation_drift(self):
        gen_id = "e" * 64
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            binding, _, gen_ident = self._make_sealed_install(root, gen_id)
            captured_payload: list[dict] = []

            def fake_run(cmd, **_kwargs):
                captured_payload.append(json.loads(cmd[5]))
                return types.SimpleNamespace(returncode=0, stdout=json.dumps(_browser_witness()).encode())

            with mock.patch.object(browser_boundary, "process_identity", return_value=ENGINE), \
                    mock.patch.object(browser_boundary.subprocess, "run", side_effect=fake_run):
                doc = browser_boundary.observe(binding, ENGINE, selected_generation_id=gen_id)

            self.assertEqual(doc, _browser_witness())
            self.assertEqual(
                captured_payload,
                [{"engine": ENGINE, "image": [gen_ident["device"], gen_ident["inode"], gen_ident["bytes"]]}],
            )

            gen_bin = root / "generations" / gen_id / "engine-root" / "browser" / "chrome-headless-shell"

            def swap_during_observe(cmd, **_kwargs):
                replacement = gen_bin.with_name("replacement-chrome")
                replacement.write_bytes(b"#!/bin/sh\nexit 0\n")
                replacement.chmod(0o755)
                replacement.replace(gen_bin)
                return types.SimpleNamespace(returncode=0, stdout=json.dumps(_browser_witness()).encode())

            with mock.patch.object(browser_boundary, "process_identity", return_value=ENGINE), \
                    mock.patch.object(browser_boundary.subprocess, "run", side_effect=swap_during_observe):
                with self.assertRaisesRegex(ValueError, "image changed during observation"):
                    browser_boundary.observe(binding, ENGINE, selected_generation_id=gen_id)

    def test_browser_sandbox_forwards_selected_generation_id(self):
        gen_id = "f" * 64
        page_result = [
            {
                "tool": "page_open",
                "outcome": "completed",
                "invocation": {"tool": "page_open", "invoked": True, "status": "completed"},
                "content": json.dumps({"id": "page_1", "live_pages": ["page_1"]}),
            }
        ]

        class FakeProvider:
            def __init__(self, _calls):
                pass

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

        class FakeApp:
            def __init__(self, _binding):
                self.observations = {
                    "engine_identity": ENGINE,
                    "selected_generation_id": gen_id,
                    "capture_complete": True,
                    "output_limit": False,
                }

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def streams(self):
                return {}

        class FakeTurn:
            session_id = "sess-1"
            observations = {"turn": "ok"}

            def __init__(self, _app, _provider, _project):
                pass

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def submit(self):
                return None

            def wait(self, timeout=90):
                return page_result

        observed_kwargs: list[dict] = []

        def fake_observe(binding, engine, **kwargs):
            observed_kwargs.append(kwargs)
            return _browser_witness()

        with mock.patch.object(browser, "ProviderFixture", FakeProvider), \
                mock.patch.object(browser, "InstalledApp", FakeApp), \
                mock.patch.object(browser, "ToolTurn", FakeTurn), \
                mock.patch.object(browser, "wait_settled"), \
                mock.patch.object(browser, "namespace_observer", return_value=HOST), \
                mock.patch.object(browser, "observe", side_effect=fake_observe), \
                mock.patch.object(browser, "validate", return_value=[{"pid": 12, "start_ticks": "40"}]), \
                mock.patch.object(browser, "state", return_value=None), \
                mock.patch.object(browser, "cleanup"):
            status, _facts, _streams = browser.browser_sandbox({"install_root": "/opt/painted-wolf-code"})

        self.assertEqual(status, "passed")
        self.assertEqual(observed_kwargs, [{"selected_generation_id": gen_id}])

    def test_browser_sandbox_protected_gui_forwards_selected_generation_id(self):
        gen_id = "9" * 64

        class FakeProvider:
            @classmethod
            def gui(cls, _calls):
                return cls()

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

        class FakeApp:
            def __init__(self, _binding):
                self.observations = {
                    "engine_identity": ENGINE,
                    "selected_generation_id": gen_id,
                    "capture_complete": True,
                    "output_limit": False,
                }

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def request(self, _method, _path):
                return {"status": 200}

            def stop(self):
                return None

            def streams(self):
                return {}

        class FakeGuiTurn:
            session_id = "sess-gui-1"
            observations = {"project_id": "proj-1"}

            def __init__(self, _app, _provider, _project):
                pass

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def submit(self):
                return None

            def wait(self, timeout=90):
                return [{"tool": "page_open", "content": json.dumps({"id": "page_gui_1", "live_pages": ["page_gui_1"]})}]

        observed_kwargs: list[dict] = []

        def fake_observe(binding, engine, **kwargs):
            observed_kwargs.append(kwargs)
            return _browser_witness()

        with mock.patch.object(desktop_browser_gui, "ProviderFixture", FakeProvider), \
                mock.patch.object(desktop_browser_gui, "InstalledApp", FakeApp), \
                mock.patch.object(desktop_browser_gui, "interactive_window", return_value={"window_id": "0x1"}), \
                mock.patch.object(desktop_browser_gui, "GuiToolTurn", FakeGuiTurn), \
                mock.patch.object(desktop_browser_gui, "_parse_gui_page_open", return_value={"page": {"id": "page_gui_1"}}), \
                mock.patch.object(desktop_browser_gui, "_wait_session_idle", return_value=(True, "idle")), \
                mock.patch.object(desktop_browser_gui, "namespace_observer", return_value=HOST), \
                mock.patch.object(desktop_browser_gui, "observe", side_effect=fake_observe), \
                mock.patch.object(desktop_browser_gui, "validate", return_value=[{"pid": 12, "start_ticks": "40"}]), \
                mock.patch.object(desktop_browser_gui, "state", return_value=None), \
                mock.patch.object(desktop_browser_gui, "cleanup"):
            status, _facts, _streams = desktop_browser_gui.browser_sandbox_protected_gui({"install_root": "/opt/painted-wolf-code"})

        self.assertEqual(status, "passed")
        self.assertEqual(observed_kwargs, [{"selected_generation_id": gen_id}])


class WorkspaceTrashRightClickTests(unittest.TestCase):
    def _fake_ui_and_node(self):
        ext = types.SimpleNamespace(x=320, y=130, width=190, height=48)
        comp = types.SimpleNamespace(getExtents=lambda _coords: ext)
        node = types.SimpleNamespace(queryComponent=lambda: comp)
        ui = types.SimpleNamespace(
            api=types.SimpleNamespace(DESKTOP_COORDS=0),
            app=types.SimpleNamespace(process=types.SimpleNamespace(pid=4242)),
        )
        return ui, node

    def test_right_click_node_omits_blocking_sync_flag_and_preserves_x11_ownership(self):
        ui, node = self._fake_ui_and_node()
        captured: list[list[str]] = []

        def fake_run(cmd, **_kwargs):
            captured.append(list(cmd))
            return types.SimpleNamespace(returncode=0, stderr=b"")

        with mock.patch.object(workspace_trash, "activate_x11_window_with_reason", return_value=("0x1234", None)), \
                mock.patch.object(workspace_trash, "x11_point_in_window", return_value=True), \
                mock.patch.object(workspace_trash, "active_x11_window", return_value="0x1234"), \
                mock.patch.object(workspace_trash.subprocess, "run", side_effect=fake_run):
            info = workspace_trash._right_click_node(
                {"DISPLAY": ":0"}, "/usr/bin/xdotool", ui, node, identity={"pid": 4242, "window_id": "0x1234"}
            )

        self.assertEqual(captured, [["/usr/bin/xdotool", "mousemove", "415", "154", "click", "3"]])
        self.assertNotIn("--sync", captured[0])
        self.assertEqual(info, {"x": 415, "y": 154, "width": 190, "height": 48, "window_id": "0x1234"})

    def test_right_click_node_converts_timeout_to_case_unavailable(self):
        ui, node = self._fake_ui_and_node()
        with mock.patch.object(workspace_trash, "activate_x11_window_with_reason", return_value=("0x1234", None)), \
                mock.patch.object(workspace_trash, "x11_point_in_window", return_value=True), \
                mock.patch.object(workspace_trash, "active_x11_window", return_value="0x1234"), \
                mock.patch.object(
                    workspace_trash.subprocess,
                    "run",
                    side_effect=subprocess.TimeoutExpired(["/usr/bin/xdotool"], 10),
                ):
            with self.assertRaisesRegex(CaseUnavailable, "xdotool-right-click-timed-out"):
                workspace_trash._right_click_node(
                    {"DISPLAY": ":0"}, "/usr/bin/xdotool", ui, node, identity={"pid": 4242, "window_id": "0x1234"}
                )


if __name__ == "__main__":
    unittest.main()
