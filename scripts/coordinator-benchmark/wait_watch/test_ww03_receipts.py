"""Check that WW03 qualifies only independently attributed receipts."""

from contextlib import ExitStack, contextmanager
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from wait_watch import suite_ww03


def command(handle):
    return "command", {"content": {"background_jobs": [{"handle": handle}]}}, handle


def report(content):
    return {"session_id": "session", "messages": [{"role": "assistant", "content": content}]}


def barrier(root, name):
    fixture = Mock(release_path=root / f"released-{name}", is_reached=Mock(return_value=True))
    fixture.command_string.return_value = f"fixture {name}"
    fixture.source_facts.return_value = {"fixture": name}
    fixture.release.side_effect = lambda: fixture.release_path.touch() or {}
    return fixture


@contextmanager
def sidecar_fixture():
    with tempfile.TemporaryDirectory() as temporary, ExitStack() as patches:
        root = Path(temporary)
        app = Mock(
            process=None, url="http://127.0.0.1:1", token="fixture",
            directory=root, config=root / "config", manual=True,
        )
        app.request.return_value = {}
        driver = Mock()
        driver._dump_state.return_value = {}
        driver.call_wait.return_value = "wait", {"outcome": "completed"}, {"status": "parked", "until_complete": True}
        driver.await_pending.return_value = report("Fixture result")
        patches.enter_context(patch.object(
            suite_ww03, "_make_wait_watch_app_factory", return_value=lambda _: app,
        ))
        patches.enter_context(patch.object(suite_ww03, "SSECollector"))
        patches.enter_context(patch.object(
            suite_ww03, "create_isolated_session", return_value=("session", "project", "", ""),
        ))
        patches.enter_context(patch.object(suite_ww03, "WaitWatchDriver", return_value=driver))
        parked = patches.enter_context(patch.object(suite_ww03, "_confirm_parked_lease"))
        yield root, app, driver, parked


