"""Verify WW06 receipt routes with controlled sidecar transitions."""

from contextlib import ExitStack, contextmanager, redirect_stdout
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

from wait_watch import suite_ww06


def message(message_id, content):
    return {"id": message_id, "role": "assistant", "content": content}


def watch(handle, identity):
    return "call", {"outcome": "completed"}, {"handle": handle, "watch_id": identity}


class SidecarFixture:
    def __init__(self, root):
        self.root = root
        self.tables = {}
        self.app = Mock(process=None, url="http://127.0.0.1:1", token="fixture")
        self.app.request.return_value = {}
        self.app.cold_restart.return_value = {"old_pid": 10, "new_pid": 20}
        self.driver = Mock()
        self.driver._dump_state.return_value = {"phase": "fixture"}
        self.driver.call_command.return_value = "call", {"outcome": "completed"}, "program"
        self.driver.call_watch.return_value = watch("watch-1", "observed-watch")
        self.driver.await_pending.return_value = {"session_id": "session", "messages": []}
        self.barrier = Mock(child_pid=17)
        self.barrier.command_string.return_value = "fixture &"
        self.barrier.wait_reached.return_value = {"pid": 17}
        self.barrier.release.return_value = {"triggered": True}
        self.barrier.source_facts.return_value = {"pid": 17}
        self.barrier.is_reached.return_value = False

    def snapshot(self, _session):
        return {"available": True, "clock_domain": "system", "tables": self.tables}

    def run(self, runner):
        return runner(Path("/fixture/engine"), self.root, 1)


@contextmanager
def sidecar_fixture():
    with tempfile.TemporaryDirectory() as temporary, ExitStack() as patches:
        scene = SidecarFixture(Path(temporary))
        patches.enter_context(patch.object(suite_ww06, "RestartableSidecarApplication", return_value=scene.app))
        collector = patches.enter_context(patch.object(suite_ww06, "SSECollector"))
        scene.collector = collector.return_value
        patches.enter_context(patch.object(
            suite_ww06, "create_isolated_session", return_value=("session", "project", "root", ""),
        ))
        patches.enter_context(patch.object(suite_ww06, "ProcessBarrier", return_value=scene.barrier))
        patches.enter_context(patch.object(suite_ww06, "WaitWatchDriver", return_value=scene.driver))
        storage = patches.enter_context(patch.object(suite_ww06, "StorageObserver"))
        storage.return_value.snapshot.side_effect = scene.snapshot
        scene.idle = patches.enter_context(patch.object(suite_ww06, "_wait_session_idle"))
        scene.parked = patches.enter_context(patch.object(suite_ww06, "_confirm_parked_lease", return_value={"lease": "armed"}))
        scene.pending = patches.enter_context(patch.object(suite_ww06.smoke_workers, "pending", return_value=None))
        patches.enter_context(patch.object(suite_ww06, "time", Mock(wraps=suite_ww06.time, sleep=Mock())))
        yield scene


