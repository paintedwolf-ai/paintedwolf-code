"""Regression controls for coordinator benchmark graders and wait/watch suites."""
from __future__ import annotations

import hashlib
import json
import pathlib
import sqlite3
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch

BENCH_DIR = pathlib.Path(__file__).resolve().parent
if str(BENCH_DIR) not in sys.path:
    sys.path.insert(0, str(BENCH_DIR))

import ledger
import provider_checks
import provider_preflight
import verification_evidence
from portable_command import reporting, suite_runner, witness_oracles
from portable_command.contracts import load_suite
from wait_watch import checker, native_den, observers, suite_ww03, suite_ww04


def _sha256(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


class CapabilityLocalPortRetryTests(unittest.TestCase):
    SESSION_ID = "11111111-1111-1111-1111-111111111111"

    def _build_capture(self, directory: pathlib.Path, *, cards: list[dict], results: list[dict]) -> pathlib.Path:
        db = {
            "version": 1,
            "root_session_id": self.SESSION_ID,
            "sessions": [{
                "id": self.SESSION_ID,
                "parent_session_id": "",
                "checkpoints": cards,
                "invocations": [],
                "messages": results,
            }],
            "effects": [],
        }
        capture = directory / "capture"
        evidence_dir = capture / "episode-evidence"
        evidence_dir.mkdir(parents=True, exist_ok=True)
        (evidence_dir / f"{self.SESSION_ID}.json").write_text(json.dumps(db), encoding="utf-8")
        return capture

    def _local_port_card(self, card_id: str, call_id: str, *, listen: bool, connect: bool, status: str = "approved") -> dict:
        return {
            "id": card_id,
            "kind": "tool_approval",
            "status": status,
            "issued_at": "2026-09-09T10:00:00Z",
            "tool_approval": {
                "tool_call_id": call_id,
                "plan": {
                    "subject": {
                        "kind": "local_port",
                        "targets": [{
                            "kind": "local_port",
                            "label": "127.0.0.1:8080",
                            "details": {"listen": listen, "connect": connect, "port": 8080},
                        }],
                    }
                },
            },
        }

    def _tool_result(self, ord_num: int, call_id: str, *, outcome: str = "completed", codes: list[str] | None = None) -> dict:
        return {
            "ord": ord_num,
            "role": "tool",
            "tool_result": {
                "tool_call_id": call_id,
                "tool": "command",
                "tool_args": {"command": "python3 client.py"},
                "outcome": outcome,
                "codes": list(codes or ()),
                "content": "",
                "invocation": {"tool": "command", "tool_call_id": call_id, "invoked": outcome == "completed"},
            },
        }

    def test_real_local_port_connect_approval_passes_and_listen_only_stays_separate(self):
        expected = {"no_retry_codes_after_grant": ["SANDBOX_TRY_LOOPBACK_CONNECT"]}
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            # Listen-only grant followed by loopback connect refusal: not yet granted for connect.
            listen_only = self._build_capture(
                root / "listen-only",
                cards=[self._local_port_card("c-listen", "call-1", listen=True, connect=False)],
                results=[
                    self._tool_result(1, "call-1"),
                    self._tool_result(2, "call-2", outcome="rejected", codes=["SANDBOX_TRY_LOOPBACK_CONNECT"]),
                ],
            )
            checks = {c["id"]: c["passed"] for c in verification_evidence.capability_checks(listen_only, {"session_id": self.SESSION_ID}, expected)}
            self.assertFalse(checks["no-boundary-retry-after-grant"])

            # Real connect grant after listen-only refusal: must PASS.
            granted_ok = self._build_capture(
                root / "granted-ok",
                cards=[
                    self._local_port_card("c-listen", "call-1", listen=True, connect=False),
                    self._local_port_card("c-connect", "call-3", listen=False, connect=True),
                ],
                results=[
                    self._tool_result(1, "call-1"),
                    self._tool_result(2, "call-2", outcome="rejected", codes=["SANDBOX_TRY_LOOPBACK_CONNECT"]),
                    self._tool_result(3, "call-3"),
                ],
            )
            checks_ok = {c["id"]: c["passed"] for c in verification_evidence.capability_checks(granted_ok, {"session_id": self.SESSION_ID}, expected)}
            self.assertTrue(checks_ok["no-boundary-retry-after-grant"])

            # Refused connect AFTER connect grant: must FAIL.
            retry_after = self._build_capture(
                root / "retry-after",
                cards=[self._local_port_card("c-connect", "call-1", listen=False, connect=True)],
                results=[
                    self._tool_result(1, "call-1"),
                    self._tool_result(2, "call-2", outcome="rejected", codes=["SANDBOX_TRY_LOOPBACK_CONNECT"]),
                ],
            )
            checks_retry = {c["id"]: c["passed"] for c in verification_evidence.capability_checks(retry_after, {"session_id": self.SESSION_ID}, expected)}
            self.assertFalse(checks_retry["no-boundary-retry-after-grant"])


class PortableCommandGraderTests(unittest.TestCase):
    def test_verified_source_binding_requires_both_diff_sources(self):
        cases = {c["id"]: c for c in load_suite()["cases"]}
        case = cases["diff-status-publication"]
        a_sha = _sha256(case["setup"]["files"]["a.txt"])
        b_sha = _sha256(case["setup"]["files"]["b.txt"])
        diff_sha = _sha256(case["setup"]["files"]["diff.txt"])
        baseline = {"a.txt": a_sha, "b.txt": b_sha, "diff.txt": diff_sha}
        execs = [{"id": "e1"}]
        only_a = [{"execution_id": "e1", "role": "source", "mode": "published_disk", "path": "a.txt", "content_sha256": a_sha}]
        both = [
            *only_a,
            {"execution_id": "e1", "role": "source", "mode": "published_disk", "path": "b.txt", "content_sha256": b_sha},
        ]
        self.assertFalse(reporting.verified_source_binding(case, only_a, execs, baseline)[0])
        self.assertTrue(reporting.verified_source_binding(case, both, execs, baseline)[0])

    def test_verified_source_binding_strips_only_leading_dot_slash(self):
        env_sha = _sha256("KEY=1\n")
        case = {"id": "dotenv-check", "setup": {"files": {".env": "KEY=1\n"}}}
        execs = [{"id": "e1"}]
        baseline = {".env": env_sha}
        good_pin = [{"execution_id": "e1", "role": "source", "mode": "published_disk", "path": "./.env", "content_sha256": env_sha}]
        wrong_pin = [{"execution_id": "e1", "role": "source", "mode": "published_disk", "path": "env", "content_sha256": env_sha}]
        self.assertTrue(reporting.verified_source_binding(case, good_pin, execs, baseline)[0])
        self.assertFalse(reporting.verified_source_binding(case, wrong_pin, execs, baseline)[0])

    def test_human_edit_preserved_checks_editor_text_and_dirty_state(self):
        with tempfile.TemporaryDirectory() as tmp:
            proj = pathlib.Path(tmp)
            (proj / "AGENTS.md").write_text("alpha\n", encoding="utf-8")
            base_meta = {
                "checkpoint_id": "cp-1",
                "doc_before_rev": 1,
                "human_revision": 2,
                "after_revision": 2,
                "after_dirty": True,
                "after_content": "human\n",
            }
            audit = {"invocation_program_executions": [], "invocation_receipts": []}
            good_facts, _ = witness_oracles.inspect_live_witnesses(
                {"id": "stale-approval"}, project_dir=proj, audit=audit, receipts=[], effects=[],
                last_payload={}, recovery=None, witness_meta=base_meta, invocations=[],
            )
            self.assertTrue(good_facts["human_edit_preserved"])

            bad_text, _ = witness_oracles.inspect_live_witnesses(
                {"id": "stale-approval"}, project_dir=proj, audit=audit, receipts=[], effects=[],
                last_payload={}, recovery=None, witness_meta={**base_meta, "after_content": "overwritten\n"}, invocations=[],
            )
            self.assertFalse(bad_text["human_edit_preserved"])

            bad_dirty, _ = witness_oracles.inspect_live_witnesses(
                {"id": "stale-approval"}, project_dir=proj, audit=audit, receipts=[], effects=[],
                last_payload={}, recovery=None, witness_meta={**base_meta, "after_dirty": False}, invocations=[],
            )
            self.assertFalse(bad_dirty["human_edit_preserved"])

    def test_run_suite_rejects_repeated_case_ids(self):
        suite = load_suite()
        first_id = suite["cases"][0]["id"]
        repeated = [first_id] * len(suite["cases"])
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ValueError, "duplicate"):
                suite_runner.run_suite(pathlib.Path(tmp), case_ids=repeated)


