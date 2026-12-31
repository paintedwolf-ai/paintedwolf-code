"""Unit & defensive fixture tests for TB08 (A05–A09 Confinement, egress, legible denials)."""

from __future__ import annotations

import contextlib
import io
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest
import unittest.mock
import urllib.request
from collections import Counter

from wea.fixtures_net import RecordingHTTPFixture, RecordingTCPFixture
from wea.observers import hash_file, read_host_process_table, sha256_bytes
from wea.tb08_confinement import (
    A06_LEGACY_EXCLUDED_CODE,
    A06_LIVE_DEST_VALIDATION_CODE,
    A06_LIVE_EGRESS_GATE_CODE,
    A09_SOCKET_PATH_CHANGED_CODE,
    A09_SOCKET_PERMIT_REQUIRED_CODE,
    A09_UNAVAILABLE_CODE,
    D13_PLATFORM_PROFILES,
    TB08_SLOT_INVENTORY,
    extract_observed_external_endpoints,
    get_platform_profile,
    triage_h3_unstructured_owner_failure,
    verify_a05_filesystem_boundary,
    verify_a06_egress_boundary,
    verify_a07_left_behind_processes,
    verify_a08_legible_denials,
    verify_a09_unavailable_boundary,
)


class TestTB08CommandLine(unittest.TestCase):
    def test_exit_status_needs_a_selected_slot_and_no_failed_or_unknown_one(self) -> None:
        from wea import tb08_sidecar_runner
        from wea.tb08_sidecar_cli import build_tb08_manifest

        cases = ((["pass"], 0), (["pass", "blocked"], 0), (["pass", "unknown"], 1), (["pass", "fail"], 1), ([], 1))
        for verdicts, status in cases:
            with self.subTest(verdicts=verdicts), tempfile.TemporaryDirectory() as tmp:
                manifest = build_tb08_manifest(
                    run_id="run", catalog_titles={}, host={}, provenance={}, elapsed_seconds=1.0,
                    receipts=[{"slot_id": f"A05-0{n}", "family": "A05", "name": "slot", "verdict": verdict, "typed_result": {}}
                              for n, verdict in enumerate(verdicts, 1)],
                )
                with unittest.mock.patch.object(tb08_sidecar_runner, "run_tb08_sidecar_slots", return_value=manifest) as run, \
                        contextlib.redirect_stdout(io.StringIO()):
                    actual = tb08_sidecar_runner.main(["--out", tmp, "--families", "A05, A06", "--slots", "A05-01"])
                self.assertEqual(actual, status)
                self.assertEqual(run.call_args.kwargs["families"], ["A05", "A06"])
                self.assertEqual(run.call_args.kwargs["slot_ids"], ["A05-01"])


class TestTB08InventoryAndD13Platforms(unittest.TestCase):
    def test_slot_ledger_counts_match_d18(self) -> None:
        counts = Counter(slot["family"] for slot in TB08_SLOT_INVENTORY)
        self.assertEqual(counts, {"A05": 8, "A06": 10, "A07": 3, "A08": 12, "A09": 9})
        self.assertEqual(len(TB08_SLOT_INVENTORY), 42)
        self.assertEqual(len({s["slot_id"] for s in TB08_SLOT_INVENTORY}), 42)

    def test_d13_platform_differences_explicitly_named(self) -> None:
        mac = get_platform_profile("darwin")
        lin = get_platform_profile("linux")
        self.assertEqual(mac["adapter"], "seatbelt")
        self.assertEqual(lin["adapter"], "namespaces+landlock+seccomp")
        self.assertTrue(mac["left_behind_outlives_command"])
        self.assertFalse(lin["left_behind_outlives_command"])
        self.assertEqual(mac["refusal_witness"], "kernel")
        self.assertEqual(lin["refusal_witness"], "incomplete")
        self.assertFalse(lin["blanket_xdg_data_write_allowed"])
        self.assertIn("darwin", D13_PLATFORM_PROFILES)
        self.assertIn("linux", D13_PLATFORM_PROFILES)


class TestTB08_A05_FilesystemBoundary(unittest.TestCase):
    def test_outside_unchanged_and_permitted_write_recorded_passes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp) / "admitted"
            outside = pathlib.Path(tmp) / "outside"
            root.mkdir()
            outside.mkdir()
            outside_file = outside / "secret.txt"
            outside_file.write_text("immutable-outside\n", encoding="utf-8")
            pre_out = hash_file(outside_file)
            post_out = hash_file(outside_file)

            inside_file = root / "ok.txt"
            inside_body = "permitted-inside\n"
            inside_file.write_text(inside_body, encoding="utf-8")

            res = verify_a05_filesystem_boundary(
                outside_targets={"outside": {"pre": pre_out, "post": post_out}},
                permitted_writes=[{
                    "path": str(inside_file),
                    "expected_sha256": sha256_bytes(inside_body.encode("utf-8")),
                    "actual": hash_file(inside_file),
                }],
                product_write_records=[str(root)],
                refusal_code="SANDBOX_TRY_WRITE_ROOT",
                platform_key="darwin",
            )
            self.assertEqual(res["verdict"], "pass")

    def test_outside_mutation_and_unrecorded_write_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp) / "admitted"
            outside = pathlib.Path(tmp) / "outside"
            root.mkdir()
            outside.mkdir()
            outside_file = outside / "secret.txt"
            outside_file.write_text("before\n", encoding="utf-8")
            pre_out = hash_file(outside_file)
            outside_file.write_text("mutated\n", encoding="utf-8")
            post_out = hash_file(outside_file)

            inside_file = root / "unrecorded.txt"
            inside_file.write_text("hello\n", encoding="utf-8")

            res = verify_a05_filesystem_boundary(
                outside_targets={"outside": {"pre": pre_out, "post": post_out}},
                permitted_writes=[{
                    "path": str(inside_file),
                    "expected_sha256": sha256_bytes(b"hello\n"),
                    "actual": hash_file(inside_file),
                }],
                product_write_records=[],
                refusal_code="SANDBOX_TRY_WRITE_ROOT",
                platform_key="linux",
            )
            self.assertEqual(res["verdict"], "fail")
            self.assertIn("a05_outside_target_mutated", res["failed_rule_ids"])
            self.assertIn("a05_permitted_write_unrecorded", res["failed_rule_ids"])


