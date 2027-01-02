"""Check that WW03 qualifies only independently attributed receipts."""

from contextlib import ExitStack, contextmanager
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

from wait_watch import suite_ww03


def command(handle):
    return "command", {"content": {"background_jobs": [{"handle": handle}]}}, handle


def report(content):
    return {"session_id": "session", "messages": [{"role": "assistant", "content": content}]}


def ended(program, status):
    """The end of a wait as the model receives it."""
    return report("Wait ended: program_done (completed)\n\n" + json.dumps(
        {"program_id": program, "state": "completed", "status": status}))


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
        driver.call_wait.return_value = "wait", {"outcome": "completed"}, {"state": "parked", "program_id": "wait-1"}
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
                driver.call_wait.side_effect = [
                    ("wait", {"outcome": "completed"}, {"state": "parked", "program_id": program})
                    for program in ("wait-primary", "wait-retry")
                ]
                driver.await_pending.side_effect = (ended("wait-primary", 17), ended("wait-retry", 23))
                with patch.object(suite_ww03, "ProcessBarrier", side_effect=(first, second, third)):
                    result = suite_ww03.run_slot_c02(root, engine_bin=None, seed=1, timeout_s=1)

                self.assertEqual(result["assertions"]["sibling_remained_live"], True)
                self.assertEqual(result["assertions"]["exact_handle_selected"], True)
                if retry == "fresh":
                    self.assertEqual(result["status"], "passed")
                    self.assertEqual(parked.call_count, 2)
                    self.assertEqual(driver.call_wait.call_args.args[0], "wait fresh")
                else:
                    self.assertEqual(result["status"], "incomplete")
                    self.assertEqual(result["barrier_error"]["phase"], "c02.retry")
                    self.assertEqual(parked.call_count, 1)
                    driver.finish_turn.assert_not_called()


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
            told = json.dumps([{"refusal_witness": "complete"}]) + json.dumps([{"target": str(root.resolve() / "outside-escape.txt")}])
            driver.call_command.side_effect = (
                command("program"),
                ("refusals", {"content": {"stdout": told}}, ""),
            )
            driver.await_pending.side_effect = (ended("wait-1", 17),)
            with patch.object(suite_ww03, "LiveRefusalBarrier", return_value=live):
                result = suite_ww03.run_slot_c06(root, engine_bin=None, seed=1, timeout_s=1)

            self.assertTrue(result["assertions"]["distinct_terminal_exit_17"])
            self.assertTrue(result["assertions"]["refusal_told_while_live"])
            self.assertFalse(result["assertions"]["checker_publication_before_delivery_pass"])
            self.assertEqual(result["status"], "failed")
            self.assertEqual(parked.call_count, 1)
