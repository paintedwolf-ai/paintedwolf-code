import hashlib
import json
from pathlib import Path
import plistlib
import signal
from types import SimpleNamespace
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import call, patch

from . import native_desktop
from .native import keyboard_probe_build


class MacProbeBoundaryTests(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.probe = self.root / "Fixture Keyboard Probe.app"
        self.bundle = self.root / "Fixture Den.app"

    def ready(self, read, _description, seconds=25):
        value = read()
        if not value:
            raise TimeoutError
        return value

    def test_probe_permissions_precede_launch_and_reused_pid_survives_cleanup(self):
        profile = {"accessibility": True, "screenRecording": True}

        def open_fixture(bundle, directory, *, env=None, args=()):
            if bundle == self.probe:
                self.assertIsNone(env)
                self.assertEqual(args[0], "--status")
                args[1].write_text(json.dumps(profile))
            else:
                self.assertEqual(bundle, self.bundle)
                self.assertEqual(env, {"LYCAON_ATTACH_ONLY": "1"})

        with (
            patch.object(native_desktop, "PROBE", self.probe),
            patch.object(native_desktop, "_wait", side_effect=self.ready),
            patch.object(native_desktop, "_gui_open", side_effect=open_fixture) as open_app,
            patch.object(native_desktop, "_check_executable") as verify,
            patch.object(native_desktop.os, "kill") as kill,
        ):
            for same_pid in (False, True):
                profile["accessibility"] = same_pid
                with patch.object(native_desktop, "_app_processes", side_effect=[{}, {72: "original"}, {72: "reused"}]):
                    if not same_pid:
                        with self.assertRaises(RuntimeError):
                            native_desktop._mac_boot(self.bundle, self.root / "engine", self.root, {})
                        self.assertEqual(open_app.call_count, 1)
                        continue
                    window, stop = native_desktop._mac_boot(
                        self.bundle, self.root / "engine", self.root, {"LYCAON_ATTACH_ONLY": "1"},
                    )
                    self.assertEqual(window.pid, 72)
                    stop()
            self.assertEqual(open_app.call_args_list[-1],
                             call(self.bundle, self.root, env={"LYCAON_ATTACH_ONLY": "1"}))
            verify.assert_called_with(self.probe / "Contents/MacOS/GroundingKeyboardProbe", native_desktop.PROBE_DIGEST)
            kill.assert_not_called()

    def test_owned_pid_gets_stopped_when_its_start_receipt_matches(self):
        status = self.root / "gui-permissions.json"
        status.write_text('{"accessibility":true,"screenRecording":true}')
        with (
            patch.object(native_desktop, "_gui_open"),
            patch.object(native_desktop, "_check_executable"),
            patch.object(native_desktop, "_wait", side_effect=self.ready),
            patch.object(native_desktop, "_app_processes", side_effect=[{}, {72: "start"}, {72: "start"}, {}]),
            patch.object(native_desktop.os, "kill") as kill,
        ):
            _, stop = native_desktop._mac_boot(self.bundle, self.root / "engine", self.root, {})
            stop()
        kill.assert_called_once_with(72, signal.SIGTERM)

    def test_drive_requires_matching_pid_keyboard_receipt_and_screenshot(self):
        window = native_desktop.MacWindow(self.bundle, 72)

        for name, pid, screenshot in (("owned", 72, True), ("foreign", 73, True), ("missing", 72, False)):
            with self.subTest(name=name):
                def run_probe(probe, directory, *, args):
                    self.assertEqual((probe, args[0], args[1]), (self.probe, 72, self.bundle))
                    self.assertEqual(directory, args[2])
                    steps = json.loads(args[3].read_text())
                    self.assertEqual(steps[0]["untilFocus"], steps[1]["requireFocus"])
                    self.assertEqual([entry["key"] for entry in steps], ["Tab", "Return"])
                    (directory / "native-keyboard-result.json").write_text(
                        json.dumps({"appPID": pid, "key": "Sequence"}),
                    )
                    if screenshot:
                        (directory / "native-den-macos.png").touch()

                with (
                    patch.object(native_desktop, "PROBE", self.probe),
                    patch.object(native_desktop, "_gui_open", side_effect=run_probe),
                    patch.object(native_desktop, "_wait", side_effect=self.ready),
                ):
                    if name == "owned":
                        self.assertEqual(window.drive(self.root / name, "fixture-open")["appPID"], 72)
                    else:
                        with self.assertRaises(RuntimeError):
                            window.drive(self.root / name, "fixture-open")

    def test_desktop_releases_the_selected_window_when_capture_raises(self):
        ticket = "fixture-attach-token"
        engine = SimpleNamespace(config_dir=self.root / "engine", token=ticket)
        response = object()
        failure = OSError("fixture capture failed")
        released = []

        def release():
            released.append(response)

        with (
            patch.object(native_desktop.sys, "platform", "darwin"),
            patch.object(native_desktop, "_mac_boot", return_value=(response, release)) as boot,
        ):
            with self.assertRaises(OSError) as raised:
                with native_desktop._desktop(self.bundle, self.root / "den", self.root, engine) as window:
                    self.assertIs(window, response)
                    raise failure
        self.assertIs(raised.exception, failure)
        self.assertEqual(released, [response])
        self.assertEqual(boot.call_args.args[3], {
            "LYCAON_ATTACH_ONLY": "1", "LYCAON_DEV": "1",
            "LYCAON_CONFIG_DIR": str(engine.config_dir), "LYCAON_API_TOKEN": ticket,
        })

    def test_failed_gui_launch_never_echoes_the_fixture_bearer(self):
        key = "fixture-attach-token"
        error = SimpleNamespace(returncode=9, stderr=f"failed with {key}")
        with (
            patch.object(native_desktop, "_command", return_value="fixture-user"),
            patch.object(native_desktop.subprocess, "run", return_value=error) as execute,
        ):
            with self.assertRaises(RuntimeError) as raised:
                native_desktop._gui_open(self.bundle, self.root, env={"LYCAON_API_TOKEN": key}, args=(72,))
        self.assertNotIn(key, str(raised.exception))
        command = execute.call_args.args[0]
        self.assertIn("LYCAON_API_TOKEN=" + key, command)
        self.assertEqual(command[-2:], ["--args", "72"])
        self.assertFalse(execute.call_args.kwargs["check"])

    def test_staged_probe_manifest_pins_the_signed_executable(self):
        invocations = []
        signed_bytes = b"fixture executable after signing"

        def tool(argv, *, check):
            self.assertTrue(check)
            invocations.append(argv)
            if argv[0] == "xcrun":
                self.assertEqual(Path(argv[-3]).name, "KeyboardProbe.swift")
                Path(argv[-1]).write_bytes(b"fixture executable before signing")
            elif argv[:2] == ["/usr/bin/codesign", "--force"]:
                (Path(argv[-1]) / "Contents/MacOS/GroundingKeyboardProbe").write_bytes(signed_bytes)

        with patch.object(keyboard_probe_build.subprocess, "run", side_effect=tool):
            binary = keyboard_probe_build.build_probe(self.root)
        bundle = binary.parents[2]
        with (bundle / "Contents/Info.plist").open("rb") as stream:
            metadata = plistlib.load(stream)
        self.assertEqual(metadata["CFBundleExecutable"], binary.name)
        self.assertTrue(metadata["LSUIElement"])
        self.assertEqual([argv[:2] for argv in invocations], [
            ["xcrun", "swiftc"], ["/usr/bin/plutil", "-lint"],
            ["/usr/bin/codesign", "--force"], ["/usr/bin/codesign", "--verify"],
        ])
        expected = f"{hashlib.sha256(signed_bytes).hexdigest()}  {binary.relative_to(self.root)}\n"
        self.assertEqual((self.root / "probe-SHA256SUMS").read_text(), expected)
