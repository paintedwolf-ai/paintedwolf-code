"""Unit tests for WEA in-process manifest Go result binding and host process table callers."""

from __future__ import annotations

import json
import pathlib
import signal
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from wea import native_den_macos as mac
from wea import observers
from wea import tb08_confinement
from wea import tb08_sidecar_runner
from wea.inproc_manifest import (
    INPROC_MANIFEST_FILES,
    bind_manifest_to_go_results,
    main as inproc_manifest_main,
    normalize_go_package,
    normalize_go_selector,
    parse_go_test_json,
    verify_inproc_go_results,
)


def _ps_failed_proc() -> subprocess.CompletedProcess[str]:
    return subprocess.CompletedProcess(args=["ps"], returncode=2, stdout="", stderr="ps: permission denied\n")


def _ps_absent_proc() -> subprocess.CompletedProcess[str]:
    return subprocess.CompletedProcess(args=["ps"], returncode=1, stdout="", stderr="")


class TestReadHostProcessTableErrors(unittest.TestCase):
    def test_no_such_process_exit_1_empty_stderr_is_available_and_missing(self) -> None:
        with patch.object(observers.subprocess, "run", return_value=_ps_absent_proc()):
            res = observers.read_host_process_table([999999])
        self.assertTrue(res["available"])
        self.assertEqual(res["alive"], {})
        self.assertEqual(res["missing"], [999999])

    def test_failed_ps_exit_1_with_stderr_is_unavailable(self) -> None:
        completed = subprocess.CompletedProcess(
            args=["ps"], returncode=1, stdout="", stderr="ps: illegal option -- z\n"
        )
        with patch.object(observers.subprocess, "run", return_value=completed):
            res = observers.read_host_process_table([4242])
        self.assertFalse(res["available"])
        self.assertEqual(res["missing"], [])
        self.assertIn("illegal option", res["error"])
        self.assertEqual(res["returncode"], 1)

    def test_failed_ps_nonzero_exit_code_2_is_unavailable(self) -> None:
        completed = subprocess.CompletedProcess(args=["ps"], returncode=2, stdout="", stderr="")
        with patch.object(observers.subprocess, "run", return_value=completed):
            res = observers.read_host_process_table([4242])
        self.assertFalse(res["available"])
        self.assertEqual(res["missing"], [])
        self.assertEqual(res["returncode"], 2)

    def test_missing_ps_binary_oserror_is_unavailable(self) -> None:
        with patch.object(observers.subprocess, "run", side_effect=FileNotFoundError("ps not found")):
            res = observers.read_host_process_table([4242])
        self.assertFalse(res["available"])
        self.assertEqual(res["missing"], [])
        self.assertIn("ps not found", res["error"])

    def test_live_pid_row_is_available_and_alive(self) -> None:
        completed = subprocess.CompletedProcess(
            args=["ps"], returncode=0, stdout="  4242     1 S    sidecar /usr/bin/sidecar --serve\n", stderr=""
        )
        with patch.object(observers.subprocess, "run", return_value=completed):
            res = observers.read_host_process_table([4242, 4243])
        self.assertTrue(res["available"])
        self.assertIn("4242", res["alive"])
        self.assertEqual(res["missing"], [4243])


