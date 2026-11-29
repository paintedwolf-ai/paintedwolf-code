import json
import os
from pathlib import Path
import signal
import subprocess
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, call, patch

from . import native_linux


SHOWING = object()


class AccessibleNode:
    def __init__(self, pid, *, role="panel", name="", visible=True, text=None, children=(), focus=True):
        self.pid = pid
        self.role = role
        self.name = name
        self.text = text
        self.visible = visible
        self.children = children
        self.childCount = len(children)
        self.focus = focus
        self.focus_attempts = 0

    def __getitem__(self, index):
        return self.children[index]

    def get_process_id(self):
        return self.pid

    def getState(self):
        return SimpleNamespace(contains=lambda state: self.visible and state is SHOWING)

    def getRoleName(self):
        return self.role

    def queryText(self):
        if self.text is None:
            raise NotImplementedError
        return SimpleNamespace(getText=lambda start, end: self.text[start:] if end == -1 else self.text[start:end])

    def queryComponent(self):
        return SimpleNamespace(grabFocus=self.grab_focus)

    def grab_focus(self):
        self.focus_attempts += 1
        return self.focus


class LinuxWindowTests(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.app_id = 77
        self.window = native_linux.LinuxWindow(self.app_id, "400")
        self.desktop = []
        registry = SimpleNamespace(getDesktop=lambda index: self.desktop if index == 0 else ())
        atspi = SimpleNamespace(Registry=registry, STATE_SHOWING=SHOWING)
        self.patch_for_test(patch.dict(sys.modules, {"pyatspi": atspi}))
        self.patch_for_test(patch.dict(os.environ, {"DISPLAY": ":61", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/fixture-bus"}))
        self.patch_for_test(patch.object(native_linux, "_wait", side_effect=self.run_until_ready))

    def patch_for_test(self, replacement):
        result = replacement.start()
        self.addCleanup(replacement.stop)
        return result

    def run_until_ready(self, read, _description):
        for _ in range(2):
            value = read()
            if value is not None:
                return value
        raise TimeoutError

    def test_boot_selects_owned_window_and_escalates_only_its_process_group(self):
        process = Mock(pid=self.app_id)
        process.poll.return_value = None
        process.wait.side_effect = [subprocess.TimeoutExpired("fixture-child", 8), 0]

        def command(*args):
            if args[:2] == ("xdotool", "search"):
                return "402\n401\n400"
            if args[1] == "getwindowname":
                return "Auxiliary" if args[2] == "402" else "Painted Wolf Code"
            if args[1] == "getwindowpid":
                return "78" if args[2] == "401" else str(self.app_id)
            raise AssertionError(args)

        with (
            patch.object(native_linux.subprocess, "Popen", return_value=process) as popen,
            patch.object(native_linux, "_command", side_effect=command),
            patch.object(native_linux.os, "killpg") as kill,
        ):
            window, cleanup = native_linux.boot(self.root / "app", self.root, {"FIXTURE_ROUTE": "loopback"})
            self.assertEqual((window.pid, window.window), (self.app_id, "400"))
            self.assertTrue(popen.call_args.kwargs["start_new_session"])
            self.assertEqual(popen.call_args.kwargs["env"]["FIXTURE_ROUTE"], "loopback")
            self.assertEqual(popen.call_args.kwargs["env"]["XDG_CONFIG_HOME"], str(self.root / "desktop-config"))
            cleanup()
        self.assertEqual(kill.call_args_list, [call(self.app_id, signal.SIGTERM), call(self.app_id, signal.SIGKILL)])

    def test_boot_releases_child_when_window_ownership_is_ambiguous(self):
        process = Mock(pid=self.app_id)
        process.poll.return_value = None

        def command(*args):
            return {"search": "400\n401", "getwindowname": "Painted Wolf Code", "getwindowpid": str(self.app_id)}[args[1]]

        with (
            patch.object(native_linux.subprocess, "Popen", return_value=process),
            patch.object(native_linux, "_command", side_effect=command),
            patch.object(native_linux.os, "killpg") as kill,
        ):
            with self.assertRaises(RuntimeError):
                native_linux.boot(self.root / "app", self.root, {})
        kill.assert_called_once_with(self.app_id, signal.SIGTERM)
        process.wait.assert_called_once_with(timeout=8)

    def test_visible_tree_and_activation_are_scoped_to_the_owned_application(self):
        control = AccessibleNode(self.app_id, role="link", name="fixture-navigation")
        same_name = AccessibleNode(self.app_id, role="text", name=control.name, text="fixture bytes")
        hidden = AccessibleNode(self.app_id, role="link", name=control.name, visible=False)
        self.desktop[:] = [
            AccessibleNode(78, children=(AccessibleNode(78, role="link", name=control.name),)),
            AccessibleNode(self.app_id, children=(control, same_name, hidden)),
        ]

        def command(*args):
            if args[:2] == ("xdotool", "getwindowpid"):
                return str(self.app_id)
            if args[:2] == ("xdotool", "getwindowfocus"):
                return self.window.window
            return ""

        with patch.object(native_linux, "_command", side_effect=command) as send:
            observation = self.window.observe(self.root / "observation", lambda nodes: len(nodes) == 3)
            self.assertIsNone(observation["activated"])
            receipt_path = self.root / "driven"
            activation = self.window.drive(receipt_path, control.name)
        self.assertEqual(activation["activated"], control.name)
        self.assertEqual([row["role"] for row in activation["nodes"]], ["panel", "link", "text"])
        self.assertEqual([row["text"] for row in activation["nodes"]], ["", "", "fixture bytes"])
        self.assertEqual(json.loads((receipt_path / "native-linux-state.json").read_text()), activation)
        self.assertEqual(control.focus_attempts, 1)
        self.assertEqual(same_name.focus_attempts, 0)
        self.assertEqual(hidden.focus_attempts, 0)
        self.assertIn(call("xdotool", "key", "Return"), send.call_args_list)
        self.assertIn(call("xwd", "-silent", "-id", self.window.window, "-out",
                           str(receipt_path / "native-den-linux.xwd")), send.call_args_list)

    def test_drive_refuses_a_reused_window_before_sending_any_keys(self):
        with patch.object(native_linux, "_command", return_value="78") as send:
            with self.assertRaises(RuntimeError):
                self.window.drive(self.root / "reused", "fixture-navigation")
        send.assert_called_once_with("xdotool", "getwindowpid", self.window.window)