class WW03ReceiptTests(unittest.TestCase):
    def test_c02_selects_a_fresh_retry_and_checks_exact_terminal_status(self):
        for retry in ("fresh", "primary"):
            with self.subTest(retry=retry), sidecar_fixture() as fixture:
                root, _, driver, parked = fixture
                first, second, third = [barrier(root, name) for name in ("primary", "sibling", "retry")]
                driver.call_command.side_effect = (command("primary"), command("sibling"), command(retry))
                driver.await_pending.side_effect = (
                    report("process_done handle=primary termination=exited exit_code=17"),
                    report("process_done handle=fresh termination=exited exit_code=23"),
                )
                with patch.object(suite_ww03, "ProcessBarrier", side_effect=(first, second, third)):
                    result = suite_ww03.run_slot_c02(root, engine_bin=None, seed=1, timeout_s=1)

                self.assertEqual(result["assertions"]["sibling_remained_live"], True)
                self.assertEqual(result["assertions"]["exact_handle_selected"], True)
                if retry == "fresh":
                    self.assertEqual(result["status"], "passed")
                    self.assertEqual(parked.call_count, 2)
                    self.assertEqual(driver.call_wait.call_args.args[0], [{"kind": "process_done", "handles": ["fresh"]}])
                else:
                    self.assertEqual(result["status"], "incomplete")
                    self.assertEqual(result["barrier_error"]["phase"], "c02.retry")
                    self.assertEqual(parked.call_count, 1)
                    driver.finish_turn.assert_not_called()

    def test_c03_checkpoint_reuses_only_the_selected_registration_and_lease(self):
        for defect in ("", "unrelated-lease", "unrelated-watch", "selector", "same-pid"):
            with self.subTest(defect=defect), sidecar_fixture() as fixture:
                root, app, driver, parked = fixture
                process_before = Mock(pid=10)
                app.process = process_before
                driver.call_command.return_value = command("program")
                driver.call_watch.return_value = "watch", {"outcome": "completed"}, {
                    "handle": "watch-1", "watch_id": "observed-watch",
                    "wait_condition": {"kind": "watch_match", "handles": ["watch-1"]},
                }
                before = {"tables": {
                    "wait_leases": [{"id": "selected", "status": "armed"}, {"id": "other", "status": "armed"}],
                    "watch_wait_selections": [{
                        "lease_id": "selected", "watch_id": "unrelated" if defect == "selector" else "observed-watch",
                        "handle": "watch-1",
                    }],
                }}
                after = {"tables": {
                    "wait_leases": [{"id": "other" if defect == "unrelated-lease" else "selected", "status": "armed"}],
                    "watch_registrations": [{
                        "watch_id": "unrelated" if defect == "unrelated-watch" else "observed-watch", "handle": "watch-1",
                    }],
                }}

                def finished_restart(*_args):
                    app.process = Mock(pid=10 if defect == "same-pid" else 20)

                with patch.object(suite_ww03, "ProcessBarrier", return_value=barrier(root, "watch")), \
                        patch.object(suite_ww03, "StorageObserver") as storage, \
                        patch.object(suite_ww03, "checkpoint_closed_store"), \
                        patch.object(suite_ww03, "cold_restart_sidecar", side_effect=finished_restart):
                    storage.return_value.snapshot.side_effect = (before, after, after)
                    result = suite_ww03.run_slot_c03(root, engine_bin=None, seed=1, timeout_s=1)
                self.assertEqual(result["status"], "failed" if defect else "passed")
                self.assertEqual(result["assertions"]["armed_lease_persisted_before_restart"], defect != "selector")
                self.assertEqual(result["assertions"]["sidecar_restarted_cleanly"], defect != "same-pid")
                self.assertEqual(result["assertions"]["watch_and_lease_survived_restart"], defect in ("", "same-pid"))
                parked.assert_called_once()

    def test_c03_owned_restart_uses_the_same_store_and_handshakes_on_the_new_port(self):
        with sidecar_fixture() as fixture:
            root, app, _, _ = fixture
            previous = Mock(pid=10)
            app.process = previous
            launch = Mock(return_value=Mock(pid=20))
            child_process = Mock(Popen=launch, STDOUT=subprocess.STDOUT)
            with patch.object(suite_ww03, "resolve_engine_binary", return_value=(Path("/fixture/engine"), None)), \
                    patch.object(suite_ww03, "checkpoint_closed_store") as checkpoint, \
                    patch.object(suite_ww03, "subprocess", child_process):
                suite_ww03.cold_restart_sidecar(app, None)
                app.log.close()
            checkpoint.assert_called_once_with(ledger_path(root), previous)
            self.assertEqual(launch.call_args.args[0], ["/fixture/engine", "serve", "--db", str(ledger_path(root))])
            self.assertEqual(launch.call_args.kwargs["env"]["LYCAON_ADDR"], f"127.0.0.1:{app.port}")
            self.assertEqual(app.process.pid, 20)
            app.ready.assert_called_once()

    def test_c05_measures_get_and_head_and_distinguishes_the_typed_refusal(self):
        for code in ("SANDBOX_TRY_LOOPBACK_CONNECT", "WAIT_CONDITION_INVALID"):
            with self.subTest(code=code), sidecar_fixture() as fixture:
                root, _, driver, _ = fixture
                driver.call_wait.return_value = "wait", {
                    "outcome": "rejected", "codes": [code], "content": "SANDBOX_TRY_LOOPBACK_CONNECT",
                }, {}
                result = suite_ww03.run_slot_c05(root, engine_bin=None, seed=1, timeout_s=1)

                intended = code == "SANDBOX_TRY_LOOPBACK_CONNECT"
                self.assertTrue(result["assertions"]["fixture_started_serving_503"])
                self.assertTrue(result["assertions"]["fixture_transitioned_to_204"])
                self.assertEqual(result["assertions"]["missing_grant_http_refused"], intended)
                self.assertEqual(result["assertions"]["missing_grant_port_refused"], intended)
                self.assertEqual(result["status"], "passed" if intended else "failed")

    def test_c06_needs_publication_order_in_addition_to_a_distinct_terminal_receipt(self):
        with sidecar_fixture() as fixture:
            root, _, driver, parked = fixture
            live = barrier(root, "live")
            live.ping_alive.return_value = True
            live.trigger_refusal.return_value = {"recorded": True}
            live.wait_refusal_attempted.return_value = {"recorded": True}
            live.trigger_refusal_path = root / "refusal-observed"
            live.trigger_refusal_path.touch()
            driver.call_command.return_value = command("program")
            driver.await_pending.side_effect = (
                report("sandbox_refusal handle=program state=running"),
                report("process_done handle=program termination=exited exit_code=17"),
            )
            with patch.object(suite_ww03, "LiveRefusalBarrier", return_value=live):
                result = suite_ww03.run_slot_c06(root, engine_bin=None, seed=1, timeout_s=1)

            self.assertTrue(result["assertions"]["distinct_terminal_exit_17_no_replay"])
            self.assertTrue(result["assertions"]["typed_refusal_received_while_live"])
            self.assertFalse(result["assertions"]["checker_publication_before_delivery_pass"])
            self.assertEqual(result["status"], "failed")
            self.assertEqual(parked.call_count, 2)
