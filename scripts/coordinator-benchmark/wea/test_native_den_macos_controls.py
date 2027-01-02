"""Control OS calls while checking the macOS participant and receipt boundary."""

import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from wea import native_den_macos as mac


class TestOwnedMacosDen(unittest.TestCase):
    def test_window_lookup_and_every_key_retain_owned_process_identity(self) -> None:
        cg = SimpleNamespace(returncode=0, stdout="17\n", stderr="")
        with patch.object(mac.subprocess, "run", return_value=cg) as run:
            self.assertEqual(mac._resolve_owned_window_id(42), 17)
            script = run.call_args.args[0][-1]
            self.assertIn("kCGWindowOwnerPID === 42", script)
            self.assertIn("kCGWindowLayer === 0", script)
        with patch.object(mac.subprocess, "run", side_effect=subprocess.TimeoutExpired("osascript", 2)), \
                patch.object(mac, "_osascript", return_value=(0, "31", "")) as ax:
            self.assertEqual(mac._resolve_owned_window_id(42), 31)
            self.assertIn("unix id is 42", ax.call_args.args[0])
        with patch.object(mac.subprocess, "run", return_value=SimpleNamespace(returncode=1, stdout="", stderr="")), \
                patch.object(mac, "_osascript", return_value=(0, "0", "")):
            self.assertIsNone(mac._resolve_owned_window_id(42))

        with patch.object(mac.time, "sleep"), patch.object(mac, "_osascript", side_effect=[
            (0, "", ""), (0, "", ""), (1, "", "Owned process lost focus"),
        ]) as run:
            with self.assertRaisesRegex(RuntimeError, "failed to send key code 53"):
                mac._send_owned_keystrokes(42, [48, 53, 99])
            self.assertEqual(run.call_count, 3)
            for call in run.call_args_list[1:]:
                script = call.args[0]
                self.assertIn("unix id is 42", script)
                self.assertLess(script.index("frontmost of ownedProcess"), script.index("key code"))

    def test_screenshot_requires_new_bytes_from_the_requested_window(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp) / "next.png"
            dest.write_bytes(b"stale")
            with patch.object(mac.subprocess, "run", return_value=SimpleNamespace(returncode=0, stderr="")):
                receipt = mac.capture_owned_window_screenshot(37, dest)
            self.assertFalse(receipt["captured"])
            self.assertEqual(receipt["bytes"], 0)
            self.assertEqual(dest.read_bytes(), b"stale")

            def capture(command, **_):
                self.assertEqual(command[:5], ["screencapture", "-l", "37", "-o", "-x"])
                self.assertNotEqual(Path(command[-1]), dest)
                Path(command[-1]).write_bytes(b"new screenshot bytes")
                return SimpleNamespace(returncode=0, stderr="")

            with patch.object(mac.subprocess, "run", side_effect=capture):
                receipt = mac.capture_owned_window_screenshot(37, dest)
            self.assertTrue(receipt["captured"])
            self.assertEqual(receipt["bytes"], len(b"new screenshot bytes"))
            self.assertEqual(dest.read_bytes(), b"new screenshot bytes")
            with patch.object(mac.subprocess, "run", side_effect=subprocess.TimeoutExpired("screencapture", 2)):
                receipt = mac.capture_owned_window_screenshot(37, dest)
            self.assertFalse(receipt["captured"])
            self.assertEqual(receipt["stderr"], "screencapture_timeout")

    def test_fixture_identity_is_checked_before_any_input(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "out"
            with patch.object(mac.platform, "system", return_value="Darwin"), \
                    patch.object(mac, "collect_provenance", return_value={"product_source": {"verified": True}}), \
                    patch.object(mac, "read_host_process_table", return_value={"alive": {"42": {}}}), \
                    patch.object(mac, "_resolve_owned_window_id", return_value=19), \
                    patch.object(mac, "_api_readback", side_effect=[{"id": "different"}, OSError("unavailable")]), \
                    patch.object(mac, "_send_owned_keystrokes") as keyboard:
                for failure in ("different fixture", "unavailable fixture"):
                    with self.subTest(failure=failure):
                        evidence = mac.run_macos_native_den(
                            out, api_url="http://127.0.0.1", token="synthetic", session_id="fixture",
                            profile_dir=Path(tmp) / "profile", owned_pid=42,
                        )
                        self.assertEqual(evidence["blocked_reason"], "fixture_session_readback_mismatch")
                        self.assertFalse(evidence["passed"])
                        self.assertEqual(json.loads((out / "native-den-macos-receipt.json").read_text()), evidence)
            keyboard.assert_not_called()

    def test_each_missing_precondition_blocks_the_run_and_sends_no_further_input(self) -> None:
        cases = {
            "unverified_product_engine_provenance": {"verified": False},
            "missing_fixture_session_id": {"session_id": ""},
            "no_owned_app_pid_attributed": {"owned_pid": None},
            "owned_pid_42_not_alive": {"alive": {}},
            "unable_to_attribute_cgwindow_for_pid_42": {"window": None},
            "Owned process lost focus": {"keys": RuntimeError("Owned process lost focus")},
        }
        for reason, missing in cases.items():
            with self.subTest(reason=reason), tempfile.TemporaryDirectory() as tmp:
                out = Path(tmp) / "out"
                provenance = {"product_source": {"verified": missing.get("verified", True)}}
                with patch.object(mac.platform, "system", return_value="Darwin"), \
                        patch.object(mac, "collect_provenance", return_value=provenance), \
                        patch.object(mac, "read_host_process_table", return_value={"alive": missing.get("alive", {"42": {}})}), \
                        patch.object(mac, "_resolve_owned_window_id", return_value=missing.get("window", 19)), \
                        patch.object(mac, "_api_readback", return_value={"id": "fixture"}), \
                        patch.object(mac, "_read_focused_element", return_value="sidebar"), \
                        patch.object(mac, "_send_owned_keystrokes", side_effect=missing.get("keys")) as keyboard, \
                        patch.object(mac, "capture_owned_window_screenshot") as capture:
                    evidence = mac.run_macos_native_den(
                        out, api_url="http://127.0.0.1", token="synthetic", session_id=missing.get("session_id", "fixture"),
                        profile_dir=Path(tmp) / "profile", owned_pid=missing.get("owned_pid", 42),
                    )
                self.assertEqual((evidence["status"], evidence["blocked_reason"]), ("blocked", reason))
                self.assertFalse(evidence["passed"])
                self.assertEqual(json.loads((out / "native-den-macos-receipt.json").read_text()), evidence)
                self.assertEqual(keyboard.called, "keys" in missing)
                capture.assert_not_called()

    def test_owned_app_runs_produce_evidence_and_close_only_their_launch(self) -> None:
        for launcher in ("decision-driver", "tauri"):
            with self.subTest(launcher=launcher), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve(strict=True)
                profile = root / "profile"
                process = Mock(pid=42)
                process.poll.return_value = None
                process.wait.side_effect = [subprocess.TimeoutExpired("owned-app", 2), 0]
                desktop = root / "app-bin"
                desktop.write_bytes(b"synthetic desktop")

                def apple_script(script, **_kwargs):
                    self.assertIn("unix id is 42", script)
                    if "AXFocusedUIElement" in script:
                        return 0, next(focus), ""
                    return 0, "", ""

                focus = iter(("AXButton:Sidebar", "AXTextArea:Chat"))
                with patch.object(mac.platform, "system", return_value="Darwin"), \
                        patch.object(mac, "collect_provenance", return_value={"product_source": {"verified": True}}), \
                        patch.object(mac, "read_host_process_table", return_value={"alive": {"42": {"pid": 42}}}), \
                        patch.object(mac, "_resolve_owned_window_id", return_value=51), \
                        patch.object(mac, "_api_readback", return_value={"id": "fixture", "status": "idle"}), \
                        patch.object(mac.subprocess, "Popen", return_value=process) as launch, \
                        patch.object(mac, "_osascript", side_effect=apple_script), \
                        patch.object(mac.time, "sleep"), \
                        patch.object(mac, "capture_owned_window_screenshot", return_value={"captured": True}) as capture:
                    if launcher == "tauri":
                        report = mac.run_macos_tauri_native(
                            desktop, root / "out", api_url="http://127.0.0.1", token="synthetic", profile_dir=profile,
                        )
                    else:
                        report = mac.run_macos_native_den(
                            root / "out", api_url="http://127.0.0.1", token="synthetic", session_id="fixture",
                            profile_dir=profile, launch_den=True,
                        )
                self.assertEqual(report["status"], "passed")
                self.assertTrue(report["focus_transition"]["transitioned"])
                self.assertEqual([step.get("code") for step in report["keyboard_steps"]], [None, 48, 48, 53])
                self.assertEqual(capture.call_args.args[0], 51)
                self.assertEqual(launch.call_args.kwargs["env"]["LYCAON_CONFIG_DIR"],
                                 str(profile / "config" if launcher == "tauri" else profile))
                self.assertTrue(launch.call_args.kwargs["stdout"].closed)
                process.terminate.assert_called_once()
                process.kill.assert_called_once()

    def test_tauri_blocked_launch_retains_only_observed_evidence(self) -> None:
        provenance = {"product_source": {"verified": True}}
        steps = [{"code": 48}]
        for block in ("exit", "window", "keyboard", "capture"):
            with self.subTest(block=block), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve()
                app = root / "app"
                app.write_bytes(b"desktop")
                process = Mock(pid=42, returncode=1 if block == "exit" else None)
                process.poll.return_value = process.returncode
                denied = RuntimeError("unavailable") if block == "keyboard" else None
                with patch.object(mac.platform, "system", return_value="Darwin"), \
                        patch.object(mac, "collect_provenance", return_value=provenance), \
                        patch.object(mac.subprocess, "Popen", return_value=process), \
                        patch.object(mac.time, "sleep"), \
                        patch.object(mac, "read_host_process_table", return_value={}), \
                        patch.object(mac, "_resolve_owned_window_id", return_value=51), \
                        patch.object(mac, "_read_focused_element", side_effect=["sidebar", "chat"]), \
                        patch.object(mac, "_send_owned_keystrokes", side_effect=denied, return_value=steps) as keys, \
                        patch.object(mac, "capture_owned_window_screenshot", return_value={"captured": False}) as shot:
                    result = mac.run_macos_tauri_native(app, root, startup_timeout_s=0 if block == "window" else 15)
                saved = json.loads((root / "native-den-macos-tauri-receipt.json").read_text())
                self.assertEqual(result, saved)
                self.assertEqual(saved["status"], "blocked")
                self.assertFalse(saved["passed"])
                self.assertTrue(saved["blocked_reason"])
                self.assertEqual(saved["provenance"], provenance)
                self.assertEqual(saved["app_pid"], process.pid)
                self.assertEqual(saved["app_bin"], str(app))
                self.assertEqual(process.terminate.called, block != "exit")
                self.assertEqual(process.wait.called, block != "exit")
                has_window = block in ("keyboard", "capture")
                self.assertEqual(saved.get("owned_window_id"), 51 if has_window else None)
                self.assertEqual(keys.called, has_window)
                self.assertEqual(shot.called, block == "capture")
                if block == "capture":
                    self.assertFalse(saved["screenshot"]["captured"])
                    self.assertEqual(saved["keyboard_steps"], steps)
                    self.assertEqual(saved["focus_transition"], {"before": "sidebar", "after": "chat"})
                else:
                    self.assertNotIn("screenshot", saved)
                    self.assertNotIn("keyboard_steps", saved)

    def test_macos_receipts_screen_leaked_tokens_before_writing_to_disk(self) -> None:
        canary = "WEA_CANARY_macos_receipt_token_123456"
        provenance = {"product_source": {"verified": True}}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            app = root / "app"
            app.write_bytes(b"desktop")
            process = Mock(pid=42, returncode=1)
            process.poll.return_value = 1
            with patch.object(mac.platform, "system", return_value="Darwin"), \
                    patch.object(mac, "collect_provenance", return_value=provenance), \
                    patch.object(mac.subprocess, "Popen", return_value=process), \
                    patch.object(mac, "read_host_process_table", return_value={}), \
                    patch.object(mac, "_api_readback", return_value={"leaked": canary}):
                result = mac.run_macos_tauri_native(
                    app, root / "tauri-out", api_url="http://127.0.0.1", token=canary,
                )
            disk_text = (root / "tauri-out" / "native-den-macos-tauri-receipt.json").read_text(encoding="utf-8")
            self.assertNotIn(canary, disk_text)
            self.assertEqual(result["status"], "blocked")
            self.assertEqual(result["blocked_reason"], "canary_in_receipt")
            self.assertFalse(result["passed"])
            self.assertEqual(json.loads(disk_text), result)

            with patch.object(mac.platform, "system", return_value="Darwin"), \
                    patch.object(mac, "collect_provenance", return_value=provenance), \
                    patch.object(mac, "read_host_process_table", return_value={"alive": {"42": {}}}), \
                    patch.object(mac, "_resolve_owned_window_id", return_value=19), \
                    patch.object(mac, "_api_readback", return_value={"id": "fixture", "status": canary}), \
                    patch.object(mac, "_read_focused_element", side_effect=["sidebar", "chat"]), \
                    patch.object(mac, "_send_owned_keystrokes", return_value=[{"code": 48}]), \
                    patch.object(mac, "capture_owned_window_screenshot", return_value={"captured": True}):
                native_result = mac.run_macos_native_den(
                    root / "native-out", api_url="http://127.0.0.1", token=canary,
                    session_id="fixture", profile_dir=root / "profile", owned_pid=42,
                )
            native_disk = (root / "native-out" / "native-den-macos-receipt.json").read_text(encoding="utf-8")
            self.assertNotIn(canary, native_disk)
            self.assertEqual(native_result["status"], "blocked")
            self.assertEqual(native_result["blocked_reason"], "canary_in_receipt")
            self.assertFalse(native_result["passed"])
            self.assertEqual(json.loads(native_disk), native_result)
