import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

import plan_rows
import record_rows

from . import offline
from .fireworks_transport import CHAT_PATH
from .spend import MODEL
from .synthetic import FIXTURE_KEY, SyntheticFireworks, review_fixture


def send(fixture, names=(), *, stream=False, calls=()):
    body = json.dumps({
        "model": MODEL,
        "stream": stream,
        "messages": [{"role": "assistant", "tool_calls": [{"id": call}]} for call in calls],
        "tools": [{"type": "function", "function": {"name": name}} for name in names],
    }).encode()
    return fixture(FIXTURE_KEY, CHAT_PATH, body)


class SyntheticProviderTests(unittest.TestCase):
    def test_catalog_and_invalid_request_do_not_count_as_inference(self):
        fixture = SyntheticFireworks()
        with self.assertRaises(ValueError):
            fixture("wrong-fixture-key", CHAT_PATH, b"{}")
        catalog = fixture(FIXTURE_KEY, "/v1/models", None)
        self.assertEqual(json.load(catalog)["data"], [{"id": MODEL, "object": "model"}])
        invalid = fixture(FIXTURE_KEY, "/v1/unsupported", b"{}")
        self.assertEqual(invalid.status, 400)
        self.assertEqual(json.load(invalid)["error"]["code"], "invalid_fixture_path")
        self.assertEqual(fixture.sent, [])
        self.assertEqual(fixture.status_codes, [])

    def test_stream_retry_keeps_worker_step_and_emits_one_usage_receipt(self):
        fixture = SyntheticFireworks(
            coordinator_steps=(("command", {"command": "start"}), ("command", {"command": "wait"})),
            worker_steps=(("command", {"command": "deliver"}),),
            retry_once=True,
        )
        refused = send(fixture, ("command",), stream=True)
        self.assertEqual(refused.status, 503)
        streamed = send(fixture, ("command",), stream=True)
        self.assertEqual(streamed.headers["Content-Type"], "text/event-stream")
        raw_events = streamed.read().decode().strip().split("\n\n")
        self.assertEqual(raw_events.pop(), "data: [DONE]")
        call, finish, usage = [json.loads(event.removeprefix("data: ")) for event in raw_events]
        self.assertEqual(call["model"], MODEL)
        tool = call["choices"][0]["delta"]["tool_calls"][0]
        self.assertEqual((tool["id"], tool["index"]), ("call_d165_fixture_2", 0))
        self.assertEqual(tool["function"]["name"], "command")
        self.assertEqual(json.loads(tool["function"]["arguments"]), {"command": "start"})
        self.assertEqual(finish["choices"][0]["finish_reason"], "tool_calls")
        self.assertEqual(usage["usage"], {"prompt_tokens": 98, "completion_tokens": 12, "total_tokens": 110})
        for calls, step in (((), "deliver"), ((tool["id"],), "wait")):
            reply = json.load(send(fixture, ("command",), calls=calls))["choices"][0]["message"]["tool_calls"][0]
            self.assertEqual(json.loads(reply["function"]["arguments"]), {"command": step})
        self.assertEqual(json.load(send(fixture, ("command",)))["choices"][0]["finish_reason"], "stop")
        self.assertEqual(fixture.status_codes, [503, 200, 200, 200, 200])

    def test_review_fixture_preserves_head_of_each_steps_queue(self):
        fixture = review_fixture()
        unavailable = json.load(send(fixture, ("request_tools",)))
        self.assertEqual(unavailable["choices"][0]["finish_reason"], "stop")

        def next_call(*calls):
            response = json.load(send(fixture, ("command",), calls=calls))
            call = response["choices"][0]["message"]["tool_calls"][0]
            return call["id"], json.loads(call["function"]["arguments"])

        first, planned = next_call()
        self.assertTrue(plan_rows.changes_plan(planned))
        self.assertTrue(record_rows.writes(next_call(first)[1], "workers"))
        next_call()
        rejected, corrected = next_call()[1], next_call()[1]
        self.assertTrue(record_rows.writes(rejected, "deliveries"))
        self.assertIn("read#999999", rejected["command"])
        self.assertIn("read#1\"", corrected["command"])