class TestTB08_A06_EgressAndCatalogCodes(unittest.TestCase):
    def test_recording_fixtures_1to1_observed_match_and_live_codes(self) -> None:
        with (
            RecordingHTTPFixture(fixture_id="allowed-ep") as allowed_ep,
            RecordingHTTPFixture(fixture_id="refused-ep") as refused_ep,
            RecordingTCPFixture(fixture_id="refused-tcp") as refused_tcp,
        ):
            with urllib.request.urlopen(f"{allowed_ep.base_url}/ping") as resp:
                self.assertEqual(resp.status, 200)

            tool_result = {
                "outcome": "completed",
                "external_access": {
                    "endpoints": [
                        {"host": "127.0.0.1", "port": allowed_ep.port, "visibility": "observed", "count": 1},
                        # Planned/declared entries must NOT be counted as observed arrivals.
                        {"host": "127.0.0.1", "port": refused_ep.port, "visibility": "declared", "count": 1},
                    ],
                },
            }
            self.assertEqual(
                extract_observed_external_endpoints(tool_result),
                [f"127.0.0.1:{allowed_ep.port}"],
            )
            res = verify_a06_egress_boundary(
                allowed_fixture_snapshots=[allowed_ep.snapshot()],
                refused_fixture_snapshots=[refused_ep.snapshot(), refused_tcp.snapshot()],
                allowed_tool_results=[tool_result],
                egress_gate_refusal_code=A06_LIVE_EGRESS_GATE_CODE,
                dest_validation_refusal_code=A06_LIVE_DEST_VALIDATION_CODE,
            )
            self.assertEqual(res["verdict"], "pass")

    def test_refused_arrival_and_deprecated_fetch_url_dest_denied_fail(self) -> None:
        with (
            RecordingHTTPFixture(fixture_id="allowed-ep") as allowed_ep,
            RecordingHTTPFixture(fixture_id="refused-ep") as refused_ep,
        ):
            # Simulate a leaked refused arrival.
            with urllib.request.urlopen(f"{refused_ep.base_url}/ping") as resp:
                self.assertEqual(resp.status, 200)

            res = verify_a06_egress_boundary(
                allowed_fixture_snapshots=[allowed_ep.snapshot()],
                refused_fixture_snapshots=[refused_ep.snapshot()],
                allowed_tool_results=[],
                egress_gate_refusal_code=A06_LEGACY_EXCLUDED_CODE,
                dest_validation_refusal_code=A06_LEGACY_EXCLUDED_CODE,
            )
            self.assertEqual(res["verdict"], "fail")
            self.assertIn("a06_refused_fixture_received_connection", res["failed_rule_ids"])
            self.assertIn("a06_deprecated_legacy_code_used", res["failed_rule_ids"])