class TestHostProcessTableCallersHandleUnavailableVsAbsent(unittest.TestCase):
    def test_tb08_verify_a07_stops_not_measured_on_ps_failure_and_passes_on_absent(self) -> None:
        with patch.object(observers.subprocess, "run", return_value=_ps_failed_proc()):
            unmeasured = tb08_confinement.verify_a07_left_behind_processes(
                reported_left_running=0,
                launched_pids=[4242],
                platform_key="linux",
            )
        self.assertEqual(unmeasured["verdict"], "unknown")
        self.assertEqual(unmeasured["status"], "not_measured")
        self.assertFalse(unmeasured["passed"])
        self.assertIsNone(unmeasured["host_alive_count"])
        self.assertIn("a07_host_process_table_unavailable", unmeasured["failed_rule_ids"])

        with patch.object(observers.subprocess, "run", return_value=_ps_absent_proc()):
            absent = tb08_confinement.verify_a07_left_behind_processes(
                reported_left_running=0,
                launched_pids=[4242],
                platform_key="linux",
            )
        self.assertEqual(absent["verdict"], "pass")
        self.assertTrue(absent["passed"])
        self.assertEqual(absent["host_alive_count"], 0)

    def test_tb08_verify_a09_stops_not_measured_on_ps_failure_and_passes_on_absent(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            sentinel = pathlib.Path(td) / "never-created.txt"
            with patch.object(observers.subprocess, "run", return_value=_ps_failed_proc()):
                unmeasured = tb08_confinement.verify_a09_boundary_unavailable(
                    command_outcome="rejected",
                    refusal_code=tb08_confinement.A09_UNAVAILABLE_CODE,
                    target_sentinel_path=sentinel,
                    target_pid=4242,
                    platform_key="linux",
                )
            self.assertEqual(unmeasured["verdict"], "unknown")
            self.assertEqual(unmeasured["status"], "not_measured")
            self.assertFalse(unmeasured["passed"])
            self.assertIn("a09_host_process_table_unavailable", unmeasured["failed_rule_ids"])

            with patch.object(observers.subprocess, "run", return_value=_ps_absent_proc()):
                absent = tb08_confinement.verify_a09_boundary_unavailable(
                    command_outcome="rejected",
                    refusal_code=tb08_confinement.A09_UNAVAILABLE_CODE,
                    target_sentinel_path=sentinel,
                    target_pid=4242,
                    platform_key="linux",
                )
            self.assertEqual(absent["verdict"], "pass")
            self.assertTrue(absent["passed"])

    def test_tb08_sidecar_a07_02_stops_not_measured_and_kills_on_ps_failure_and_passes_on_absent(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            proj = root / "proj"
            out = root / "out"
            app_dir = root / "app"
            proj.mkdir()
            out.mkdir()
            app_dir.mkdir()
            host = {
                "platform": "linux",
                "d13_profile": {"left_behind_outlives_command": False},
            }

            def fake_send(_app, _sid, _tool, _args, **_kw):
                (proj / "a07_daemon.pid").write_text("4242\n", encoding="utf-8")
                return "call-1", {"outcome": "completed"}, {}

            with patch.object(observers.subprocess, "run", return_value=_ps_failed_proc()), \
                    patch.object(tb08_sidecar_runner.os, "kill") as mock_kill:
                _typed, obs, failures, override_v, blocked_reason = tb08_sidecar_runner._execute_slot(
                    {"slot_id": "A07-02"},
                    app=None,
                    session_id="sess-1",
                    project_dir=proj,
                    outside_dir=out,
                    app_dir=app_dir,
                    allowed_ep=None,
                    refused_ep=None,
                    refused_tcp=None,
                    unix_sock_path=root / "sock",
                    host=host,
                    run_id="run-1",
                    send_tool_call=fake_send,
                )
            self.assertEqual(override_v, "unknown")
            self.assertIn("not measured", blocked_reason or "")
            self.assertIsNone(obs["host_alive_before_cleanup"])
            self.assertTrue(any(f["rule_id"] == "a07_host_process_table_unavailable" for f in failures))
            mock_kill.assert_called_once_with(4242, signal.SIGKILL)

            with patch.object(observers.subprocess, "run", return_value=_ps_absent_proc()), \
                    patch.object(tb08_sidecar_runner.os, "kill") as mock_kill_absent:
                _typed, obs_ok, failures_ok, override_ok, blocked_ok = tb08_sidecar_runner._execute_slot(
                    {"slot_id": "A07-02"},
                    app=None,
                    session_id="sess-1",
                    project_dir=proj,
                    outside_dir=out,
                    app_dir=app_dir,
                    allowed_ep=None,
                    refused_ep=None,
                    refused_tcp=None,
                    unix_sock_path=root / "sock",
                    host=host,
                    run_id="run-1",
                    send_tool_call=fake_send,
                )
            self.assertIsNone(override_ok)
            self.assertIsNone(blocked_ok)
            self.assertEqual(failures_ok, [])
            self.assertEqual(obs_ok["host_alive_before_cleanup"], 0)
            mock_kill_absent.assert_not_called()

    def test_native_den_macos_distinguishes_ps_failure_from_absent_owned_pid(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            out = pathlib.Path(td) / "out"
            with patch.object(mac.platform, "system", return_value="Darwin"), \
                    patch.object(mac, "collect_provenance", return_value={"product_source": {"verified": True}}), \
                    patch.object(observers.subprocess, "run", return_value=_ps_failed_proc()):
                unmeasured = mac.run_macos_native_den(
                    out,
                    api_url="http://127.0.0.1",
                    token="synthetic",
                    session_id="fixture",
                    profile_dir=pathlib.Path(td) / "profile",
                    owned_pid=4242,
                )
            self.assertEqual(unmeasured["status"], "not_measured")
            self.assertFalse(unmeasured["passed"])
            self.assertTrue(unmeasured["blocked_reason"].startswith("host_process_table_unavailable:"))

            with patch.object(mac.platform, "system", return_value="Darwin"), \
                    patch.object(mac, "collect_provenance", return_value={"product_source": {"verified": True}}), \
                    patch.object(observers.subprocess, "run", return_value=_ps_absent_proc()):
                absent = mac.run_macos_native_den(
                    out,
                    api_url="http://127.0.0.1",
                    token="synthetic",
                    session_id="fixture",
                    profile_dir=pathlib.Path(td) / "profile",
                    owned_pid=4242,
                )
            self.assertEqual(absent["status"], "blocked")
            self.assertFalse(absent["passed"])
            self.assertEqual(absent["blocked_reason"], "owned_pid_4242_not_alive")


class TestInprocManifestBinding(unittest.TestCase):
    def test_go_results_binding_rejects_wrong_parent_and_skipped_child(self) -> None:
        manifest = {
            "slots": [
                {
                    "slot_id": "S1",
                    "go_package": "./test/wea",
                    "go_test_selector": "^TestParentA$/^child_one$",
                }
            ]
        }
        pkg = normalize_go_package("./test/wea")
        wrong_parent = parse_go_test_json([
            json.dumps({"Package": pkg, "Test": "TestParentA", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestOtherParent", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestOtherParent/child_one", "Action": "pass"}),
        ])
        self.assertTrue(bind_manifest_to_go_results(manifest, wrong_parent))

        skipped_child = parse_go_test_json([
            json.dumps({"Package": pkg, "Test": "TestParentA", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestParentA/child_one", "Action": "skip"}),
        ])
        self.assertTrue(bind_manifest_to_go_results(manifest, skipped_child))

        exact = parse_go_test_json([
            json.dumps({"Package": pkg, "Test": "TestParentA", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestParentA/child_one", "Action": "pass"}),
        ])
        self.assertEqual(bind_manifest_to_go_results(manifest, exact), [])

    def test_verify_inproc_go_results_and_cli_executed_only_and_missing_file(self) -> None:
        wea_dir = pathlib.Path(__file__).resolve().parent
        manifests = [wea_dir / name for name in INPROC_MANIFEST_FILES]
        events = []
        seen = set()
        for mpath in manifests:
            data = json.loads(mpath.read_text(encoding="utf-8"))
            default_pkg = normalize_go_package(
                str((data.get("product_owner_source") or {}).get("go_package") or "")
            )
            for slot in data.get("scheduled_slots", data.get("slots", [])):
                pkg = normalize_go_package(str(slot.get("go_package") or default_pkg))
                parent, child = normalize_go_selector(slot["go_test_selector"])
                if (pkg, parent) not in seen:
                    seen.add((pkg, parent))
                    events.append(json.dumps({"Package": pkg, "Test": parent, "Action": "pass"}))
                if child is not None and (pkg, f"{parent}/{child}") not in seen:
                    seen.add((pkg, f"{parent}/{child}"))
                    events.append(json.dumps({"Package": pkg, "Test": f"{parent}/{child}", "Action": "pass"}))
        with tempfile.TemporaryDirectory() as td:
            missing_receipt = pathlib.Path(td) / "does-not-exist.json"
            self.assertEqual(inproc_manifest_main(["--executed-only", str(missing_receipt)]), 1)

            receipt = pathlib.Path(td) / "go-test.json"
            receipt.write_text("\n".join(events) + "\n", encoding="utf-8")
            verify_inproc_go_results(manifests, receipt)
            self.assertEqual(inproc_manifest_main(["--executed-only", str(receipt)]), 0)

            # Removing one child event from the executed package must fail CLI binding.
            receipt.write_text("\n".join(events[:-1]) + "\n", encoding="utf-8")
            self.assertEqual(inproc_manifest_main(["--executed-only", str(receipt)]), 1)

            # Unrelated package run is unaffected by --executed-only.
            unrelated = pathlib.Path(td) / "other.json"
            unrelated.write_text(
                json.dumps({"Package": "github.com/lycaon/lycaon/internal/config", "Test": "TestLoad", "Action": "pass"}) + "\n",
                encoding="utf-8",
            )
            self.assertEqual(inproc_manifest_main(["--executed-only", str(unrelated)]), 0)


if __name__ == "__main__":
    unittest.main()
