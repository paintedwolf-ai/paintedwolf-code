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

from wait_watch import cli, native_den, suite_ww08
from wait_watch.macos_navigation import Failure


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

    def test_macos_observers_accept_only_structured_navigation_receipts(self):
        for status, output, diagnostic, failure, number in (
            (0, "window\t236\tWait report\n", "", None, None),
            (0, "window\t236\t", "", Failure.MALFORMED, None),
            (0, "window\t0\tWait report", "", Failure.MALFORMED, None),
            (0, "accessibility", "", Failure.ACCESSIBILITY, None),
            (0, "missing", "", Failure.WINDOW, None),
            (0, "error\t-25211\tdenied", "", Failure.ACCESSIBILITY, -25211),
            (0, "error\t-1743\tdenied", "", Failure.AUTOMATION, -1743),
            (0, "error\t-1719\t-25211", "", Failure.SYSTEM, -1719),
            (0, "error\t-252110\tdenied", "", Failure.SYSTEM, -252110),
            (0, "error\t-1743x\tdenied", "", Failure.MALFORMED, None),
            (0, "error\t -1743\tdenied", "", Failure.MALFORMED, None),
            (0, "other\t23\ttitle", "", Failure.MALFORMED, None),
            (1, "window\t236\tWait report", "Permission denied -25211", Failure.LAUNCH, None),
        ):
            with self.subTest(status=status, output=output):
                def command(argv, **kwargs):
                    if "osascript" in argv:
                        return subprocess.CompletedProcess(argv, status, output, diagnostic)
                    if argv[0] == "ps":
                        return subprocess.CompletedProcess(argv, 1, "", "")
                    Path(argv[-1]).write_bytes(b"window screenshot")
                    return subprocess.CompletedProcess(argv, 0, b"", b"")

                with patch.object(native_den.platform, "system", return_value="Darwin"), \
                        patch.object(native_den.shutil, "which", side_effect=lambda tool: tool), \
                        patch.object(native_den.subprocess, "run", side_effect=command) as run:
                    direct = native_den.run_native_smoke(self.out)
                    guest = suite_ww08.run_native_den_guest(self.out, gui_uid=743)
                self.assertFalse(guest["satisfies_native_slot"])
                self.assertFalse(guest["scenario_verified"])
                probes = [call.args[0] for call in run.call_args_list if "osascript" in call.args[0]]
                self.assertEqual(len(probes), 2)
                self.assertEqual(probes[1][:3], ["launchctl", "asuser", "743"])
                for expected_status, result in (("key_sent", direct), ("passed", guest["den"])):
                    if failure is None:
                        self.assertEqual(result["status"], expected_status)
                        self.assertEqual(result["window_id"], "Wait report")
                        self.assertEqual(result["actions"][0]["key_code"], 48)
                        self.assertEqual(result["screenshot_sha256"], hashlib.sha256(b"window screenshot").hexdigest())
                        self.assertEqual(guest["window_pid"], 236)
                    else:
                        self.assertEqual(result["status"], "blocked")
                        self.assertEqual(result["blocked_reason"], failure.value)
                        self.assertEqual(result.get("os_error_number"), number)
                        if number is not None:
                            self.assertEqual(result["os_error"], output.split("\t", 2)[2])
                        if status:
                            self.assertEqual(result["os_error"], diagnostic)
                        self.assertFalse(result["screenshot_path"])

    def test_macos_missing_launchers_do_not_change_the_target_session(self):
        with patch.object(native_den.shutil, "which", return_value=None), \
                patch.object(native_den.subprocess, "run") as run:
            current = suite_ww08.run_native_den_guest(self.out, platform_name="macos")
            requested = suite_ww08.run_native_den_guest(self.out, platform_name="macos", gui_uid=275)
        run.assert_not_called()
        self.assertEqual(current["den"]["blocked_reason"], Failure.OSASCRIPT.value)
        self.assertEqual(requested["den"]["blocked_reason"], Failure.GUI_DOMAIN.value)
        self.assertFalse(requested["satisfies_native_slot"])

    def test_macos_failed_capture_cannot_reuse_prior_image(self):
        target = self.out / "ww08-native-den-macos.png"
        target.write_bytes(b"earlier image")
        executable = self.out / "app"
        executable.write_bytes(b"app")
        replies = [
            subprocess.CompletedProcess([], 0, "window\t42\tDocument", ""),
            subprocess.CompletedProcess([], 0, str(executable), ""),
            subprocess.CompletedProcess([], 1, b"", b""),
        ]
        with patch.object(native_den.shutil, "which", side_effect=lambda tool: tool), \
                patch.object(native_den.subprocess, "run", side_effect=replies):
            guest = suite_ww08.run_native_den_guest(self.out, platform_name="macos")
        self.assertFalse(guest["den"]["screenshot_path"])
        self.assertFalse(guest["den"]["screenshot_sha256"])
        self.assertEqual(guest["executable_sha256"], hashlib.sha256(b"app").hexdigest())
        self.assertEqual(target.read_bytes(), b"earlier image")

    def test_cli_keeps_a_blocked_native_receipt_and_exits_unsuccessfully(self):
        with patch.object(native_den.platform, "system", return_value="Other"), redirect_stdout(io.StringIO()):
            code = cli.main(["--native-smoke", "--out", str(self.out)])
        self.assertNotEqual(code, 0)
        receipt = json.loads((self.out / "native-den-smoke.json").read_text(encoding="utf-8"))
        self.assertEqual(receipt["status"], "blocked")
        self.assertEqual(receipt["surface"], "unsupported-other")
