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
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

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
        gen_id = "1" * 64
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

    def test_expected_browser_images_rejects_malformed_and_empty_generation_id(self):
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), "c" * 64)
            for bad in ("../escape", "", "g" * 64):
                with self.assertRaisesRegex(ValueError, "malformed selected_generation_id"):
                    browser_boundary._expected_browser_images(binding, selected_generation_id=bad)

    def test_expected_browser_images_rejects_symlink_escape_outside_generation_root(self):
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
                browser_boundary._expected_browser_images(binding, selected_generation_id=gen_id)

    def test_observe_passes_both_sealed_images_attaches_typed_failure_and_rejects_drift(self):
        gen_id = "e" * 64
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            binding, logical_ident, gen_ident = self._make_sealed_install(root, gen_id)
            assert gen_ident is not None
            captured_payload: list[dict] = []

            def fake_run(cmd, **_kwargs):
                captured_payload.append(json.loads(cmd[5]))
                return types.SimpleNamespace(returncode=0, stdout=json.dumps(_browser_witness()).encode())

            with mock.patch.object(browser_boundary, "process_identity", return_value=ENGINE), \
                    mock.patch.object(browser_boundary.subprocess, "run", side_effect=fake_run):
                doc = browser_boundary.observe(binding, ENGINE, selected_generation_id=gen_id)

            gen_row = [gen_ident["device"], gen_ident["inode"], gen_ident["bytes"]]
            logical_row = [logical_ident["device"], logical_ident["inode"], logical_ident["bytes"]]
            self.assertEqual(doc, _browser_witness())
            self.assertEqual(
                captured_payload,
                [{"engine": ENGINE, "image": gen_row, "images": [gen_row, logical_row]}],
            )

            with mock.patch.object(browser_boundary, "process_identity", return_value=ENGINE), \
                    mock.patch.object(
                        browser_boundary.subprocess,
                        "run",
                        return_value=types.SimpleNamespace(returncode=73, stdout=b""),
                    ):
                with self.assertRaises(ValueError) as fail_ctx:
                    browser_boundary.observe(binding, ENGINE, selected_generation_id=gen_id)
            self.assertEqual(
                fail_ctx.exception.observations,
                {
                    "observer_phase": "browser-process-observer",
                    "error_type": "ValueError",
                    "observer_exit_code": 73,
                },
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

            def wait(self, timeout=90, *, include_result=False):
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

    def test_browser_sandbox_protected_gui_forwards_generation_id_and_retains_typed_phase(self):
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
                return {"app-stderr": b"err"}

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

            def wait(self, timeout=90, *, include_result=False):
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
                mock.patch.object(desktop_browser_gui.profile_observer, "wait_session_idle", return_value=(True, "idle")), \
                mock.patch.object(desktop_browser_gui, "namespace_observer", return_value=HOST), \
                mock.patch.object(desktop_browser_gui, "observe", side_effect=fake_observe), \
                mock.patch.object(desktop_browser_gui, "validate", return_value=[{"pid": 12, "start_ticks": "40"}]), \
                mock.patch.object(desktop_browser_gui, "state", return_value=None), \
                mock.patch.object(desktop_browser_gui, "cleanup"):
            status, _facts, _streams = desktop_browser_gui.browser_sandbox_protected_gui({"install_root": "/opt/painted-wolf-code"})

        self.assertEqual(status, "passed")
        self.assertEqual(observed_kwargs, [{"selected_generation_id": gen_id}])

        with mock.patch.object(desktop_browser_gui, "ProviderFixture", FakeProvider), \
                mock.patch.object(desktop_browser_gui, "InstalledApp", FakeApp), \
                mock.patch.object(desktop_browser_gui, "interactive_window", return_value={"window_id": "0x1"}), \
                mock.patch.object(desktop_browser_gui, "GuiToolTurn", FakeGuiTurn), \
                mock.patch.object(desktop_browser_gui, "_parse_gui_page_open", return_value={"page": {"id": "page_gui_1"}}), \
                mock.patch.object(desktop_browser_gui.profile_observer, "wait_session_idle", return_value=(True, "idle")), \
                mock.patch.object(desktop_browser_gui, "namespace_observer", return_value=HOST), \
                mock.patch.object(desktop_browser_gui, "observe", return_value={"engine": ENGINE, "browsers": []}), \
                mock.patch.object(desktop_browser_gui, "cleanup"):
            with self.assertRaises(ValueError) as ctx:
                desktop_browser_gui.browser_sandbox_protected_gui({"install_root": "/opt/painted-wolf-code"})

        self.assertEqual(ctx.exception.observations["observer_phase"], "browser-sandbox-validation")
        self.assertEqual(ctx.exception.observations["error_type"], "ValueError")
        self.assertTrue(ctx.exception.observations["selected_generation_id_present"])
        self.assertFalse(ctx.exception.observations["launch_root_present"])
        self.assertEqual(ctx.exception.observations["observed_browser_count"], 0)
        self.assertEqual(ctx.exception.streams, {"app-stderr": b"err"})

    def test_guardian_launch_root_validation_observation_and_gui_forwarding(self):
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
        with self.assertRaisesRegex(ValueError, "complete owned ancestry"):
            browser_boundary.validate(doc, engine, HOST, 1000)
        for bad_guardian in ({"pid": 1, "parent_pid": 1, "start_time_ticks": 1}, {"pid": 40}):
            with self.assertRaisesRegex(ValueError, "malformed guardian identity"):
                browser_boundary.validate(doc, engine, HOST, 1000, guardian=bad_guardian)
        identities = browser_boundary.validate(doc, engine, HOST, 1000, guardian=launch_root)
        self.assertEqual(identities, [{"pid": 201, "start_ticks": "505"}])

        gen_id = "8" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), gen_id)
            captured_payload: list[dict] = []

            def fake_pid(pid):
                return engine if pid == engine["pid"] else launch_root

            def fake_run(cmd, **_kwargs):
                captured_payload.append(json.loads(cmd[5]))
                return types.SimpleNamespace(returncode=0, stdout=json.dumps(doc).encode())

            with mock.patch.object(browser_boundary, "process_identity", side_effect=fake_pid), \
                    mock.patch.object(browser_boundary.subprocess, "run", side_effect=fake_run):
                observed = browser_boundary.observe(
                    binding, engine, selected_generation_id=gen_id, guardian=launch_root
                )
            self.assertEqual(observed, doc)
            self.assertEqual(captured_payload[0]["guardian"], launch_root)

            def drifted_guardian(pid):
                if pid == engine["pid"]:
                    return engine
                return {"pid": 40, "parent_pid": 10, "start_time_ticks": 999}

            with mock.patch.object(browser_boundary, "process_identity", side_effect=drifted_guardian):
                with self.assertRaisesRegex(ValueError, "lost its guardian identity"):
                    browser_boundary.observe(
                        binding, engine, selected_generation_id=gen_id, guardian=launch_root
                    )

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
                    "engine_identity": engine,
                    "launch_identity": launch_root,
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
            session_id = "sess-gui-2"
            observations = {"project_id": "proj-2"}

            def __init__(self, _app, _provider, _project):
                pass

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def submit(self):
                return None

            def wait(self, timeout=90, *, include_result=False):
                return [{"tool": "page_open", "content": json.dumps({"id": "pg2", "live_pages": ["pg2"]})}]

        obs_calls: list[dict] = []
        val_calls: list[dict] = []

        def fake_observe(_binding, _engine, **kwargs):
            obs_calls.append(kwargs)
            return doc

        def fake_validate(_doc, _engine, _host, _uid, **kwargs):
            val_calls.append(kwargs)
            return [{"pid": 201, "start_ticks": "505"}]

        with mock.patch.object(desktop_browser_gui, "ProviderFixture", FakeProvider), \
                mock.patch.object(desktop_browser_gui, "InstalledApp", FakeApp), \
                mock.patch.object(desktop_browser_gui, "interactive_window", return_value={"window_id": "0x1"}), \
                mock.patch.object(desktop_browser_gui, "GuiToolTurn", FakeGuiTurn), \
                mock.patch.object(desktop_browser_gui, "_parse_gui_page_open", return_value={"page": {"id": "pg2"}}), \
                mock.patch.object(desktop_browser_gui.profile_observer, "wait_session_idle", return_value=(True, "idle")), \
                mock.patch.object(desktop_browser_gui, "namespace_observer", return_value=HOST), \
                mock.patch.object(desktop_browser_gui, "observe", side_effect=fake_observe), \
                mock.patch.object(desktop_browser_gui, "validate", side_effect=fake_validate), \
                mock.patch.object(desktop_browser_gui, "state", return_value=None), \
                mock.patch.object(desktop_browser_gui, "cleanup"):
            status, _facts, _streams = desktop_browser_gui.browser_sandbox_protected_gui(
                {"install_root": "/opt/painted-wolf-code"}
            )

        self.assertEqual(status, "passed")
        self.assertEqual(obs_calls, [{"selected_generation_id": gen_id, "guardian": launch_root}])
        self.assertEqual(val_calls, [{"guardian": launch_root}])