class WW06ReceiptTests(unittest.TestCase):
    def test_c19_correlates_the_exact_receipt_after_restart_and_detects_duplicates(self):
        for duplicate in (False, True):
            with self.subTest(duplicate=duplicate), sidecar_fixture() as scene:
                match = {
                    "match_id": "match", "watch_id": "observed-watch",
                    "reservation_state": "pending", "source_occurrence_id": "occurrence",
                }
                scene.tables["watch_matches"] = [
                    {"match_id": "other-match", "watch_id": "other-watch", "reservation_state": "pending"}, match,
                ]
                before = message("before", "Arming the watch")
                unrelated = message("other", "Watch observations (receipt f00):\n- watch-99 ready")
                observed = message("observed", "Watch observations (receipt a19):\n- watch-1 completed")
                final = [before, unrelated, observed]
                if duplicate:
                    final.append(message("duplicate", observed["content"]))
                scene.driver.await_pending.side_effect = [
                    {"messages": [before]}, {"messages": [before, unrelated, observed]}, {"messages": final},
                ]

                def finish(request, _reply):
                    if request["messages"][-1] != observed:
                        return
                    match["reservation_state"] = "delivered"
                    match["delivery_id"] = "a19"
                    scene.tables["watch_deliveries"] = [{
                        "state": "committed", "destination_kind": "model", "delivery_id": "a19",
                        "watch_ids_json": '["observed-watch"]', "match_ids_json": '["match"]',
                    }]

                scene.driver.finish_turn.side_effect = finish
                result = scene.run(suite_ww06._run_c19_cold_sidecar_restart)
                self.assertEqual(result["checks"]["presented_receipt_id"], "a19")
                self.assertTrue(result["checks"]["receipt_correlated_to_sqlite_match"])
                self.assertTrue(result["checks"]["sqlite_delivery_contains_match"])
                self.assertTrue(result["checks"]["confirmed_cold_restart"])
                self.assertEqual(result["checks"]["zero_duplicate_presentation"], not duplicate)
                self.assertEqual(result["verdict"], "fail" if duplicate else "pass")
                scene.app.cold_restart.assert_called_once()

    def test_c19_cannot_treat_an_unidentified_registration_as_a_pending_match(self):
        with sidecar_fixture() as scene:
            scene.driver.call_watch.return_value = watch("watch-1", "")
            scene.tables["watch_matches"] = [
                {"match_id": "foreign", "watch_id": "foreign", "reservation_state": "pending"},
            ]
            result = scene.run(suite_ww06._run_c19_cold_sidecar_restart)
            self.assertEqual(result["verdict"], "fail")
            self.assertTrue(any("c19.register_watch" in error for error in result["errors"]))
            scene.app.cold_restart.assert_not_called()
            scene.collector.close.assert_called_once()

    def test_c20_stop_fence_grades_durable_admissions_across_the_next_user_turn(self):
        for unwanted in (False, True):
            with self.subTest(unwanted=unwanted), sidecar_fixture() as scene:
                submissions = []
                scene.tables["prompt_submissions"] = submissions

                def request(path, body=None, **_kwargs):
                    if path.endswith("/prompts"):
                        submissions.append({"id": body["operation_id"], "origin": "user"})
                    if path.endswith("/abort"):
                        scene.tables["watch_registrations"] = [{
                            "watch_id": "observed-watch", "state": "terminal",
                            "terminal_outcome": "canceled", "final_receipt_id": "canceled",
                        }]
                        scene.tables["watch_session_state"] = [{"stop_fence_seq": 1, "stopped_at": "2026-11-29T00:00:00Z"}]
                    return {}

                def release():
                    self.assertEqual(scene.tables["watch_session_state"][0]["stop_fence_seq"], 1)
                    if unwanted:
                        submissions.append({"id": "unexpected", "origin": "loop_wake"})

                scene.app.request.side_effect = request
                scene.barrier.release.side_effect = release
                result = scene.run(suite_ww06._run_c20_stop_fence_sessions)
                self.assertTrue(result["checks"]["stop_fence_seq_recorded"])
                self.assertTrue(result["checks"]["evidence_retained_final_receipt"])
                self.assertEqual(result["checks"]["zero_durable_admissions_while_stopped"], not unwanted)
                self.assertEqual(result["checks"]["zero_watch_admissions_through_next_user"], not unwanted)
                self.assertEqual(result["verdict"], "fail" if unwanted else "pass")
                scene.parked.assert_called_once()

    def test_c20_unjoined_process_remains_an_observation(self):
        with sidecar_fixture() as scene:
            scene.tables["invocation_programs"] = [{"id": "program-row", "state": "interrupted", "status_code": None}]
            with patch.object(suite_ww06, "_pid_alive", side_effect=(True, False)):
                result = scene.run(suite_ww06._run_c20_stop_command_observation)
            self.assertEqual(result["verdict"], "pass")
            self.assertTrue(result["observation_only"])
            self.assertFalse(result["observation"]["pid_alive_after_stop"])
            self.assertEqual(result["observation"]["invocation_program_states_after_stop"], [
                {"id": "program-row", "state": "interrupted", "status_code": None},
            ])

    def test_c21_requires_real_restart_typed_capacity_and_exact_budget(self):
        for defect in ("", "fake-rejection", "bad-time", "unchanged-pid", "wrong-cancel"):
            with self.subTest(defect=defect), sidecar_fixture() as scene:
                timestamp = "invalid" if defect == "bad-time" else "2026-11-29T00:00:00Z"
                scene.tables["watch_session_state"] = [{"wake_admissions_json": json.dumps([timestamp])}]
                code = "WATCH_CONDITION_INVALID" if defect == "fake-rejection" else "WATCH_CAPACITY_REACHED"
                before = {"outcome": "rejected", "codes": [code], "content": "WATCH_CAPACITY_REACHED"}
                after = {"outcome": "rejected", "codes": ["WATCH_CAPACITY_REACHED"]}
                scene.driver.call_watch.side_effect = (
                    watch("watch-wake", "wake"),
                    *(watch(f"watch-{i}", f"id-{i}") for i in range(8)),
                    ("full", before, {}), ("full", after, {}), watch("watch-new", "replacement"),
                )
                scene.driver.call_watch_control.return_value = (
                    "cancel", {"outcome": "completed"},
                    {"outcome": "canceled", "handle": "watch-1" if defect == "wrong-cancel" else "watch-0"},
                )
                if defect == "unchanged-pid":
                    scene.app.cold_restart.return_value = {"old_pid": 10, "new_pid": 10}
                result = scene.run(suite_ww06._run_c21_budget_sidecar_restart)
                self.assertEqual(result["verdict"], "fail" if defect else "pass")
                self.assertTrue(result["checks"]["filled_live_watch_slots"])
                self.assertTrue(result["checks"]["slot_reuse_after_restart"])
                self.assertEqual(result["checks"]["ninth_rejected_before_restart"], defect != "fake-rejection")
                self.assertEqual(result["checks"]["wake_budget_recorded_before_restart"], defect != "bad-time")
                self.assertEqual(result["checks"]["confirmed_cold_restart"], defect != "unchanged-pid")
                self.assertEqual(result["checks"]["cancel_after_restart_ok"], defect != "wrong-cancel")

    def test_cli_preserves_d5_label_and_fails_nonzero_on_a_rejected_slot(self):
        slot = "C20-stop-command-observation"
        failed = {"verdict": "fail", "observation_only": True, "errors": ["lost stop reply"]}
        with tempfile.TemporaryDirectory() as temporary, redirect_stdout(io.StringIO()):
            root = Path(temporary)
            with patch.object(suite_ww06, "resolve_engine_binary", return_value=(Path("/fixture/engine"), {})), \
                    patch.dict(suite_ww06.SLOT_RUNNERS, {slot: Mock(return_value=failed)}):
                result = suite_ww06.main(["--engine", "/fixture/engine", "--out", str(root), "--slot", slot])
            self.assertEqual(result, 1)
            report = json.loads((root / "ww06-summary.json").read_text())
            digest = report.pop("sha256")
            self.assertEqual(digest, suite_ww06.canonical_sha256(report))
            self.assertTrue(report["slots"][slot]["observation_only"])
            self.assertEqual(report["slots"][slot]["errors"], ["lost stop reply"])

    def test_wait_session_idle_blocks_only_on_declared_pending_submission_statuses(self):
        from wait_watch.barriers import BarrierTimeoutError

        for status, should_settle in [
            ("complete", True),
            ("failed", True),
            ("interrupted", True),
            ("canceled", True),
            ("queued", False),
            ("running", False),
        ]:
            with self.subTest(status=status), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                app = Mock(directory=root)
                snapshot = {"tables": {"prompt_submissions": [{"id": "sub-1", "status": status, "completed_at": ""}]}}
                observer = Mock()
                observer.snapshot.return_value = snapshot
                with patch.object(suite_ww06, "StorageObserver", return_value=observer):
                    if should_settle:
                        suite_ww06._wait_session_idle(
                            app, "sess-1", phase="test", timeout_s=0.1, dump_state=lambda: {}
                        )
                    else:
                        with self.assertRaises(BarrierTimeoutError):
                            suite_ww06._wait_session_idle(
                                app, "sess-1", phase="test", timeout_s=0.05, dump_state=lambda: {}
                            )
