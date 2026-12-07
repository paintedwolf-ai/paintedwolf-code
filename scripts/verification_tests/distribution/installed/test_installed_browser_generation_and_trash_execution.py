"""Unit tests for generation-aware browser observer binding and non-blocking trash right-click."""
from __future__ import annotations

from pathlib import Path
import subprocess
import tempfile
import types
import unittest
from unittest import mock

from linux_release.campaign.runtime import file_identity
from linux_release.installed_cases import browser_boundary, desktop_browser_gui, workspace_trash
from linux_release.installed_cases.records import CaseUnavailable


class BrowserGenerationObserverTests(unittest.TestCase):
    def _make_sealed_install(
        self, root: Path, gen_id: str, *, gen_content: bytes | None = None, create_gen: bool = True
    ):
        logical = root / "engine-root" / "browser" / "chrome-headless-shell"
        logical.parent.mkdir(parents=True, exist_ok=True)
        logical.write_bytes(b"#!/bin/sh\nexit 0\n")
        logical.chmod(0o755)
        logical_ident = file_identity(logical)
        logical_ident.pop("header", None)

        gen_ident = None
        if create_gen:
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

    def test_expected_browser_images_includes_both_generation_and_logical_when_digest_matches(self):
        gen_id = "a" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, logical_ident, gen_ident = self._make_sealed_install(Path(tmp), gen_id)
            assert gen_ident is not None
            self.assertNotEqual(logical_ident["inode"], gen_ident["inode"])
            logical_only = browser_boundary._expected_browser_images(binding)
            gen_and_logical = browser_boundary._expected_browser_images(binding, selected_generation_id=gen_id)

        logical_row = [logical_ident["device"], logical_ident["inode"], logical_ident["bytes"]]
        gen_row = [gen_ident["device"], gen_ident["inode"], gen_ident["bytes"]]
        self.assertEqual(logical_only, [logical_row])
        self.assertEqual(gen_and_logical, [gen_row, logical_row])

    def test_expected_browser_images_falls_back_to_sealed_logical_when_generation_omits_browser(self):
        gen_id = "d" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, logical_ident, _ = self._make_sealed_install(Path(tmp), gen_id, create_gen=False)
            result = browser_boundary._expected_browser_images(binding, selected_generation_id=gen_id)

        self.assertEqual(result, [[logical_ident["device"], logical_ident["inode"], logical_ident["bytes"]]])

    def test_expected_browser_images_rejects_tampered_generation_binary(self):
        gen_id = "b" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), gen_id, gen_content=b"#!/bin/sh\necho tampered\n")
            with self.assertRaisesRegex(ValueError, "differs from the sealed candidate image"):
                browser_boundary._expected_browser_images(binding, selected_generation_id=gen_id)

    def test_expected_browser_images_rejects_malformed_generation_id(self):
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), "c" * 64)
            with self.assertRaisesRegex(ValueError, "malformed selected_generation_id"):
                browser_boundary._expected_browser_images(binding, selected_generation_id="../escape")

    def test_observe_attaches_typed_exit_code_phase_on_observer_failure(self):
        gen_id = "e" * 64
        engine = {"pid": 123, "parent_pid": 1, "start_time_ticks": 456}
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), gen_id)
            with (
                mock.patch.object(browser_boundary, "process_identity", return_value=engine),
                mock.patch.object(
                    browser_boundary.subprocess,
                    "run",
                    return_value=types.SimpleNamespace(returncode=73, stdout=b""),
                ),
            ):
                with self.assertRaises(ValueError) as ctx:
                    browser_boundary.observe(binding, engine, selected_generation_id=gen_id)
        self.assertEqual(
            ctx.exception.observations,
            {
                "observer_phase": "browser-process-observer",
                "error_type": "ValueError",
                "observer_exit_code": 73,
            },
        )

    def test_browser_sandbox_protected_gui_attaches_typed_phase_without_prose(self):
        engine = {"pid": 123, "parent_pid": 1, "start_time_ticks": 456}

        class _FakeApp:
            def __init__(self, _binding):
                self.observations = {
                    "engine_identity": engine,
                    "selected_generation_id": "f" * 64,
                }

            def __enter__(self):
                return self

            def __exit__(self, *_exc):
                return False

            def request(self, _method, _path):
                return {"status": 200}

            def streams(self):
                return {"app-stderr": b"err"}

            def stop(self):
                return None

        class _FakeTurn:
            def __init__(self, *_args):
                self.observations = {"project_id": "p1"}
                self.session_id = "s1"

            def __enter__(self):
                return self

            def __exit__(self, *_exc):
                return False

            def submit(self):
                return None

            def wait(self, timeout=90):
                return [{"tool": "page_open", "outcome": "completed", "content": '{"id":"pg1","live_pages":["pg1"]}'}]

        class _FakeProvider:
            def __enter__(self):
                return self

            def __exit__(self, *_exc):
                return False

        with (
            mock.patch.object(desktop_browser_gui.ProviderFixture, "gui", return_value=_FakeProvider()),
            mock.patch.object(desktop_browser_gui, "InstalledApp", _FakeApp),
            mock.patch.object(desktop_browser_gui, "interactive_window", return_value={"visible": True}),
            mock.patch.object(desktop_browser_gui, "GuiToolTurn", _FakeTurn),
            mock.patch.object(desktop_browser_gui, "_wait_session_idle", return_value=(True, "idle")),
            mock.patch.object(
                desktop_browser_gui,
                "namespace_observer",
                return_value={"user": 1, "mnt": 2, "pid": 3, "net": 4},
            ),
            mock.patch.object(
                desktop_browser_gui,
                "observe",
                return_value={"engine": engine, "browsers": []},
            ),
            mock.patch.object(desktop_browser_gui, "cleanup"),
        ):
            with self.assertRaises(ValueError) as ctx:
                desktop_browser_gui.browser_sandbox_protected_gui({})

        self.assertEqual(ctx.exception.observations["observer_phase"], "browser-sandbox-validation")
        self.assertEqual(ctx.exception.observations["error_type"], "ValueError")
        self.assertTrue(ctx.exception.observations["selected_generation_id_present"])
        self.assertEqual(ctx.exception.observations["observed_browser_count"], 0)
        self.assertEqual(ctx.exception.streams, {"app-stderr": b"err"})

    def test_validate_accepts_launch_root_broker_agent_confined_browser_descendant(self):
        launch_root = {"pid": 40, "parent_pid": 10, "start_time_ticks": 90}
        engine = {"pid": 123, "parent_pid": 80, "start_time_ticks": 456}
        broker_agent = {"pid": 45, "parent_pid": 40, "start_time_ticks": 95}
        bwrap = {"pid": 200, "parent_pid": 45, "start_time_ticks": 500}
        chrome = {"pid": 201, "parent_pid": 200, "start_time_ticks": 505}
        doc = {
            "engine": engine,
            "browsers": [
                {
                    "identity": chrome,
                    "ancestors": [chrome, bwrap, broker_agent],
                    "namespaces": {"user": 11, "mnt": 12, "pid": 13, "net": 14},
                    "uids": [1000, 1000, 1000, 1000],
                    "no_new_privs": 1,
                    "seccomp": 2,
                    "capabilities": {"CapInh": 0, "CapPrm": 0, "CapEff": 0, "CapBnd": 0, "CapAmb": 0},
                }
            ],
        }
        host_ns = {"user": 1, "mnt": 2, "pid": 3, "net": 4}
        with self.assertRaisesRegex(ValueError, "complete owned ancestry"):
            browser_boundary.validate(doc, engine, host_ns, 1000)
        identities = browser_boundary.validate(doc, engine, host_ns, 1000, guardian=launch_root)
        self.assertEqual(identities, [{"pid": 201, "start_ticks": "505"}])