class WorkspaceTrashRightClickTests(unittest.TestCase):
    def _fake_ui_and_node(self, *, grab_focus=None):
        ext = types.SimpleNamespace(x=320, y=130, width=190, height=48)
        comp = types.SimpleNamespace(
            getExtents=lambda _coords: ext,
            grabFocus=(lambda: True) if grab_focus is None else grab_focus,
        )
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
            ),
            app=types.SimpleNamespace(process=types.SimpleNamespace(pid=4242)),
        )
        return ui, node

    def test_right_click_node_focuses_before_extents_omits_sync_and_preserves_x11_ownership(self):
        events: list[str] = []
        ext = types.SimpleNamespace(x=320, y=130, width=190, height=48)

        def grab_focus():
            events.append("grabFocus")
            return True

        def get_extents(_coords):
            events.append("getExtents")
            return ext

        comp = types.SimpleNamespace(grabFocus=grab_focus, getExtents=get_extents)
        node = types.SimpleNamespace(queryComponent=lambda: comp, getRole=lambda: 33)
        ui, _ = self._fake_ui_and_node()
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

        self.assertEqual(events, ["grabFocus", "getExtents"])
        self.assertEqual(captured, [["/usr/bin/xdotool", "mousemove", "415", "154", "click", "3"]])
        self.assertNotIn("--sync", captured[0])
        self.assertEqual(info, {"x": 415, "y": 154, "width": 190, "height": 48, "window_id": "0x1234"})

    def test_right_click_node_tolerates_grab_focus_error_and_converts_timeout(self):
        def failing_grab():
            raise RuntimeError("focus refused")

        ui, node = self._fake_ui_and_node(grab_focus=failing_grab)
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

    def test_trigger_move_to_trash_retries_once_with_identity_and_refuses_unsafe_retry(self):
        ui, node = self._fake_ui_and_node()
        click_calls = {"Move to trash": 0}
        seen_identities: list[dict | None] = []

        def fake_click(_ui, *, exact_name, roles=None, timeout=10.0):
            if exact_name == "Move to trash":
                click_calls["Move to trash"] += 1
                if click_calls["Move to trash"] == 1:
                    raise CaseUnavailable("installed-trash-control-not-found:Move to trash")
            return {"name": exact_name}

        def fake_rclick(_env, _xdotool, _ui, _node, *, identity=None):
            seen_identities.append(identity)
            return {"x": 415, "y": 154, "window_id": "0x1234"}

        with (
            mock.patch.object(workspace_trash, "_click_visible_node", side_effect=fake_click),
            mock.patch.object(
                workspace_trash,
                "_find_visible_node",
                side_effect=[
                    ({"pid": 1, "window_id": "0x1234"}, node),
                    ({"pid": 1, "window_id": "0x5678"}, node),
                ],
            ),
            mock.patch.object(workspace_trash, "_right_click_node", side_effect=fake_rclick) as rclick,
        ):
            obs = workspace_trash._trigger_move_to_trash_via_gui(
                ui, target_name="trash-canary.txt", env={"DISPLAY": ":0"}, xdotool_bin="/usr/bin/xdotool"
            )

        self.assertEqual(rclick.call_count, 2)
        self.assertEqual(seen_identities, [{"pid": 1, "window_id": "0x1234"}, {"pid": 1, "window_id": "0x5678"}])
        self.assertIn("context_click_retry", obs)
        self.assertEqual(obs["context_menu_item"], {"name": "Move to trash"})

        # Non-menu CaseUnavailable and CaseFailed must NOT trigger a second right-click.
        for err in (
            CaseUnavailable("installed-trash-ui-inventory-unavailable"),
            CaseFailed("installed app control 'Move to trash' refused AT-SPI doAction(0)"),
        ):
            def fail_on_menu(_ui, *, exact_name, roles=None, timeout=10.0, _err=err):
                if exact_name == "Move to trash":
                    raise _err
                return {"name": exact_name}

            with (
                mock.patch.object(workspace_trash, "_click_visible_node", side_effect=fail_on_menu),
                mock.patch.object(
                    workspace_trash, "_find_visible_node", return_value=({"pid": 1, "window_id": "0x1234"}, node)
                ),
                mock.patch.object(workspace_trash, "_right_click_node", return_value={"x": 415, "y": 154}) as rclick2,
            ):
                with self.assertRaises(type(err)):
                    workspace_trash._trigger_move_to_trash_via_gui(
                        ui, target_name="trash-canary.txt", env={"DISPLAY": ":0"}, xdotool_bin="/usr/bin/xdotool"
                    )
            self.assertEqual(rclick2.call_count, 1)


if __name__ == "__main__":
    unittest.main()
