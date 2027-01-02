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
        self.driver.call_subscribe.return_value = "call", {"outcome": "completed"}, "watch-1"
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
        scene.pending = patches.enter_context(patch.object(suite_ww06.smoke_workers, "pending", return_value=None))
        patches.enter_context(patch.object(suite_ww06, "time", Mock(wraps=suite_ww06.time, sleep=Mock())))
        yield scene


class WW06ReceiptTests(unittest.TestCase):
    def test_c19_needs_the_fire_from_before_the_restart_to_be_told_and_read_once(self):
        for defect in ("", "told twice", "fired again", "never read"):
            with self.subTest(defect=defect), sidecar_fixture() as scene:
                fire = {"handle": "watch-1", "presentation_id": "a19", "offered_at": "before", "shown_at": None, "shown_ref": None}
                fires = scene.tables["watch_query_deliveries"] = [{**fire, "handle": "watch-9", "presentation_id": "other"}, fire]
                before = message("before", "Arming the watch")
                unrelated = message("other", "Subscription watch-9 has 1 new result.")
                told = message("told", "Subscription watch-1 has 1 new result.")
                again = [message("again", told["content"])] if defect == "told twice" else []
                scene.driver.await_pending.side_effect = [
                    {"id": "first", "messages": [before]}, {"id": "resumed", "messages": [before, unrelated, told]},
                    {"id": "answered", "messages": [before, unrelated, told]},
                    {"id": "final", "messages": [before, unrelated, told, *again]},
                ]

                def read(_wait, **_options):
                    if defect == "never read":
                        return "call", {"outcome": "completed"}, {"status": 1}
                    fire.update(shown_at="after", shown_ref="call")
                    if defect == "fired again":
                        fires.append({**fire, "presentation_id": "b20"})
                    return "call", {"outcome": "completed"}, {"status": 0, "stdout": '[{"id": "program", "exit_code": 17}]'}

                scene.driver.call_wait.side_effect = read
                result = scene.run(suite_ww06._run_c19_cold_sidecar_restart)
                self.assertTrue(result["checks"]["unread_fire_before_restart"])
                self.assertTrue(result["checks"]["confirmed_cold_restart"])
                self.assertEqual(result["verdict"], "fail" if defect else "pass", result)
                scene.app.cold_restart.assert_called_once()

    def test_c19_needs_the_handle_of_the_subscription(self):
        with sidecar_fixture() as scene:
            scene.driver.call_subscribe.return_value = "call", {"outcome": "rejected"}, ""
            result = scene.run(suite_ww06._run_c19_cold_sidecar_restart)
            self.assertEqual(result["verdict"], "fail")
            self.assertTrue(any("c19.subscribe" in error for error in result["errors"]))
            scene.app.cold_restart.assert_not_called()
            scene.collector.close.assert_called_once()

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