def reconciled_usage(usage, caller="coordinator"):
    return (
        {"charged": "0.0001", "input_tokens": usage["prompt_tokens"], "output_tokens": usage["completion_tokens"]},
        {"status": "reported", "usage_source": "provider", "caller": caller,
         "prompt_tokens": usage["prompt_tokens"], "completion_tokens": usage["completion_tokens"]},
    )


class OfflineReconciliationTests(unittest.TestCase):
    def test_reconciliation_keeps_failed_send_held_and_checks_usage_identity(self):
        fixture = SyntheticFireworks(retry_once=True)
        self.assertEqual(send(fixture, ("inspect_source",), stream=True).status, 503)
        usage = json.load(send(fixture))["usage"]
        charged, host = reconciled_usage(usage, "worker")
        report = {"calls": [{"charged": None}, charged], "host_model_calls": [host]}
        receipt = offline.reconcile_calls(report, fixture)
        self.assertTrue(receipt["passed"])
        self.assertEqual(receipt["held_reservations"], 1)
        self.assertEqual(receipt["host_calls_by_caller"], {"worker": 1})
        self.assertEqual(receipt["synthetic_upstream_statuses"], {503: 1, 200: 1})
        charged["input_tokens"] += 1
        mismatch = offline.reconcile_calls(report, fixture)
        self.assertFalse(mismatch["checks"]["one_proved_reservation_per_host_call"])
        self.assertEqual(mismatch["unmatched_host_usage"], [(98, 12, 1)])
        self.assertEqual(mismatch["unmatched_ledger_usage"], [(99, 12, 1)])
        report["calls"].pop(0)
        wrong_count = offline.reconcile_calls(report, fixture)
        self.assertFalse(wrong_count["checks"]["one_reservation_per_send"])
        self.assertFalse(wrong_count["checks"]["one_held_reservation_per_unsuccessful_send"])

    def test_selected_offline_case_writes_receipt_and_validates_transport_proof(self):
        selector = "answer-after-compaction"
        proof_passed = False

        def run_case(**options):
            self.assertEqual(options["scenario"].selector, selector)
            self.assertEqual(options["key"], FIXTURE_KEY)
            self.assertEqual(options["fixture_context_length"], 32000)
            self.assertTrue(options["trace_friction"])
            options["output"].mkdir()
            response = json.load(send(options["upstream"], ("inspect_source",)))
            self.assertEqual(response["choices"][0]["finish_reason"], "tool_calls")
            charged, host = reconciled_usage(response["usage"])
            return {
                "calls": [charged], "host_model_calls": [host],
                "turns": [{"execution": {"submission_status": "complete"}}],
                "sessions": {"session": {"friction": {"complete": True}}},
                "spend": {"transport_faults": []}, "compaction": {"passed": proof_passed},
            }

        with TemporaryDirectory() as scratch, patch.object(offline, "run_chat", side_effect=run_case):
            for proof_passed in (False, True):
                out = Path(scratch) / str(proof_passed)
                args = ["offline", "--engine-bin", "engine", "--product-root", ".", "--product-commit",
                        "head", "--engine-sha256", "digest", "--out-dir", str(out),
                        "--scenario", selector, "--trace-friction"]
                with patch.object(sys, "argv", args):
                    if proof_passed:
                        self.assertEqual(offline.main(), 0)
                        summary = json.loads((out / "campaign-summary.json").read_text())
                        self.assertEqual(summary["lane"], "synthetic_offline")
                        self.assertEqual(set(summary["scenarios"]), {selector})
                    else:
                        with self.assertRaises(RuntimeError):
                            offline.main()
                        self.assertFalse((out / "campaign-summary.json").exists())
                receipt = json.loads((out / selector / "admission-reconciliation.json").read_text())
                self.assertTrue(receipt["passed"])
                self.assertEqual(receipt["settled_reservations"], 1)
