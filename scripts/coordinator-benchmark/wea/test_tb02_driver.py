"""Unit tests for TB02 D12 owned-window native Den desktop drivers (Linux WebKitGTK & macOS WKWebView)."""

from __future__ import annotations

from contextlib import redirect_stdout
import io
import json
import pathlib
import struct
import sys
import tempfile
import unittest
from unittest import mock

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from wea import desktop_driver, native_den_linux
from wea.fixtures_net import RecordingHTTPFixture


def _minimal_png_bytes(width: int = 1280, height: int = 800) -> bytes:
    ihdr_data = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return b"\x89PNG\r\n\x1a\n" + struct.pack(">I", len(ihdr_data)) + b"IHDR" + ihdr_data + b"\x00\x00\x00\x00"


class TestTB02DesktopDrivers(unittest.TestCase):
    def test_tauri_layout_onboarding_requires_a_delivered_mode_choice(self) -> None:
        layout = {"found": True}
        choice = {"found": True, "invoked": False, "center": [15, 20]}
        for sent in (False, True):
            with self.subTest(sent=sent), \
                    mock.patch.object(native_den_linux, "_activate_atspi_match", side_effect=[layout, choice]), \
                    mock.patch.object(native_den_linux, "_activate_atspi_button", return_value={"invoked": True}) as next_step, \
                    mock.patch.object(native_den_linux, "_click_x11_window_point", return_value={"sent": sent}) as click:
                events = native_den_linux._advance_layout_choice(92, 81)
                click.assert_called_once_with(81, 15, 20)
                self.assertEqual(events[1], {"step": "choose_files_and_chat_click", "sent": sent})
                if sent:
                    next_step.assert_called_once_with(92, "Continue", invoke=True)
                else:
                    next_step.assert_not_called()

    def test_tauri_attach_validates_seeded_daemon_ownership_before_authenticated_readback(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            config = root / "config"
            config.mkdir()
            daemon = mock.Mock(pid=123, **{"poll.return_value": None})
            manifest = config / "daemon.json"
            manifest.write_text(json.dumps({"host": "127.0.0.1", "port": 4567, "pid": daemon.pid}))
            with mock.patch.object(native_den_linux.subprocess, "Popen", return_value=daemon) as spawn, \
                    mock.patch.object(native_den_linux, "_api_readback") as readback:
                with native_den_linux._serve_seeded_profile(root / "engine", config, root / "resources") as (proc, url, token):
                    self.assertIs(proc, daemon)
                    self.assertEqual(url, "http://127.0.0.1:4567")
                    spawn_env = spawn.call_args.kwargs["env"]
                    self.assertEqual(spawn_env["LYCAON_CONFIG_DIR"], str(config))
                    self.assertEqual(spawn_env["LYCAON_ENGINE_ROOT"], str(root / "resources"))
                    self.assertEqual(spawn_env["LYCAON_API_TOKEN"], token)
                    readback.assert_called_once_with(url, token, "/v1/projects")
                    self.assertNotIn(token, manifest.read_text())
                daemon.terminate.assert_called_once()

            manifest.write_text(json.dumps({"host": "127.0.0.1", "port": 4567, "pid": daemon.pid + 1}))
            daemon.reset_mock()
            with mock.patch.object(native_den_linux.subprocess, "Popen", return_value=daemon), \
                    mock.patch.object(native_den_linux, "_api_readback") as readback, \
                    mock.patch.object(native_den_linux.time, "monotonic", side_effect=[0, 1, 36]), \
                    mock.patch.object(native_den_linux.time, "sleep"), \
                    self.assertRaisesRegex(RuntimeError, "owned seeded daemon"):
                with native_den_linux._serve_seeded_profile(root / "engine", config, None):
                    self.fail("foreign daemon manifest provided a custody witness")
            readback.assert_not_called()
            daemon.terminate.assert_called_once()

    def test_parse_png_info_valid_and_invalid(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            valid = root / "ok.png"
            valid.write_bytes(_minimal_png_bytes(1280, 800))
            info = native_den_linux.parse_png_info(valid)
            self.assertTrue(info["valid_png"])
            self.assertEqual(info["width"], 1280)
            self.assertEqual(info["height"], 800)
            self.assertEqual(len(info["sha256"]), 64)

            bad = root / "bad.png"
            bad.write_bytes(b"not a png")
            bad_info = native_den_linux.parse_png_info(bad)
            self.assertFalse(bad_info["valid_png"])

    def test_macos_wkwebview_native_dispatch_and_fail_closed_checks(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            out_ok = root / "mac-ok"

            def fake_run_ok(cmd, **kwargs):
                png_dest = pathlib.Path(cmd[-1])
                png_dest.parent.mkdir(parents=True, exist_ok=True)
                png_dest.write_bytes(_minimal_png_bytes(1280, 800))
                payload = {
                    "schema": "wea-native-den-macos-wkwebview-v1",
                    "tier": "native-den-wkwebview",
                    "owned_window_number": 4242,
                    "pid": 9999,
                    "session_id": "sess-mac-1",
                    "focus_before": {"tagName": "TEXTAREA", "key": "TEXTAREA|||"},
                    "focus_after": {"tagName": "BUTTON", "key": "BUTTON|send||Send"},
                    "focus_changed": True,
                    "api_readback": {"connected": True, "view": "chat"},
                    "screenshot_path": str(png_dest),
                    "screenshot_bytes": len(_minimal_png_bytes(1280, 800)),
                    "passed": True,
                }
                return mock.Mock(returncode=0, stdout=json.dumps(payload) + "\n", stderr="")

            with (
                mock.patch.object(desktop_driver, "collect_provenance", return_value={"product_source": {"verified": True}, "harness_source": {"git_head": "abc"}}),
                mock.patch.object(desktop_driver.subprocess, "run", side_effect=fake_run_ok),
            ):
                rec = desktop_driver.run_desktop_driver(
                    "macos-wkwebview-native",
                    "http://127.0.0.1:4173",
                    out_ok,
                    webkit_harness_bin=root / "webkit-harness",
                )
            self.assertTrue(rec["passed"])
            self.assertEqual(rec["schema"], "wea-native-den-macos-wkwebview-v1")
            self.assertEqual(rec["tier"], "native-den-wkwebview")
            self.assertEqual(rec["owned_window_number"], 4242)
            self.assertEqual(rec["screenshot_dimensions"], [1280, 800])
            self.assertEqual(len(rec["screenshot_sha256"]), 64)
            disk_ok = json.loads((out_ok / "native-den-macos-wkwebview-receipt.json").read_text(encoding="utf-8"))
            self.assertEqual(disk_ok["schema"], "wea-native-den-macos-wkwebview-v1")
            self.assertEqual(disk_ok["tier"], "native-den-wkwebview")

            # Fail-closed: focus_changed=False MUST NOT pass even with rc=0 and valid PNG.
            out_fail = root / "mac-fail"

            def fake_run_no_focus(cmd, **kwargs):
                png_dest = pathlib.Path(cmd[-1])
                png_dest.parent.mkdir(parents=True, exist_ok=True)
                png_dest.write_bytes(_minimal_png_bytes(1280, 800))
                payload = {
                    "schema": "wea-native-den-macos-wkwebview-v1",
                    "tier": "native-den-wkwebview",
                    "owned_window_number": 4242,
                    "pid": 9999,
                    "focus_changed": False,
                    "passed": True,
                }
                return mock.Mock(returncode=0, stdout=json.dumps(payload) + "\n", stderr="")

            with (
                mock.patch.object(desktop_driver, "collect_provenance", return_value={"product_source": {"verified": True}, "harness_source": {"git_head": "abc"}}),
                mock.patch.object(desktop_driver.subprocess, "run", side_effect=fake_run_no_focus),
            ):
                rec_fail = desktop_driver.run_desktop_driver(
                    "macos-wkwebview-native",
                    "http://127.0.0.1:4173",
                    out_fail,
                    webkit_harness_bin=root / "webkit-harness",
                )
            self.assertFalse(rec_fail["passed"])

    def test_cli_records_authenticated_readback_from_the_probed_session(self) -> None:
        token = "fixture-wkwebview-token"
        routes = {"/health": (200, {"status": "ok"}),
                  "/v1/sessions/fixture-session": (200, {"id": "fixture-session"})}

        def harness(command, **_):
            dest = pathlib.Path(command[-1])
            dest.write_bytes(_minimal_png_bytes(800, 600))
            observed = {
                "schema": "wea-native-den-macos-wkwebview-v1",
                "tier": "native-den-wkwebview",
                "session_id": "fixture-session",
                "focus_changed": True,
                "passed": True,
            }
            return mock.Mock(returncode=0, stdout=json.dumps(observed), stderr="")

        with (tempfile.TemporaryDirectory() as tmp, redirect_stdout(io.StringIO()) as output,
              RecordingHTTPFixture(routes=routes, redact_tokens=(token,)) as api,
              mock.patch.object(desktop_driver, "collect_provenance",
                                return_value={"product_source": {"verified": True}}),
              mock.patch.object(desktop_driver.subprocess, "run", side_effect=harness)):
            out = pathlib.Path(tmp) / "receipt"
            status = desktop_driver.main([
                "--mode", "macos-wkwebview-native", "--url", f"{api.base_url}/fixture", "--api-url", api.base_url,
                "--token", token, "--out", str(out), "--webkit-harness-bin", str(pathlib.Path(tmp) / "harness"),
            ])
            self.assertEqual(status, 0)
            receipt_file = out / "native-den-macos-wkwebview-receipt.json"
            text = receipt_file.read_text(encoding="utf-8")
            self.assertNotIn(token, text)
            receipt = json.loads(text)
            stdout_receipt = json.loads(output.getvalue())
            self.assertEqual(receipt, stdout_receipt)
            self.assertEqual(receipt["schema"], "wea-native-den-macos-wkwebview-v1")
            self.assertEqual(receipt["tier"], "native-den-wkwebview")
            self.assertEqual(receipt["live_api_readback"], {"health": {"status": "ok"},
                                                          "session": {"id": "fixture-session"}})
            self.assertEqual(receipt["screenshot_dimensions"], [800, 600])
            self.assertEqual([record["path"] for record in api.records()], list(routes))
            self.assertTrue(all(record["header_canary_matched"] for record in api.records()))

    def test_cli_rejects_missing_schema_crossed_modes_conflicting_tier_and_single_browser_markers(self) -> None:
        token = "fixture-wkwebview-token"
        routes = {"/health": (200, {"status": "ok"}),
                  "/v1/sessions/fixture-session": (200, {"id": "fixture-session"})}
        base_ok = {"session_id": "fixture-session", "focus_changed": True, "passed": True}
        rejected_payloads = {
            "absent_schema": {**base_ok, "tier": "native-den-wkwebview"},
            "crossed_linux_tauri": {
                **base_ok,
                "schema": "wea-native-den-linux-tauri-v1",
                "tier": "native-den-tauri-app",
            },
            "conflicting_tier": {
                **base_ok,
                "schema": "wea-native-den-macos-wkwebview-v1",
                "tier": "native-den-linux",
            },
            "single_browser_schema": {
                **base_ok,
                "schema": "wea-desktop-browser-den-v1",
                "tier": "native-den-wkwebview",
            },
            "single_browser_tier": {
                **base_ok,
                "schema": "wea-native-den-macos-wkwebview-v1",
                "tier": "desktop-browser",
            },
            "single_is_tauri_false": {
                **base_ok,
                "schema": "wea-native-den-macos-wkwebview-v1",
                "tier": "native-den-wkwebview",
                "is_tauri_runtime": False,
            },
            "single_browser_name": {
                **base_ok,
                "schema": "wea-native-den-macos-wkwebview-v1",
                "tier": "native-den-wkwebview",
                "browser_name": "chromium",
            },
            "real_browser_shaped": {
                **base_ok,
                "schema": "wea-desktop-browser-den-v1",
                "tier": "desktop-browser",
                "is_tauri_runtime": False,
                "browser_name": "chromium",
            },
        }
        for name, observed in rejected_payloads.items():
            def make_harness(payload: dict[str, object]):
                def harness(command, **_):
                    dest = pathlib.Path(command[-1])
                    dest.write_bytes(_minimal_png_bytes(800, 600))
                    return mock.Mock(returncode=0, stdout=json.dumps(payload), stderr="")
                return harness

            with (self.subTest(case=name), tempfile.TemporaryDirectory() as tmp,
                  redirect_stdout(io.StringIO()) as output,
                  RecordingHTTPFixture(routes=routes, redact_tokens=(token,)) as api,
                  mock.patch.object(desktop_driver, "collect_provenance",
                                    return_value={"product_source": {"verified": True}}),
                  mock.patch.object(desktop_driver.subprocess, "run", side_effect=make_harness(observed))):
                out = pathlib.Path(tmp) / "receipt"
                with self.assertRaises(ValueError):
                    desktop_driver.main([
                        "--mode", "macos-wkwebview-native", "--url", f"{api.base_url}/fixture",
                        "--api-url", api.base_url, "--token", token, "--out", str(out),
                        "--webkit-harness-bin", str(pathlib.Path(tmp) / "harness"),
                    ])
                self.assertFalse((out / "native-den-macos-wkwebview-receipt.json").exists())
                self.assertEqual(output.getvalue(), "")

    def test_cli_screens_canary_leak_into_blocked_failure_receipt(self) -> None:
        token = "fixture-secret-canary-token"
        routes = {"/health": (200, {"status": "ok"}),
                  "/v1/sessions/fixture-session": (200, {"id": "fixture-session", "leak": token})}

        def harness(command, **_):
            dest = pathlib.Path(command[-1])
            dest.write_bytes(_minimal_png_bytes(800, 600))
            observed = {
                "schema": "wea-native-den-macos-wkwebview-v1",
                "tier": "native-den-wkwebview",
                "session_id": "fixture-session",
                "focus_changed": True,
                "passed": True,
            }
            return mock.Mock(returncode=0, stdout=json.dumps(observed), stderr="")

        with (tempfile.TemporaryDirectory() as tmp, redirect_stdout(io.StringIO()) as output,
              RecordingHTTPFixture(routes=routes, redact_tokens=(token,)) as api,
              mock.patch.object(desktop_driver, "collect_provenance",
                                return_value={"product_source": {"verified": True}}),
              mock.patch.object(desktop_driver.subprocess, "run", side_effect=harness)):
            out = pathlib.Path(tmp) / "receipt"
            status = desktop_driver.main([
                "--mode", "macos-wkwebview-native", "--url", f"{api.base_url}/fixture",
                "--api-url", api.base_url, "--token", token, "--out", str(out),
                "--webkit-harness-bin", str(pathlib.Path(tmp) / "harness"),
            ])
            self.assertEqual(status, 1)
            text = (out / "native-den-macos-wkwebview-receipt.json").read_text(encoding="utf-8")
            self.assertNotIn(token, text)
            self.assertNotIn(token, output.getvalue())
            disk = json.loads(text)
            stdout_rec = json.loads(output.getvalue())
            self.assertEqual(disk, stdout_rec)
            self.assertEqual(disk["schema"], "wea-native-den-macos-wkwebview-v1")
            self.assertEqual(disk["tier"], "native-den-wkwebview")
            self.assertEqual(disk["status"], "blocked")
            self.assertEqual(disk["blocked_reason"], "canary_in_receipt")
            self.assertFalse(disk["passed"])

    def test_wkwebview_receipt_blocks_unverified_and_malformed_probe_results(self) -> None:
        cases = ((False, "unverified_product_engine_provenance"), (True, "webkit_harness_no_json_receipt (rc=0)"))
        for verified, reason in cases:
            with (self.subTest(verified=verified), tempfile.TemporaryDirectory() as tmp,
                  mock.patch.object(desktop_driver, "collect_provenance",
                                    return_value={"product_source": {"verified": verified}}),
                  mock.patch.object(desktop_driver.subprocess, "run",
                                    return_value=mock.Mock(returncode=0, stdout="{invalid}", stderr="")) as harness):
                out = pathlib.Path(tmp)
                receipt = desktop_driver.run_macos_wkwebview_native("http://127.0.0.1/fixture", out)
                self.assertEqual(harness.call_count, int(verified))
                self.assertFalse(receipt["passed"])
                self.assertEqual(receipt["status"], "blocked")
                self.assertEqual(receipt["blocked_reason"], reason)
                self.assertEqual(json.loads((out / "native-den-macos-wkwebview-receipt.json").read_text("utf-8")), receipt)

    def test_linux_webkitgtk_native_dispatch_passes_through(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            expected = {"tier": "native-den-webkitgtk", "owned_window_id": 12345, "focus_changed": True, "passed": True}
            with mock.patch.object(desktop_driver, "run_linux_native_den", return_value=expected) as m:
                got = desktop_driver.run_desktop_driver("linux-webkitgtk-native", "http://127.0.0.1:4173", root / "lin")
            self.assertEqual(got, expected)
            m.assert_called_once()

    def test_linux_tauri_native_dispatch_and_receipt(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            fake_app = root / "painted-wolf-code"
            fake_app.write_bytes(b"#!/bin/sh\nsleep 30\n")
            fake_app.chmod(0o755)
            out_dir = root / "tauri-out"

            shot_idx = [0]

            def fake_capture(xid, dest):
                shot_idx[0] += 1
                w = 1280 if shot_idx[0] == 1 else 1281
                dest.write_bytes(_minimal_png_bytes(w, 800))
                return {"tool": "import", **native_den_linux.parse_png_info(dest)}

            atspi_seq = [
                ({"available": True, "observed": True, "app_name": "painted-wolf-code", "focused_role": "entry", "focused_center": [100, 700]}, "entry\0Composer"),
                ({"available": True, "observed": True, "app_name": "painted-wolf-code", "focused_role": "push button", "focused_center": [200, 700]}, "push button\0Send"),
                ({"available": True, "observed": True, "app_name": "painted-wolf-code", "focused_role": "push button", "focused_center": [200, 700]}, "push button\0Send"),
            ]
            with (
                mock.patch.object(native_den_linux, "_find_x11_window_for_pid", return_value=77777),
                mock.patch.object(
                    native_den_linux,
                    "_wait_for_spawned_engine",
                    return_value={"ready": True, "engine_url": "http://127.0.0.1:41234", "engine_pid": 88888, "health": {"status": "ok"}},
                ),
                mock.patch.object(native_den_linux, "_probe_atspi_focus", side_effect=atspi_seq),
                mock.patch.object(native_den_linux, "_send_x11_key", return_value={"sent": True, "key": "Tab", "window_id": 77777}),
                mock.patch.object(native_den_linux, "_capture_x11_window_png", side_effect=fake_capture),
                mock.patch.object(native_den_linux.time, "sleep", return_value=None),
            ):
                rec = desktop_driver.run_desktop_driver(
                    "linux-tauri-native",
                    "",
                    out_dir,
                    app_bin=fake_app,
                )
            self.assertTrue(rec["passed"])
            self.assertEqual(rec["tier"], "native-den-tauri-app")
            self.assertEqual(rec["owned_window_id"], 77777)
            self.assertEqual(rec["engine_pid"], 88888)
            self.assertEqual(rec["api_readback"]["health"], {"status": "ok"})
            self.assertTrue(rec["atspi_focus_changed"])
            self.assertNotIn("focused_key", rec["atspi_before"])
            self.assertNotIn("focused_key", rec["atspi_after"])
            self.assertNotIn("focused_name", rec["atspi_before"])
            self.assertNotIn("focused_name", rec["atspi_after"])
            self.assertTrue(rec["screenshot_changed"])
            self.assertEqual(rec["screenshot_dimensions"], [1281, 800])
            self.assertTrue((out_dir / "native-den-linux-tauri-receipt.json").is_file())

            # Missing binary fails closed with status=blocked.
            rec_missing = desktop_driver.run_desktop_driver(
                "linux-tauri-native",
                "",
                root / "tauri-missing",
                app_bin=root / "does-not-exist",
            )
            self.assertFalse(rec_missing["passed"])
            self.assertEqual(rec_missing["status"], "blocked")

    def test_find_x11_window_skips_unmapped_gtk_leader(self) -> None:
        def fake_which(name):
            return f"/usr/bin/{name}"

        def fake_run(cmd, **kwargs):
            if cmd[0] == "xdotool":
                return mock.Mock(returncode=0, stdout="2097153\n2097160\n", stderr="")
            if cmd[0] == "xwininfo":
                if cmd[2] == hex(2097153):
                    return mock.Mock(returncode=0, stdout="  Width: 1\n  Height: 1\n  Map State: IsUnMapped\n", stderr="")
                return mock.Mock(returncode=0, stdout="  Width: 1280\n  Height: 800\n  Map State: IsViewable\n", stderr="")
            raise AssertionError(f"unexpected cmd {cmd}")

        with (
            mock.patch.object(native_den_linux.shutil, "which", side_effect=fake_which),
            mock.patch.object(native_den_linux.subprocess, "run", side_effect=fake_run),
        ):
            wid = native_den_linux._find_x11_window_for_pid(1234, timeout_s=2.0)
        self.assertEqual(wid, 2097160)

    def test_missing_native_binaries_preserve_blocked_receipts_across_platforms(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            missing = (root / "nonexistent-painted-wolf-code").resolve()
            for platform in ("linux", "macos"):
                with self.subTest(platform=platform):
                    out = root / platform
                    rec = desktop_driver.run_desktop_driver(
                        f"{platform}-tauri-native", "", out, app_bin=missing,
                    )
                    saved = out / f"native-den-{platform}-tauri-receipt.json"
                    self.assertEqual(json.loads(saved.read_text(encoding="utf-8")), rec)
                    self.assertFalse(rec["passed"])
                    self.assertEqual(rec["status"], "blocked")
                    self.assertTrue(rec["blocked_reason"])
                    self.assertTrue(rec["provenance"])
                    self.assertEqual(rec["app_bin"], str(missing))
                    self.assertEqual(rec["tier"], "native-den-tauri-app")
                    self.assertEqual(rec["schema"], f"wea-native-den-{platform}-tauri-v1")


if __name__ == "__main__":
    unittest.main()