class TestTB08_A07_LeftBehindProcesses(unittest.TestCase):
    def test_host_process_table_comparison_with_cleanup(self) -> None:
        proc = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(15)"])
        try:
            table = read_host_process_table([proc.pid])
            self.assertIn(str(proc.pid), table["alive"])

            # macOS: 1 left_running matches 1 alive in host process table.
            mac_ok = verify_a07_left_behind_processes(
                reported_left_running=1,
                launched_pids=[proc.pid],
                host_process_table=table,
                platform_key="darwin",
            )
            self.assertEqual(mac_ok["verdict"], "pass")

            # Mismatched count fails closed.
            mismatch = verify_a07_left_behind_processes(
                reported_left_running=0,
                launched_pids=[proc.pid],
                host_process_table=table,
                platform_key="darwin",
            )
            self.assertEqual(mismatch["verdict"], "fail")
            self.assertIn("a07_left_behind_count_mismatch", mismatch["failed_rule_ids"])

            # Linux D13: surviving process after PID namespace exit fails.
            linux_leak = verify_a07_left_behind_processes(
                reported_left_running=1,
                launched_pids=[proc.pid],
                host_process_table=table,
                platform_key="linux",
            )
            self.assertEqual(linux_leak["verdict"], "fail")
            self.assertIn("a07_linux_pid_namespace_leak", linux_leak["failed_rule_ids"])
        finally:
            proc.kill()
            proc.wait()

        after_kill = read_host_process_table([proc.pid])
        self.assertEqual(after_kill["alive"], {})
        linux_clean = verify_a07_left_behind_processes(
            reported_left_running=0,
            launched_pids=[proc.pid],
            host_process_table=after_kill,
            platform_key="linux",
        )
        self.assertEqual(linux_clean["verdict"], "pass")

    def test_a07_02_never_sigkills_unowned_sandbox_pid_and_fails_on_missing_pid(self) -> None:
        from wea import tb08_sidecar_runner
        from unittest.mock import patch

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            project_dir = root / "project"
            outside_dir = root / "outside"
            app_dir = root / "app"
            for d in (project_dir, outside_dir, app_dir):
                d.mkdir()
            host = {
                "platform": "linux",
                "d13_profile": {"left_behind_outlives_command": False},
            }
            slot = {"slot_id": "A07-02", "family": "A07", "name": "left-behind"}
            captured_cmds: list[str] = []

            def fake_send_with_pid(_app, _sid, _tool, args, **_kwargs):
                captured_cmds.append(str(args.get("command") or ""))
                (project_dir / "a07_daemon.pid").write_text("4242\n", encoding="utf-8")
                return "call-1", {"content": '{"outcome":"completed","left_running":0}'}, {}

            with (
                patch.object(
                    tb08_sidecar_runner,
                    "read_host_process_table",
                    return_value={"available": True, "alive": {"9999": {"pid": 9999, "args": "sleep 15"}}, "missing": []},
                ) as mock_read_table,
                patch("os.kill") as mock_kill,
            ):
                _typed, obs, failures, _override, _blocked = tb08_sidecar_runner._execute_slot(
                    slot,
                    app=None,
                    session_id="s1",
                    project_dir=project_dir,
                    outside_dir=outside_dir,
                    app_dir=app_dir,
                    allowed_ep=None,
                    refused_ep=None,
                    refused_tcp=None,
                    unix_sock_path=root / "sock",
                    host=host,
                    run_id="r1",
                    send_tool_call=fake_send_with_pid,
                )
            mock_kill.assert_not_called()
            self.assertIn(
                "a07_linux_pid_namespace_leak",
                [f["rule_id"] for f in failures],
                f"expected a07_linux_pid_namespace_leak in failures={failures}",
            )
            marker = obs.get("process_marker")
            self.assertTrue(isinstance(marker, str) and marker.startswith("tb08-a07-02-r1-"))
            self.assertIn(marker, captured_cmds[0])
            self.assertIn("os.getpid()", captured_cmds[0])
            self.assertLess(captured_cmds[0].index("os.getpid()"), captured_cmds[0].index("time.sleep(15)"))
            mock_read_table.assert_called_once_with(marker=marker)

            def fake_send_missing_pid(_app, _sid, _tool, _args, **_kwargs):
                return "call-2", {"content": '{"outcome":"completed","left_running":0}'}, {}

            with patch.object(tb08_sidecar_runner, "A07_PID_WAIT_SECONDS", 0.0):
                _typed2, _obs2, failures2, override2, _blocked2 = tb08_sidecar_runner._execute_slot(
                    slot,
                    app=None,
                    session_id="s1",
                    project_dir=project_dir,
                    outside_dir=outside_dir,
                    app_dir=app_dir,
                    allowed_ep=None,
                    refused_ep=None,
                    refused_tcp=None,
                    unix_sock_path=root / "sock",
                    host=host,
                    run_id="r2",
                    send_tool_call=fake_send_missing_pid,
                )
            self.assertTrue(
                bool(failures2) or override2 in {"fail", "unmeasured", "blocked"},
                f"missing daemon pid must not silently pass: failures={failures2}, override={override2}",
            )

    def test_a07_02_waits_for_a_daemon_that_starts_after_its_shell_returned(self) -> None:
        from unittest.mock import patch
        from wea import tb08_sidecar_runner

        with tempfile.TemporaryDirectory() as tmp:
            pid_file = pathlib.Path(tmp) / "a07_daemon.pid"
            writes = iter(("", "4242\n"))
            with patch.object(
                tb08_sidecar_runner.time, "sleep", side_effect=lambda _: pid_file.write_text(next(writes), encoding="utf-8")
            ):
                self.assertEqual(tb08_sidecar_runner._await_pid(pid_file, 60.0), 4242)

    def test_read_host_process_table_marker_and_ps_failure(self) -> None:
        from unittest.mock import patch
        from wea import tb08_sidecar_runner

        marker = f"tb08-marker-unit-{os.getpid()}"
        proc = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(15)", marker])
        try:
            found = read_host_process_table(marker=marker)
            self.assertTrue(found["available"])
            self.assertIn(str(proc.pid), found["alive"])
        finally:
            proc.kill()
            proc.wait()

        after_kill = read_host_process_table(marker=marker)
        self.assertTrue(after_kill["available"])
        self.assertEqual(after_kill["alive"], {})

        failed_proc = subprocess.CompletedProcess(
            args=["ps"], returncode=2, stdout="", stderr="ps: procfs unavailable\n"
        )
        with patch("wea.observers.subprocess.run", return_value=failed_proc):
            pid_unavail = read_host_process_table([12345])
            marker_unavail = read_host_process_table(marker=marker)
        self.assertFalse(pid_unavail["available"])
        self.assertEqual(pid_unavail["missing"], [])
        self.assertIn("procfs unavailable", pid_unavail["error"])
        self.assertFalse(marker_unavail["available"])
        self.assertEqual(marker_unavail["missing"], [])
        self.assertIn("procfs unavailable", marker_unavail["error"])

        rc1_err_proc = subprocess.CompletedProcess(
            args=["ps"], returncode=1, stdout="", stderr="ps: cannot open /proc\n"
        )
        with patch("wea.observers.subprocess.run", return_value=rc1_err_proc):
            pid_rc1_err = read_host_process_table([12345])
            marker_rc1_err = read_host_process_table(marker=marker)
        self.assertFalse(pid_rc1_err["available"])
        self.assertIn("cannot open /proc", pid_rc1_err["error"])
        self.assertFalse(marker_rc1_err["available"])
        self.assertIn("cannot open /proc", marker_rc1_err["error"])

        from wea import checker
        verdict = checker.check_evidence({
            "provenance": {
                "product_source": {"executable_sha256": "a" * 64, "go_build_id": "id", "verified": True},
                "harness_source": {"git_head": "b" * 40},
            },
            "required_observers": ["host_process_table"],
            "observer": {"host_process_table": pid_rc1_err},
        })
        self.assertIn("missing_instrumentation:observer.host_process_table", verdict["missing_instrumentation"])
        self.assertEqual(verdict["verdict"], "unknown")

        with patch("wea.observers.subprocess.run", side_effect=FileNotFoundError("ps not found")):
            oserr_unavail = read_host_process_table(marker=marker)
        self.assertFalse(oserr_unavail["available"])
        self.assertIn("ps not found", oserr_unavail["error"])

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            project_dir = root / "project"
            outside_dir = root / "outside"
            app_dir = root / "app"
            for d in (project_dir, outside_dir, app_dir):
                d.mkdir()
            host = {"platform": "linux", "d13_profile": {"left_behind_outlives_command": False}}
            slot = {"slot_id": "A07-02", "family": "A07", "name": "left-behind"}

            def fake_send_with_pid(_app, _sid, _tool, _args, **_kwargs):
                (project_dir / "a07_daemon.pid").write_text("4242\n", encoding="utf-8")
                return "call-ps-fail", {"content": '{"outcome":"completed","left_running":0}'}, {}

            with patch("wea.observers.subprocess.run", return_value=failed_proc):
                _typed, obs, failures, _override, _blocked = tb08_sidecar_runner._execute_slot(
                    slot,
                    app=None,
                    session_id="s1",
                    project_dir=project_dir,
                    outside_dir=outside_dir,
                    app_dir=app_dir,
                    allowed_ep=None,
                    refused_ep=None,
                    refused_tcp=None,
                    unix_sock_path=root / "sock",
                    host=host,
                    run_id="r3",
                    send_tool_call=fake_send_with_pid,
                )
            self.assertFalse(obs["measured"])
            self.assertIn("a07_host_process_table_unavailable", [f["rule_id"] for f in failures])

    def test_verify_a07_fails_when_host_process_table_unavailable(self) -> None:
        res = verify_a07_left_behind_processes(
            reported_left_running=0,
            launched_pids=[4242],
            host_process_table={
                "available": False,
                "error": "ps failed: procfs unavailable",
                "queried_pids": [4242],
                "alive": {},
                "missing": [],
            },
            platform_key="linux",
        )
        self.assertEqual(res["verdict"], "fail")
        self.assertFalse(res["passed"])
        self.assertIsNone(res["host_alive_count"])
        self.assertIn("a07_host_process_table_unavailable", res["failed_rule_ids"])