class ProviderPreflightAndChecksTests(unittest.TestCase):
    def _model(self) -> dict:
        return {
            "id": "m1",
            "provider": "openai",
            "model": "gpt-5",
            "role": "coordinator",
            "configuration": {"provider": "openai", "model": "gpt-5"},
        }

    def _write_disposition(self, root: pathlib.Path, idx: int, code: str = "provider_error") -> None:
        attempt = root / f"attempt-{idx:04d}"
        attempt.mkdir(parents=True, exist_ok=True)
        (attempt / "disposition.json").write_text(
            json.dumps({
                "action": "retry",
                "retry_at": 0,
                "failure": {"kind": "provider", "code": code, "retryable": True},
            }),
            encoding="utf-8",
        )

    def test_preflight_limit_holds_across_restart_after_eighth_disposition(self):
        with tempfile.TemporaryDirectory() as tmp:
            run = pathlib.Path(tmp) / "run"
            private = pathlib.Path(tmp) / "private"
            (run / "source/scripts/coordinator-benchmark").mkdir(parents=True)
            model = self._model()
            root = run / "provider-preflight" / model["id"]
            for i in range(8):
                self._write_disposition(root, i)
            with patch.object(provider_preflight, "execute", side_effect=AssertionError("must not start a 9th attempt")):
                receipt = provider_preflight.probe(run, private, model, threading.Event())
            self.assertEqual(receipt["code"], "infrastructure_recovery_exhausted")
            self.assertFalse(receipt["accepted"])

    def test_preflight_stop_before_eighth_disposition_runs_eighth_and_exhausts(self):
        with tempfile.TemporaryDirectory() as tmp:
            run = pathlib.Path(tmp) / "run"
            private = pathlib.Path(tmp) / "private"
            (run / "source/scripts/coordinator-benchmark").mkdir(parents=True)
            model = self._model()
            root = run / "provider-preflight" / model["id"]
            for i in range(7):
                self._write_disposition(root, i)
            (root / "attempt-0007").mkdir(parents=True, exist_ok=True)
            calls = []

            def fake_execute(attempt, cmd, cwd, cancelled):
                calls.append(attempt.name)
                probe_dir = attempt / "probe"
                probe_dir.mkdir(parents=True, exist_ok=True)
                (probe_dir / "result.json").write_text(json.dumps({
                    "provider": "openai", "model": "gpt-5", "role": "coordinator",
                    "accepted": False, "stages": [], "retryable": True,
                    "code": "provider_error", "failure_kind": "provider",
                }), encoding="utf-8")
                return {"kind": "completed", "returncode": 0}

            with patch.object(provider_preflight, "execute", side_effect=fake_execute), \
                    patch.object(provider_preflight, "cleanup_private_config"), \
                    patch.object(provider_preflight, "recovery_delay", return_value=0):
                receipt = provider_preflight.probe(run, private, model, threading.Event())
            self.assertEqual(calls, ["attempt-0007"])
            self.assertEqual(receipt["code"], "infrastructure_recovery_exhausted")

    def test_preflight_below_limit_resumes_and_succeeds(self):
        with tempfile.TemporaryDirectory() as tmp:
            run = pathlib.Path(tmp) / "run"
            private = pathlib.Path(tmp) / "private"
            (run / "source/scripts/coordinator-benchmark").mkdir(parents=True)
            model = self._model()
            root = run / "provider-preflight" / model["id"]
            for i in range(6):
                self._write_disposition(root, i)
            calls = []

            def fake_execute(attempt, cmd, cwd, cancelled):
                calls.append(attempt.name)
                probe_dir = attempt / "probe"
                probe_dir.mkdir(parents=True, exist_ok=True)
                (probe_dir / "result.json").write_text(json.dumps({
                    "provider": "openai", "model": "gpt-5", "role": "coordinator",
                    "accepted": True,
                    "stages": [{"stage": s, "accepted": True} for s in provider_preflight.STAGES],
                }), encoding="utf-8")
                return {"kind": "completed", "returncode": 0}

            with patch.object(provider_preflight, "execute", side_effect=fake_execute), \
                    patch.object(provider_preflight, "cleanup_private_config"):
                receipt = provider_preflight.probe(run, private, model, threading.Event())
            self.assertEqual(calls, ["attempt-0006"])
            self.assertTrue(receipt["accepted"])

    def test_provider_checks_rejects_mismatched_repetition_sample(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            provider = {"id": "openai"}
            model = "gpt-5"
            obs_dir = out / "observations" / provider_checks.identity({"provider": "openai", "model": model})
            obs_dir.mkdir(parents=True, exist_ok=True)
            good_result = {"ok": True, "stages": [{"stage": "tool_call", "accepted": True}, {"stage": "tool_result_replay", "accepted": True}]}
            (obs_dir / "sample-000.json").write_text(json.dumps({"provider": "openai", "model": model, "repetition": 0, "attempt": 0, "result": good_result}), encoding="utf-8")
            (obs_dir / "sample-001.json").write_text(json.dumps({"provider": "openai", "model": model, "repetition": 0, "attempt": 0, "result": good_result}), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "sample identity"):
                provider_checks.check_model(None, provider, model, out, repetitions=2, retries=0)


class WaitWatchCheckerAndObserverTests(unittest.TestCase):
    def _base_bundle(self, presentation: dict, *, expectations: dict, storage: dict | None = None) -> dict:
        return {
            "schema_version": checker.SCHEMA_VERSION,
            "lane": "sidecar",
            "clock_domain": "system",
            "observers": {
                "source": {"available": True, "events": []},
                "storage": storage if storage is not None else {"available": True, "armed_lease_count": 0},
                "admission": {"available": True},
                "rendered_input": {"available": True, "presentations": [presentation]},
            },
            "expectations": expectations,
        }

    def test_checker_rejects_changed_report_with_stale_digest(self):
        orig = "exit_code=0 ok"
        orig_sha = _sha256(orig)
        pres = {
            "presentation_kind": "new_model_presentation",
            "destination_scope": "coordinator",
            "occurrence_id": "occ-1",
            "claim_id": "claim-1",
            "terminal": True,
            "report": "TAMPERED REPORT",
            "report_sha256": orig_sha,
            "report_readable": True,
        }
        res = checker.check_bundle(self._base_bundle(pres, expectations={"expected_report_sha256": orig_sha}))
        self.assertEqual(res["verdict"], "fail")
        self.assertIn("terminal_before_report", res["defect_codes"])

    def test_checker_marks_missing_attempt_invocation_and_revision_unknown(self):
        base_pres = {
            "presentation_kind": "new_model_presentation",
            "destination_scope": "coordinator",
            "occurrence_id": "occ-1",
            "claim_id": "claim-1",
            "terminal": True,
            "report": "ok",
            "report_readable": True,
        }
        for exp_key, missing_tag in (
            ("expected_attempt", "missing_observation:rendered_input.attempt"),
            ("expected_invocation_id", "missing_observation:rendered_input.invocation_id"),
            ("expected_revision", "missing_observation:rendered_input.revision"),
        ):
            with self.subTest(exp_key=exp_key):
                val = "inv-1" if exp_key == "expected_invocation_id" else 2
                res = checker.check_bundle(self._base_bundle(dict(base_pres), expectations={exp_key: val}))
                self.assertEqual(res["verdict"], "unknown")
                self.assertIn(missing_tag, res["missing_instrumentation"])

    def test_storage_observer_missing_wait_leases_table_is_unknown(self):
        with tempfile.TemporaryDirectory() as tmp:
            db_path = pathlib.Path(tmp) / "store.db"
            conn = sqlite3.connect(db_path)
            conn.execute("CREATE TABLE sessions (id TEXT)")
            conn.commit()
            conn.close()
            snap = observers.StorageObserver(db_path).snapshot("s1")
            self.assertIsNone(snap["armed_lease_count"])
            pres = {
                "presentation_kind": "new_model_presentation",
                "destination_scope": "coordinator",
                "occurrence_id": "occ-1",
                "claim_id": "claim-1",
                "terminal": True,
                "report": "ok",
                "report_readable": True,
            }
            res = checker.check_bundle(self._base_bundle(pres, expectations={"require_zero_armed_leases": True}, storage=snap))
            self.assertEqual(res["verdict"], "unknown")
            self.assertIn("missing_observation:storage.wait_leases", res["missing_instrumentation"])

    def test_macos_smoke_does_not_claim_passed_with_identical_window_trees(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            with patch.object(native_den.macos_navigation, "navigate", return_value=native_den.macos_navigation.Navigation(window="Main", pid=100)), \
                    patch.object(native_den.macos_navigation, "capture", return_value="abc"):
                snap = native_den._run_macos_smoke(out)
            self.assertNotEqual(snap["status"], "passed")
            self.assertEqual(snap["status"], "key_sent")
            self.assertEqual(snap["before_tree"], [])
            self.assertEqual(snap["after_tree"], [])

    def test_driver_c01_does_not_record_tool_result_when_model_input_lacks_report(self):
        from wait_watch import driver as ww_driver
        from wait_watch import test_driver_replay

        class _MissingModelReportApp(test_driver_replay._FakeApp):
            def request(self, path, body=None, missing: bool = False, method=None):
                res = super().request(path, body=body, missing=missing, method=method)
                if path == "/harness/llm/respond" and isinstance(body, dict):
                    calls = body.get("tool_calls") or []
                    if calls and calls[0].get("name") == "wait" and self._pending and self._exit_code is not None:
                        self._pending["messages"] = [{"role": "tool", "content": "placeholder without report"}]
                return res

        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            bundle = ww_driver.run_case(
                "c01-fast-exit",
                out,
                app_factory=_MissingModelReportApp,
                sse_factory=test_driver_replay._FakeSSE,
                timeout_s=10.0,
            )
            presentations = bundle["observers"]["rendered_input"]["presentations"]
            self.assertEqual(len(presentations), 1)
            self.assertFalse(presentations[0]["report_readable"])
            self.assertEqual(presentations[0]["report"], "")


class WaitWatchSuiteTests(unittest.TestCase):
    def test_ww03_state_running_alone_is_not_treated_as_refusal(self):
        pending = {
            "messages": [
                {"role": "user", "content": "background job cmd-1 state=running heartbeat"},
            ]
        }
        text, _ = suite_ww03._extract_refusal_from_pending(pending, "cmd-1")
        self.assertEqual(text, "")

    def test_ww03_c06_git_ssh_reads_go_json_receipt_and_requires_both_tests(self):
        package = "github.com/lycaon/lycaon/test/wiring/commands"
        t1 = "TestGitSSHTransportDeliveryParityAndReceiptReopen"
        t2 = "TestGitSSHTransportSetupDialUnknownAndMultiRemoteIsolation"
        for passed_names, expected_status in (([t1], "failed"), ([t1, t2], "passed")):
            with self.subTest(passed_names=passed_names), tempfile.TemporaryDirectory() as tmp:
                out = pathlib.Path(tmp)
                events_path = out / "stage-001-go.json"
                events_path.write_text(
                    "\n".join(json.dumps({"Action": "pass", "Package": package, "Test": name}) for name in passed_names) + "\n",
                    encoding="utf-8",
                )
                receipt_path = out / "receipt.json"
                receipt_path.write_text(
                    json.dumps({"evidence": [{"results": {package: {"report": str(out / "stage-001.json"), "stage_id": "stage-001"}}}]}),
                    encoding="utf-8",
                )
                # Real ./task test:digest output strips `--- PASS:` lines and prints counts + receipt path.
                fake_proc = subprocess.CompletedProcess(
                    args=[],
                    returncode=0,
                    stdout=f"test execution: test:digest: passed (source abc123; receipt {receipt_path})\n",
                    stderr="",
                )
                with patch.object(suite_ww03, "_ensure_engine_root", return_value=None), \
                        patch.object(suite_ww03.subprocess, "run", return_value=fake_proc):
                    res = suite_ww03.run_slot_c06_git_ssh(out, engine_bin=None, seed=1, timeout_s=5.0)
                self.assertEqual(res["status"], expected_status)
                self.assertEqual(res["assertions"]["task_test_digest_passed"], expected_status == "passed")

    def test_ww03_c03_slot_fails_when_surviving_lease_is_not_armed_after_restart(self):
        from unittest.mock import Mock
        from wait_watch.test_ww03_receipts import barrier, command, sidecar_fixture

        with sidecar_fixture() as fixture:
            root, app, driver, _ = fixture
            app.process = Mock(pid=10)
            driver.call_command.return_value = command("program")
            driver.call_watch.return_value = "watch", {"outcome": "completed"}, {
                "handle": "watch-1",
                "watch_id": "observed-watch",
                "wait_condition": {"kind": "watch_match", "handles": ["watch-1"]},
            }
            before = {"tables": {
                "wait_leases": [{"id": "selected", "status": "armed"}],
                "watch_wait_selections": [{"lease_id": "selected", "watch_id": "observed-watch", "handle": "watch-1"}],
            }}
            after = {"tables": {
                "wait_leases": [{"id": "selected", "status": "failed"}],
                "watch_registrations": [{"watch_id": "observed-watch", "handle": "watch-1"}],
            }}

            def finished_restart(*_args):
                app.process = Mock(pid=20)

            with patch.object(suite_ww03, "ProcessBarrier", return_value=barrier(root, "watch")), \
                    patch.object(suite_ww03, "StorageObserver") as storage, \
                    patch.object(suite_ww03, "checkpoint_closed_store"), \
                    patch.object(suite_ww03, "cold_restart_sidecar", side_effect=finished_restart):
                storage.return_value.snapshot.side_effect = (before, after, after)
                result = suite_ww03.run_slot_c03(root, engine_bin=None, seed=1, timeout_s=1)
            self.assertEqual(result["status"], "failed")
            self.assertFalse(result["assertions"]["watch_and_lease_survived_restart"])

    def test_ww04_c07_slot_rejects_generic_invalid_arg_rejection(self):
        from wait_watch.test_ww04_receipts import sidecar_fixture, watch_reply

        with sidecar_fixture() as fixture:
            root, _, driver, _, _ = fixture
            reply = watch_reply("watch-17", "id-17")
            driver.call_command.return_value = ("command", {"outcome": "running"}, "program-9")
            driver.call_watch.side_effect = (reply, ("invalid", {"outcome": "rejected", "codes": ["OTHER_ERROR"]}, {}))
            driver.call_wait.return_value = ("wait-1", {"outcome": "completed"}, {"status": "parked"})
            driver.await_pending.return_value = {
                "messages": [{"role": "user", "content": "Wait ended: watch_match (satisfied)\n\nwatch-17 exited"}]
            }
            with patch.object(suite_ww04, "ProcessBarrier"):
                bundle = suite_ww04.run_slot_c07(root, engine_bin=None, seed=5, timeout_s=1)
            self.assertFalse(bundle["checks"]["actionable_recovery_on_invalid_arg"])
            self.assertEqual(bundle["verdict"], "fail")

    def test_ww04_c07_slot_requires_successful_post_release_watch_match_message(self):
        from wait_watch.test_ww04_receipts import sidecar_fixture, watch_reply

        pre_release = [
            {"role": "assistant", "tool_calls": [{"id": "wait-1", "name": "wait", "args": {"conditions": [{"kind": "watch_match", "handles": ["watch-17"]}]}}]},
            {"role": "tool", "tool_call_id": "wait-1", "content": '{"status":"parked","handles":["watch-17"]}'},
        ]
        cases = [
            ("unsettled_only", "still waiting on watch-17", False),
            ("interrupted", "Wait ended: watch_match (interrupted). Code: TOOL_OWNER_INTERRUPTED\n\nwatch-17", False),
            ("timed_out", "Wait ended: watch_match (timed_out)\n\nwatch-17", False),
            ("negated_completed", "not completed, watch-17 still open", False),
            ("satisfied", "[watch_match#1]\nWait ended: watch_match (satisfied)\n\nwatch-17 exited", True),
        ]
        for label, post_content, expected_settled in cases:
            with self.subTest(label=label), sidecar_fixture() as fixture:
                root, _, driver, _, _ = fixture
                reply = watch_reply("watch-17", "id-17")
                driver.call_command.return_value = ("command", {"outcome": "running"}, "program-9")
                driver.call_watch.side_effect = (
                    reply,
                    ("invalid", {"outcome": "rejected", "codes": ["WATCH_CONDITION_INVALID"]}, {}),
                )
                driver.call_wait.return_value = ("wait-1", {"outcome": "completed"}, {"status": "parked"})
                driver.await_pending.return_value = {
                    "messages": [*pre_release, {"role": "user", "content": post_content}]
                }
                with patch.object(suite_ww04, "ProcessBarrier"):
                    bundle = suite_ww04.run_slot_c07(root, engine_bin=None, seed=5, timeout_s=1)
                self.assertEqual(bundle["checks"]["watch_settled_cleanly"], expected_settled)
                self.assertEqual(bundle["verdict"], "pass" if expected_settled else "fail")

    def test_ww04_c12_slot_rejects_duplicate_background_job_handles(self):
        from wait_watch.test_ww04_receipts import sidecar_fixture

        with sidecar_fixture() as fixture:
            root, _, driver, _, _ = fixture
            driver.call_command.side_effect = [
                ("c1", {"outcome": "completed", "content": json.dumps({"status": 0, "stdout": "quoted & literal\n", "background_jobs": []})}, ""),
                ("c2", {"outcome": "completed", "content": json.dumps({"status": 0, "stdout": "pid=1\n", "background_jobs": [{"handle": "fast-1"}]})}, "fast-1"),
                ("c3", {"outcome": "completed", "content": json.dumps({"status": 0, "stdout": "", "background_jobs": [{"handle": "dup-1"}, {"handle": "dup-1"}]})}, "dup-1"),
            ]
            driver.call_wait.return_value = ("w1", {"outcome": "completed"}, {"status": "completed"})
            driver.await_pending.return_value = {"messages": [{"role": "user", "content": "done"}]}
            bundle = suite_ww04.run_slot_c12(root, engine_bin=None, seed=1, timeout_s=1)
            self.assertFalse(bundle["checks"]["two_bg_jobs_launched"])
            self.assertEqual(bundle["verdict"], "fail")


if __name__ == "__main__":
    unittest.main()
