"""Native Den smoke receipt controls without driving the host desktop."""

from contextlib import redirect_stdout
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from wait_watch import cli, native_den


class Accessible(list):
    def __init__(self, role, name, children=()):
        super().__init__(children)
        self.role = role
        self.name = name

    def getRoleName(self):
        return self.role


class NativeDenReceiptTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(prefix="wait watch receipt ")
        self.addCleanup(scratch.cleanup)
        self.out = Path(scratch.name).resolve(strict=True)
        self.desktop = [Accessible("application", "dev.paintedwolf.code",
                                   [Accessible("panel", "Startup")])]
        self.atspi = SimpleNamespace(Registry=SimpleNamespace(getDesktop=lambda _: self.desktop))

    def linux(self, command, *, display=":99", tools=("xdotool", "xwd", "convert"), atspi=True):
        with patch.object(native_den.platform, "system", return_value="Linux"), \
                patch.dict(os.environ, DISPLAY=display), \
                patch.dict(sys.modules, {"pyatspi": self.atspi if atspi else None}), \
                patch.object(native_den.shutil, "which", side_effect=lambda tool: tool if tool in tools else None), \
                patch.object(native_den.subprocess, "run", side_effect=command), \
                patch.object(native_den.time, "sleep"):
            return native_den.run_native_smoke(self.out)

    def test_linux_observes_navigation_and_captures_a_fresh_image(self):
        observed = []
        path = self.out / "native-den-linux.png"
        payload = b"fixture screenshot bytes"

        def command(argv, **kwargs):
            self.assertFalse(kwargs.get("shell"))
            observed.append(argv[:2])
            executable, operation, *_ = argv
            if operation == "search":
                return subprocess.CompletedProcess(argv, 0, "401\n", "")
            if operation == "key":
                self.desktop[0][0].name = "Wait report"
            if executable == "xwd":
                kwargs["stdout"].write(b"fixture XWD stream")
            if executable == "convert":
                self.assertEqual(kwargs["stdin"].read(), b"fixture XWD stream")
                Path(argv[-1]).write_bytes(payload)
            return subprocess.CompletedProcess(argv, 0, "", "")

        result = self.linux(command)
        self.assertEqual(result["status"], "passed")
        self.assertEqual(result["actions"][0]["key"], "Tab")
        self.assertIn(["panel", "Startup"], result["before_tree"])
        self.assertIn(["panel", "Wait report"], result["after_tree"])
        self.assertEqual(result["screenshot_path"], str(path))
        self.assertEqual(result["screenshot_sha256"], hashlib.sha256(payload).hexdigest())
        self.assertEqual(path.read_bytes(), payload)
        self.assertEqual(observed, [
            ["xdotool", "search"], ["xdotool", "windowfocus"], ["xdotool", "key"],
            ["xwd", "-silent"], ["convert", "xwd:-"], ["xdotool", "getwindowpid"],
        ])

    def test_linux_missing_capability_does_not_produce_a_pass(self):
        def unexpected(argv, **kwargs):
            self.fail(f"missing desktop capability launched {argv!r}")

        for options, reason in (
            ({"display": ""}, "DISPLAY"),
            ({"tools": ()}, "xdotool"),
            ({"atspi": False}, "pyatspi"),
        ):
            with self.subTest(options=options):
                result = self.linux(unexpected, **options)
                self.assertEqual(result["status"], "blocked")
                self.assertIn(reason, result["blocked_reason"])

    def test_linux_refuses_missing_window_keyboard_failure_and_missing_accessibility(self):
        for case, reason in (("window", "no visible"), ("key", "navigation failed"),
                             ("tree", "accessibility tree")):
            with self.subTest(case=case):
                self.desktop = [] if case == "tree" else [Accessible("application", "dev.paintedwolf.code")]

                def command(argv, **kwargs):
                    if argv[1] == "search":
                        return subprocess.CompletedProcess(argv, 0, "401\n" if case != "window" else "", "")
                    if argv[1] == "key" and case == "key":
                        return subprocess.CompletedProcess(argv, 1, "", "keyboard focus unavailable")
                    return subprocess.CompletedProcess(argv, 0, "", "")

                result = self.linux(command)
                self.assertEqual(result["status"], "blocked")
                self.assertIn(reason, result["blocked_reason"])
                self.assertFalse(result["screenshot_path"])

    def test_macos_probe_distinguishes_native_observation_from_a_blocker(self):
        for code, title, error, expected in (
            (0, "Wait report\n", "", "passed"),
            (0, "", "", "no window name"),
            (1, "", "TCC_ACCESSIBILITY_DENIED", "Accessibility/TCC"),
            (1, "", "WINDOW_NOT_VISIBLE", "not running"),
            (1, "", "other osascript error", "automation unavailable"),
        ):
            with self.subTest(title=title, error=error):
                def command(argv, **kwargs):
                    if argv[0] == "osascript":
                        return subprocess.CompletedProcess(argv, code, title, error)
                    Path(argv[-1]).write_bytes(b"window screenshot")
                    return subprocess.CompletedProcess(argv, 0, b"", b"")

                with patch.object(native_den.platform, "system", return_value="Darwin"), \
                        patch.object(native_den.shutil, "which", side_effect=lambda tool: tool), \
                        patch.object(native_den.subprocess, "run", side_effect=command):
                    result = native_den.run_native_smoke(self.out)
                if expected == "passed":
                    self.assertEqual(result["status"], expected)
                    self.assertEqual(result["window_id"], title.strip())
                    self.assertEqual(result["actions"][0]["key_code"], 48)
                    self.assertEqual(result["screenshot_sha256"], hashlib.sha256(b"window screenshot").hexdigest())
                else:
                    self.assertEqual(result["status"], "blocked")
                    self.assertIn(expected, result["blocked_reason"])
                    self.assertFalse(result["screenshot_path"])

    def test_cli_keeps_a_blocked_native_receipt_and_exits_unsuccessfully(self):
        with patch.object(native_den.platform, "system", return_value="Other"), redirect_stdout(io.StringIO()):
            code = cli.main(["--native-smoke", "--out", str(self.out)])
        self.assertNotEqual(code, 0)
        receipt = json.loads((self.out / "native-den-smoke.json").read_text(encoding="utf-8"))
        self.assertEqual(receipt["status"], "blocked")
        self.assertEqual(receipt["surface"], "unsupported-other")