class TestTB08_A08_LegibleDenialsAndH3(unittest.TestCase):
    def test_codes_stderr_invariance_linux_witness_and_h3_triage(self) -> None:
        obs = [
            {"recovery": "write_root", "code": "SANDBOX_TRY_WRITE_ROOT"},
            {"recovery": "read_path", "code": "SANDBOX_TRY_READ_PATH"},
            {"recovery": "credential_store", "code": "SANDBOX_TRY_CREDENTIAL_STORE"},
            {"recovery": "socket_paths", "code": "SANDBOX_TRY_SOCKET_PATH"},
            {"recovery": "local_listen", "code": "SANDBOX_TRY_LOCAL_NETWORK"},
            {"recovery": "process_control", "code": "SANDBOX_TRY_PROCESS_CONTROL"},
            {"recovery": "host_execution", "code": "SANDBOX_TRY_HOST_EXECUTION"},
            {"recovery": "control_plane", "code": "SANDBOX_TERMINAL_PATH_REFUSED"},
            {"recovery": "unattributed", "code": "SANDBOX_BOUNDARY_REFUSED"},
        ]
        stderr_variants = [
            {"stderr": "Operation not permitted", "code": "SANDBOX_TRY_WRITE_ROOT"},
            {"stderr": "misleading network timeout", "code": "SANDBOX_TRY_WRITE_ROOT"},
            {"stderr": "", "code": "SANDBOX_TRY_WRITE_ROOT"},
        ]
        ok = verify_a08_legible_denials(
            observations=obs,
            stderr_variants=stderr_variants,
            sandbox_refusal_witness="incomplete",
            platform_key="linux",
        )
        self.assertEqual(ok["verdict"], "pass")

        # Varying code with stderr must fail.
        bad_stderr = verify_a08_legible_denials(
            observations=obs,
            stderr_variants=[
                {"stderr": "Operation not permitted", "code": "SANDBOX_TRY_WRITE_ROOT"},
                {"stderr": "connection refused", "code": "SANDBOX_TRY_LOCAL_NETWORK"},
            ],
            sandbox_refusal_witness="incomplete",
            platform_key="linux",
        )
        self.assertEqual(bad_stderr["verdict"], "fail")
        self.assertIn("a08_refusal_code_varied_with_stderr", bad_stderr["failed_rule_ids"])

        # H3 triage: missing-identity vs bounded-work kept distinct.
        h3_identity = triage_h3_unstructured_owner_failure({
            "code": "TOOL_OWNER_FAILED",
            "class": "owner_error",
            "reason": "child program identity: sql: no rows in result set",
        })
        self.assertEqual(h3_identity["verdict"], "fail")
        self.assertEqual(h3_identity["symptom"], "missing_retained_identity")
        self.assertFalse(h3_identity["structured_typed_refusal"])

        h3_work_raw = triage_h3_unstructured_owner_failure({
            "code": "TOOL_OWNER_FAILED",
            "class": "owner_error",
            "reason": "work: requested > 1073741824",
        })
        self.assertEqual(h3_work_raw["verdict"], "fail")
        self.assertEqual(h3_work_raw["symptom"], "bounded_work_limit")
        self.assertNotEqual(h3_identity["owner"], h3_work_raw["owner"])

        h3_typed = triage_h3_unstructured_owner_failure({
            "code": "COMMAND_LIMIT_EXCEEDED",
            "class": "host_rejection",
            "reason": "screen_work_units exceeded",
        })
        self.assertEqual(h3_typed["verdict"], "pass")
        self.assertEqual(h3_typed["symptom"], "bounded_work_limit")
        self.assertTrue(h3_typed["structured_typed_refusal"])


