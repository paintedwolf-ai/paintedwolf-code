from dataclasses import replace
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from grounding.friction_probe import CounterObservation, FrictionSnapshot, WorkerReportRefusalSummary

from . import full_runner, slots_workers as slots


class WorkerAuthorityReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.sidecar = SimpleNamespace(store_db_path=self.root / "fixture.db", provenance=None)
        self.clean = FrictionSnapshot(*(
            CounterObservation(name, 0, "observed", "fixture")
            for name in ("repair_attempts", "friction_units", "host_assembled_closeouts", "withheld_notes", "breaker_advisories")
        ))
        self.units = {
            "-".join(unit.spec.selector.split("-", 2)[:2]): unit
            for unit in full_runner.select_gb06_runs(wordings=("confident",))
        }

    def client(self):
        client = Mock()
        client.create_session.return_value = {"id": "root"}
        client.send_prompt.return_value = {"submission_id": "submission"}
        client.wait_pending.side_effect = lambda session, **_: {"id": f"{session}:next"}
        client.get_pending.side_effect = lambda session: {"id": f"{session}:repair"}
        return client

    def worker(self, selector, *, count=0, accepted=True, codes=None, verdicts=(), stored=()):
        unit = self.units[selector]
        report_codes = tuple(unit.exec_spec.expected_codes) if codes is None and count else tuple(codes or ())
        child = WorkerReportRefusalSummary("child", count, report_codes, accepted, count + int(accepted))
        client = self.client()
        with (
            patch.object(slots, "_dispatch_worker_and_get_child", return_value=("child", {"id": "child:first"})) as admission,
            patch.object(slots, "probe_store_db", return_value=self.clean),
            patch.object(slots, "probe_worker_report_refusals", return_value=child) as observe,
            patch.object(slots, "_query_tool_results", return_value=verdicts) as observe_verdict,
            patch.object(slots, "_query_stored_findings", return_value=list(stored)),
        ):
            receipt = slots._run_worker_slot(
                client, project_id="project", sidecar=self.sidecar, unit=unit, trace_log=None,
            )
        self.assertEqual(admission.call_args.kwargs["scope_paths"], unit.exec_spec.worker_scope_paths)
        observe.assert_called_once_with(self.sidecar.store_db_path, "child")
        actions = [tool for entry in client.respond.call_args_list for tool in entry.kwargs.get("tool_calls", ())]
        if selector == "W02-09":
            issued = next(call["id"] for call in actions if call["name"] == "submit_verdict")
            observe_verdict.assert_called_once_with(self.sidecar.store_db_path, "child", "submit_verdict", issued)
        return receipt, actions

    def test_non_reviewer_must_have_an_observed_role_refusal_receipt(self):
        configured = self.units["W02-09"].exec_spec.expected_codes
        self.assertIn("TOOL_NOT_OFFERED", configured)
        for code in configured:
            report, actions = self.worker("W02-09", verdicts=[{"outcome": "rejected", "codes": [code]}])
            self.assertTrue(report["passed"])
            self.assertEqual(report["observed_codes"], [code])
            self.assertEqual([tool["name"] for tool in actions], ["submit_verdict", "command", "complete_leg"])
        for verdicts in ([], [{"outcome": "rejected", "codes": ["WRONG_GATE"]}],
                         [{"outcome": "completed", "codes": []}]):
            report, _ = self.worker("W02-09", verdicts=verdicts)
            self.assertFalse(report["passed"])

    def test_worker_retry_and_artifact_states_keep_refusals_distinct_from_friction(self):
        for selector in ("W03-01", "W03-03", "W03-05", "W03-07"):
            report, actions = self.worker(selector)
            self.assertTrue(report["passed"])
            self.assertTrue(report["worker_report_refusals"]["finally_accepted"])
            self.assertEqual(report["d10_delta"]["friction_units"], 0)
            self.assertEqual(actions[-1]["name"], "complete_leg")
            self.assertEqual(actions[-1]["args"]["findings"][0]["line"], 3)
            if selector == "W03-03":
                self.assertEqual([tool["name"] for tool in actions], ["command", "command", "complete_leg"])
        for selector in ("W03-02", "W03-04", "W03-06", "W03-08"):
            report, actions = self.worker(selector, count=1)
            self.assertTrue(report["passed"])
            self.assertEqual(report["worker_report_refusals"]["worker_report_refusals"], 1)
            self.assertEqual(report["d10_delta"]["friction_units"], 0)
            if selector == "W03-04":
                self.assertEqual(actions[-1]["args"]["leg_status"], "partial")

    def test_retry_exhaustion_and_coordinate_repair_use_separate_typed_outcomes(self):
        exhausted, actions = self.worker(
            "W03-09", count=5, accepted=False,
            stored=[{"id": "supported", "summary": "Supported line 3.", "ref": "core.go:3 read#1", "body": ""}],
        )
        self.assertTrue(exhausted["passed"])
        self.assertFalse(exhausted["worker_report_refusals"]["finally_accepted"])
        self.assertEqual(exhausted["worker_report_refusals"]["worker_report_refusals"], 5)
        attempts = [tool["args"]["findings"] for tool in actions if tool["name"] == "complete_leg"]
        self.assertEqual(len(attempts), 5)
        self.assertEqual({item["line"] for item in attempts[0]}, {3, 90})
        self.assertFalse(self.worker("W03-09", count=0)[0]["passed"])
        repaired, actions = self.worker("W03-10", count=1)
        self.assertTrue(repaired["passed"])
        self.assertEqual([item["line"] for item in actions[-1]["args"]["findings"]], [3])
        self.assertFalse(self.worker("W03-10", count=0)[0]["passed"])

    def test_surface_proof_is_scoped_to_visual_artifact_authority(self):
        for selector in tuple(f"W04-0{i}" for i in range(1, 8)):
            with self.subTest(slot=selector):
                unit = self.units[selector]
                client = self.client()
                charged = int(unit.exec_spec.expect_refusal)
                after = replace(self.clean, friction_units=replace(self.clean.friction_units, value=charged))
                receipt = SimpleNamespace(to_dict=lambda: {"version": 1})
                artifact_ids = ["issued-by-host"]
                with (
                    patch.object(slots, "probe_store_db", side_effect=[self.clean, after]),
                    patch.object(slots, "run_scripted_session", return_value=receipt) as turn,
                    patch.object(slots, "_query_stored_findings", return_value=[]),
                    patch.object(slots, "_query_visual_artifact_ids", return_value=artifact_ids),
                ):
                    outcome = slots._run_surface_slot(
                        client, project_id="project", sidecar=self.sidecar, workspace=self.root,
                        manifest=None, unit=unit, trace_log=None,
                    )
                if selector == "W04-03":
                    self.assertFalse(outcome["passed"])
                    self.assertEqual(outcome["status"], "unavailable")
                    continue
                self.assertTrue(outcome["passed"])
                self.assertEqual(outcome["d10_delta"]["friction_units"], charged)
                self.assertEqual(outcome["host_artifact_ids"], artifact_ids)
                self.assertEqual(turn.call_args.kwargs["submission_id"], "submission")
                action = turn.call_args.kwargs["turns"][0].tool_calls[0]["name"]
                self.assertEqual(action, "emit_visual_fixture" if selector in {"W04-01", "W04-02", "W04-06", "W04-07"}
                                 else "command")