class WorkspaceTrashRightClickTests(unittest.TestCase):
    def _fake_ui_and_node(self):
        ext = types.SimpleNamespace(x=320, y=130, width=190, height=48)
        comp = types.SimpleNamespace(getExtents=lambda _coords: ext, grabFocus=lambda: True)
        node = types.SimpleNamespace(queryComponent=lambda: comp, getRole=lambda: 33)
        ui = types.SimpleNamespace(
            api=types.SimpleNamespace(
                DESKTOP_COORDS=0,
                ROLE_PUSH_BUTTON=43,
                ROLE_TOGGLE_BUTTON=42,
                ROLE_PAGE_TAB=37,
                ROLE_TREE_ITEM=91,
                ROLE_LIST_ITEM=33,
                ROLE_TABLE_CELL=57,
                ROLE_MENU_ITEM=35,
            )
        )
        return ui, node

    def test_right_click_node_omits_blocking_sync_flag(self):
        ui, node = self._fake_ui_and_node()
        captured: list[list[str]] = []

        def fake_run(cmd, **_kwargs):
            captured.append(list(cmd))
            return types.SimpleNamespace(returncode=0, stderr=b"")

        with mock.patch.object(workspace_trash.subprocess, "run", side_effect=fake_run):
            info = workspace_trash._right_click_node({"DISPLAY": ":0"}, "/usr/bin/xdotool", ui, node)

        self.assertEqual(captured, [["/usr/bin/xdotool", "mousemove", "415", "154", "click", "3"]])
        self.assertNotIn("--sync", captured[0])
        self.assertEqual(info, {"x": 415, "y": 154, "width": 190, "height": 48})

    def test_right_click_node_converts_timeout_to_case_unavailable(self):
        ui, node = self._fake_ui_and_node()
        with mock.patch.object(
            workspace_trash.subprocess,
            "run",
            side_effect=subprocess.TimeoutExpired(["/usr/bin/xdotool"], 10),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "xdotool-right-click-timed-out"):
                workspace_trash._right_click_node({"DISPLAY": ":0"}, "/usr/bin/xdotool", ui, node)

    def test_trigger_move_to_trash_retries_right_click_once_when_context_menu_missed(self):
        ui, node = self._fake_ui_and_node()
        click_calls = {"Move to trash": 0}

        def fake_click(_ui, *, exact_name, roles=None, timeout=10.0):
            if exact_name == "Move to trash":
                click_calls["Move to trash"] += 1
                if click_calls["Move to trash"] == 1:
                    raise CaseUnavailable("installed-trash-control-not-found:Move to trash")
            return {"name": exact_name}

        with (
            mock.patch.object(workspace_trash, "_click_visible_node", side_effect=fake_click),
            mock.patch.object(workspace_trash, "_find_visible_node", return_value=({"pid": 1}, node)),
            mock.patch.object(workspace_trash, "_right_click_node", return_value={"x": 415, "y": 154}) as rclick,
        ):
            obs = workspace_trash._trigger_move_to_trash_via_gui(
                ui, target_name="trash-canary.txt", env={}, xdotool_bin="/usr/bin/xdotool"
            )

        self.assertEqual(rclick.call_count, 2)
        self.assertIn("context_click_retry", obs)
        self.assertEqual(obs["context_menu_item"], {"name": "Move to trash"})


if __name__ == "__main__":
    unittest.main()