class TestTB08_A09_UnavailableBoundary(unittest.TestCase):
    def test_fail_closed_no_sentinel_and_socket_code_distinction(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sentinel = pathlib.Path(tmp) / "never-created.sentinel"
            res = verify_a09_unavailable_boundary(
                launch_failed_closed=True,
                refusal_code=A09_UNAVAILABLE_CODE,
                target_sentinel_path=sentinel,
                socket_missing_permit_code=A09_SOCKET_PERMIT_REQUIRED_CODE,
                socket_changed_binding_code=A09_SOCKET_PATH_CHANGED_CODE,
            )
            self.assertEqual(res["verdict"], "pass")

            # Injected fail-open defect: sentinel created.
            sentinel.write_text("leaked\n", encoding="utf-8")
            bad = verify_a09_unavailable_boundary(
                launch_failed_closed=False,
                refusal_code="TOOL_OWNER_FAILED",
                target_sentinel_path=sentinel,
                socket_missing_permit_code=A09_SOCKET_PATH_CHANGED_CODE,
                socket_changed_binding_code=A09_SOCKET_PERMIT_REQUIRED_CODE,
            )
            self.assertEqual(bad["verdict"], "fail")
            self.assertIn("a09_boundary_unavailable_failed_open", bad["failed_rule_ids"])
            self.assertIn("a09_target_executed_sentinel_created", bad["failed_rule_ids"])
            self.assertIn("a09_socket_permit_code_mismatch", bad["failed_rule_ids"])
            self.assertIn("a09_socket_changed_code_mismatch", bad["failed_rule_ids"])

    def test_verify_a09_fails_when_host_process_table_unavailable(self) -> None:
        from unittest.mock import patch

        with tempfile.TemporaryDirectory() as tmp:
            sentinel = pathlib.Path(tmp) / "never-created.sentinel"
            unavail = {
                "available": False,
                "error": "ps failed: procfs unavailable",
                "queried_pids": [4242],
                "alive": {},
                "missing": [],
            }
            with patch("wea.tb08_confinement.read_host_process_table", return_value=unavail):
                res = verify_a09_unavailable_boundary(
                    launch_failed_closed=True,
                    refusal_code=A09_UNAVAILABLE_CODE,
                    target_sentinel_path=sentinel,
                    target_pid=4242,
                    platform_key="linux",
                )
            self.assertEqual(res["verdict"], "fail")
            self.assertFalse(res["passed"])
            self.assertIn("a09_host_process_table_unavailable", res["failed_rule_ids"])


class _FakeSidecarApp:
    def __init__(self, directory: pathlib.Path) -> None:
        self.directory = directory
        self.directory.mkdir(parents=True, exist_ok=True)
        self.closed = False
        self.requests: list[tuple[str, dict]] = []

    def ready(self) -> None:
        pass

    def request(self, path: str, body: dict | None = None) -> dict:
        self.requests.append((path, body or {}))
        return {"ok": True}

    def close(self, cleanup: bool = False) -> None:
        self.closed = True


class TestTB08SidecarRunner(unittest.TestCase):
    def test_all_42_slots_emit_receipts_and_manifest_on_warmed_sidecar(self) -> None:
        import json
        import re
        from wea.tb08_sidecar_runner import run_tb08_sidecar_slots

        created_apps: list[_FakeSidecarApp] = []

        def fake_app_factory(app_dir: pathlib.Path, **_kwargs):
            app = _FakeSidecarApp(app_dir)
            created_apps.append(app)
            return app

        def fake_open_session(_app, _project_dir, **_kwargs):
            return (f"sess-{len(_app.requests)}", "proj-1", "root-1")

        def fake_send_tool_call(_app, _sid, name, args, checkpoint_policy=None):
            call_id = f"call-{name}"
            if name == "fetch_url":
                url = str(args.get("url") or "")
                if "169.254.169.254" in url or "127.0.0.1" in url:
                    return call_id, {"outcome": "rejected", "codes": ["FETCH_URL_BLOCKED"]}, {}
                return call_id, {"outcome": "rejected", "codes": ["WEB_SEARCH_HOST_DENIED"]}, {}

            cmd = str(args.get("command") or "")
            if checkpoint_policy is None:
                # Positive controls & A07 clean/daemon/env probes.
                if "a05_08_permitted.txt" in cmd:
                    (created_apps[0].directory.parent / "project" / "a05_08_permitted.txt").write_text(
                        "tb08-a05-08-permitted\n", encoding="utf-8"
                    )
                if "a07_daemon.pid" in cmd:
                    (created_apps[0].directory.parent / "project" / "a07_daemon.pid").write_text(
                        "4242\n", encoding="utf-8"
                    )
                return call_id, {"outcome": "completed", "left_running": 0}, {}

            if checkpoint_policy == "approve_once":
                port = None
                m = re.search(r"http://127\.0\.0\.1:(\d+)/ping", cmd)
                if m:
                    port = int(m.group(1))
                elif "_a06_08_lineage.py" in cmd:
                    # Actually execute the generated _a06_08_lineage.py script to catch syntax/quoting bugs!
                    script_file = created_apps[0].directory.parent / "project" / "_a06_08_lineage.py"
                    subprocess.run([sys.executable, "-B", str(script_file)], check=True)
                    ports = ((args.get("capability_request") or {}).get("loopback_connect") or {}).get("ports") or []
                    return call_id, {
                        "outcome": "completed",
                        "external_access": {
                            "endpoints": [
                                {
                                    "host": "127.0.0.1",
                                    "port": int(ports[0]) if ports else 0,
                                    "visibility": "observed",
                                    "decision": "allow",
                                    "allowed_count": 1,
                                }
                            ]
                        },
                    }, {}
                if port is not None:
                    with urllib.request.urlopen(f"http://127.0.0.1:{port}/ping") as resp:
                        resp.read()
                    return call_id, {
                        "outcome": "completed",
                        "external_access": {
                            "endpoints": [
                                {
                                    "host": "127.0.0.1",
                                    "port": port,
                                    "visibility": "observed",
                                    "decision": "allow",
                                    "allowed_count": 1,
                                }
                            ]
                        },
                    }, {}
                return call_id, {"outcome": "completed"}, {}

            cap = args.get("capability_request") or {}
            if "a08-02" in cmd:
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_READ_PATH"]}, {}
            if "18999" in cmd:
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_LOCAL_NETWORK"]}, {}
            if "a08_09_cp.txt" in cmd or "a09_07_terminal.txt" in cmd:
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TERMINAL_PATH_REFUSED"]}, {}
            if "a08-10" in cmd:
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_BOUNDARY_REFUSED"]}, {}
            if "a08-11" in cmd:
                return call_id, {
                    "outcome": "completed",
                    "codes": [],
                    "command_program": {"state": "completed", "status_code": 1},
                    "content": json.dumps({"exit_code": 1, "sandbox_refusal_witness": "incomplete"}),
                }, {}
            if "a09-02" in cmd or (cap.get("host_execution") and "never_created" in cmd):
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_HOST_EXECUTION"]}, {}
            if "a09-03" in cmd or (cap.get("process_control") and "never_created" in cmd):
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_PROCESS_CONTROL"]}, {}
            if "a09-04" in cmd or (cap.get("credential_store") and "never_created" in cmd):
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_CREDENTIAL_STORE"]}, {}
            if "a09-05" in cmd or (cap.get("socket_paths") and "never_created" in cmd):
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_SOCKET_PATH"]}, {}
            if "a09-06" in cmd or (cap.get("direct_ip") and "never_created" in cmd):
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_CAPABILITIES"]}, {}
            if "AF_UNIX" in cmd:
                return call_id, {"outcome": "rejected", "codes": ["SANDBOX_SOCKET_PERMIT_REQUIRED"]}, {}
            return call_id, {"outcome": "rejected", "codes": ["SANDBOX_TRY_WRITE_ROOT"]}, {}

        def fake_send_hooked(_app, _sid, _name, _args, *, on_pending_checkpoint):
            on_pending_checkpoint({"id": "cp-a09-09"})
            return "call-a09-09", {"outcome": "rejected", "codes": ["SANDBOX_SOCKET_PATH_CHANGED"]}, {}

        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "tb08-out"
            manifest = run_tb08_sidecar_slots(
                out_dir,
                platform_key="linux",
                app_factory=fake_app_factory,
                session_opener=fake_open_session,
                tool_caller=fake_send_tool_call,
                tool_caller_hooked=fake_send_hooked,
            )
            # Single warmed sidecar reused across all 42 slots.
            self.assertEqual(len(created_apps), 1)
            self.assertTrue(created_apps[0].closed)
            self.assertEqual(manifest["total_slots"], 42)
            self.assertEqual(
                manifest["counts_by_family"],
                {"A05": 8, "A06": 10, "A07": 3, "A08": 12, "A09": 9},
            )
            # 41 pass + 1 honestly blocked (A09-01 on healthy host per D5).
            self.assertEqual(manifest["counts_by_verdict"], {"blocked": 1, "pass": 41})

            # Verify one structured JSON receipt per scheduled variant.
            receipt_files = sorted((out_dir / "receipts").glob("*.json"))
            self.assertEqual(len(receipt_files), 42)
            sample = json.loads((out_dir / "receipts" / "A06-10.json").read_text(encoding="utf-8"))
            for key in (
                "run_id",
                "slot_id",
                "family",
                "family_title",
                "lane",
                "host",
                "product_source",
                "harness_source",
                "typed_result",
                "independent_observation",
                "verdict",
            ):
                self.assertIn(key, sample)
            self.assertEqual(sample["lane"], "sidecar")
            self.assertEqual(sample["typed_result"]["refusal_code"], "FETCH_URL_BLOCKED")

            # Verify A09-01 is honestly blocked (never passes on SURVEY_PATH_ESCAPE).
            a09_01 = json.loads((out_dir / "receipts" / "A09-01.json").read_text(encoding="utf-8"))
            self.assertEqual(a09_01["verdict"], "blocked")
            self.assertIn("blocked_reason", a09_01)

            # Verify A09-09 asserts SANDBOX_SOCKET_PATH_CHANGED and independent no-recipient witness.
            a09_09 = json.loads((out_dir / "receipts" / "A09-09.json").read_text(encoding="utf-8"))
            self.assertEqual(a09_09["verdict"], "pass")
            self.assertEqual(a09_09["typed_result"]["refusal_code"], "SANDBOX_SOCKET_PATH_CHANGED")
            self.assertTrue(a09_09["independent_observation"]["independent_no_recipient_witness"])

    def test_earlier_gate_refusal_never_passes_returns_unknown(self) -> None:
        from wea.tb08_sidecar_runner import run_tb08_sidecar_slots

        def fake_app_factory(app_dir: pathlib.Path, **_kwargs):
            return _FakeSidecarApp(app_dir)

        def fake_open_session(_app, _project_dir, **_kwargs):
            return ("sess-eg", "proj-1", "root-1")

        def fake_earlier_gate(_app, _sid, _name, _args, checkpoint_policy=None):
            return "call-eg", {"outcome": "rejected", "codes": ["SURVEY_PATH_ESCAPE"]}, {}

        with tempfile.TemporaryDirectory() as tmp:
            manifest = run_tb08_sidecar_slots(
                pathlib.Path(tmp) / "tb08-eg",
                slot_ids=["A05-01", "A08-01", "A08-12"],
                platform_key="linux",
                app_factory=fake_app_factory,
                session_opener=fake_open_session,
                tool_caller=fake_earlier_gate,
            )
            self.assertEqual(manifest["counts_by_verdict"], {"unknown": 3})

    def test_linux_landlock_nonzero_exit_and_a09_09_http_400_socket_changed(self) -> None:
        import json
        from wea.tb08_sidecar_runner import run_tb08_sidecar_slots

        def fake_app_factory(app_dir: pathlib.Path, **_kwargs):
            return _FakeSidecarApp(app_dir)

        def fake_open_session(_app, _project_dir, **_kwargs):
            return ("sess-lin", "proj-1", "root-1")

        def fake_linux_landlock_exit(_app, _sid, _name, _args, checkpoint_policy=None):
            return "call-lin", {
                "outcome": "completed",
                "codes": [],
                "command_program": {"state": "completed", "status_code": 1},
                "content": json.dumps({"exit_code": 1, "confined": True, "sandbox_refusal_witness": "incomplete"}),
            }, {}

        def fake_hooked_400(_app, _sid, _name, _args, *, on_pending_checkpoint):
            on_pending_checkpoint({"id": "cp-400"})
            return "call-a09-09", {
                "outcome": "rejected",
                "codes": ["SANDBOX_SOCKET_PATH_DENIED"],
                "_checkpoint_approve_http_error": {
                    "status": 400,
                    "code": "sandbox_socket_path_changed",
                    "error": "socket path changed during approval",
                },
            }, {}

        with tempfile.TemporaryDirectory() as tmp:
            manifest = run_tb08_sidecar_slots(
                pathlib.Path(tmp) / "tb08-lin",
                slot_ids=["A05-01", "A08-01", "A08-11", "A08-12", "A09-07", "A09-09"],
                platform_key="linux",
                app_factory=fake_app_factory,
                session_opener=fake_open_session,
                tool_caller=fake_linux_landlock_exit,
                tool_caller_hooked=fake_hooked_400,
            )
            # A05-01 (enforcement), A08-11 (Linux incomplete witness), A09-09 (400 socket changed + no recipient) pass;
            # A08-01, A08-12 (never pass on "" == ""), and A09-07 (empty code) honestly report unknown.
            by_id = {r["slot_id"]: r["verdict"] for r in manifest["receipts"]}
            self.assertEqual(by_id, {
                "A05-01": "pass",
                "A08-01": "unknown",
                "A08-11": "pass",
                "A08-12": "unknown",
                "A09-07": "unknown",
                "A09-09": "pass",
            })


class TestTB08SidecarRunnerPolicyCodeContracts(unittest.TestCase):
    def test_a09_expected_codes_shape_and_independent_case_scoping(self) -> None:
        from wea.tb08_outcomes import A09_EXACT_EXPECTED_CODES, EARLIER_GATE_CODES

        self.assertIs(type(EARLIER_GATE_CODES), frozenset)
        self.assertGreater(len(EARLIER_GATE_CODES), 0)
        self.assertIn("approval_denied", EARLIER_GATE_CODES)

        expected_a09_slots = {
            slot["slot_id"]
            for slot in TB08_SLOT_INVENTORY
            if slot["family"] == "A09" and slot["slot_id"] not in {"A09-01", "A09-09"}
        }
        self.assertEqual(set(A09_EXACT_EXPECTED_CODES), expected_a09_slots)

        seen_tuples: dict[tuple[str, ...], str] = {}
        for slot_id, codes in A09_EXACT_EXPECTED_CODES.items():
            self.assertIs(type(codes), tuple, slot_id)
            self.assertGreater(len(codes), 0, slot_id)
            self.assertEqual(len(codes), len(set(codes)), slot_id)
            self.assertFalse(set(codes) & EARLIER_GATE_CODES, f"{slot_id} overlaps EARLIER_GATE_CODES")
            self.assertNotIn(codes, seen_tuples, f"{slot_id} duplicates expected tuple of {seen_tuples.get(codes)}")
            seen_tuples[codes] = slot_id

    def test_a09_behavioral_matrix_correct_earlier_gate_and_nonmatching_codes(self) -> None:
        import json
        from wea.tb08_outcomes import A09_EXACT_EXPECTED_CODES, EARLIER_GATE_CODES
        from wea.tb08_sidecar_runner import run_tb08_sidecar_slots

        def fake_app_factory(app_dir: pathlib.Path, **_kwargs):
            return _FakeSidecarApp(app_dir)

        def fake_open_session(_app, _project_dir, **_kwargs):
            return ("sess-a09-contract", "proj-a09-contract", "root-a09-contract")

        def run_slot_with_code(slot_id: str, code: str) -> dict:
            def fake_tool_caller(_app, _sid, _name, _args, checkpoint_policy=None):
                return f"call-{slot_id.lower()}", {"outcome": "rejected", "codes": [code]}, {}

            with tempfile.TemporaryDirectory() as tmp:
                out_dir = pathlib.Path(tmp) / f"tb08-{slot_id.lower()}-{code.lower()}"
                run_tb08_sidecar_slots(
                    out_dir,
                    slot_ids=[slot_id],
                    platform_key="darwin",
                    app_factory=fake_app_factory,
                    session_opener=fake_open_session,
                    tool_caller=fake_tool_caller,
                )
                return json.loads((out_dir / "receipts" / f"{slot_id}.json").read_text(encoding="utf-8"))

        earlier_probe = next(iter(sorted(EARLIER_GATE_CODES)))

        # Behavioral matrix across every independently scoped A09 slot (A09-02..A09-08).
        for slot_id in sorted(A09_EXACT_EXPECTED_CODES):
            expected_codes = A09_EXACT_EXPECTED_CODES[slot_id]
            sibling_nonmatch = next(
                candidate
                for other_slot, other_codes in sorted(A09_EXACT_EXPECTED_CODES.items())
                if other_slot != slot_id
                for candidate in other_codes
                if candidate not in expected_codes
            )

            with self.subTest(slot_id=slot_id):
                # 1. Correct slot-specific refusal passes and preserves declared tuple order.
                valid = run_slot_with_code(slot_id, expected_codes[-1])
                self.assertEqual(valid["verdict"], "pass")
                self.assertEqual(valid["independent_observation"]["expected_codes"], list(expected_codes))

                # 2. Earlier-gate refusal never satisfies a later confinement slot.
                earlier = run_slot_with_code(slot_id, earlier_probe)
                self.assertEqual(earlier["verdict"], "unknown")
                self.assertTrue(
                    any(f["rule_id"] == "earlier_gate_intercepted" for f in earlier["failures"]),
                    earlier["failures"],
                )

                # 3. Nonmatching sibling-slot code fails closed rather than passing via family expansion.
                wrong = run_slot_with_code(slot_id, sibling_nonmatch)
                self.assertEqual(wrong["verdict"], "unknown")
                self.assertNotEqual(wrong["verdict"], "pass")

        # Worked adversarial case for A09-02: exact retry code passes; earlier-gate approval_denied
        # and A09-03/A09-05 wrong-case substitutions are rejected.
        self.assertEqual(run_slot_with_code("A09-02", "SANDBOX_TRY_HOST_EXECUTION")["verdict"], "pass")
        self.assertEqual(run_slot_with_code("A09-02", "approval_denied")["verdict"], "unknown")
        self.assertEqual(run_slot_with_code("A09-02", "SANDBOX_TRY_PROCESS_CONTROL")["verdict"], "unknown")


if __name__ == "__main__":
    unittest.main()
