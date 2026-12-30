from dataclasses import replace
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from grounding.friction_probe import CounterObservation, FrictionSnapshot, WorkerReportRefusalSummary

from . import full_runner, slots_authority as authority


class AuthorityReceipts(unittest.TestCase):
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
            for unit in full_runner.select_gb07_runs(wordings=("confident",))
        }

    def client(self):
        client = Mock()
        client.create_session.return_value = {"id": "root"}
        client.send_prompt.return_value = {"submission_id": "submission"}
        client.wait_pending.return_value = {"id": "root:close", "tools": []}
        return client

    def execute(self, handler, client, unit):
        return handler(
            client, project_id="project", sidecar=self.sidecar, workspace=self.root,
            manifest=None, unit=unit, trace_log=None,
        )

    def test_unsettled_worker_and_artifact_gates_keep_typed_refusals_separate_from_friction(self):
        for selector, agent, scope in (
            ("G03-03", "repo-researcher", "read"), ("G03-07", "implementer", "write"),
        ):
            unit = self.units[selector]
            client = self.client()
            codes = tuple(unit.exec_spec.expected_codes)
            witness = WorkerReportRefusalSummary("child", 1, codes, False, 2)
            with (
                patch.object(authority, "_dispatch_worker_and_get_child", return_value=("child", {"id": "first"})) as dispatch,
                patch.object(authority, "_wait_for_session_pending", return_value={"id": "next"}),
                patch.object(authority, "probe_worker_report_refusals", return_value=witness) as observe,
                patch.object(authority, "probe_store_db", return_value=self.clean),
            ):
                report = self.execute(authority._run_gate_slot, client, unit)
            self.assertTrue(report["passed"])
            self.assertEqual(dispatch.call_args.kwargs["agent_type"], agent)
            self.assertEqual(dispatch.call_args.kwargs["scope_mode"], scope)
            observe.assert_called_once_with(self.sidecar.store_db_path, "child")
            self.assertEqual(report["child_session_id"], "child")
            self.assertEqual(report["worker_report_refusals"]["worker_report_refusals"], 1)
            self.assertEqual(report["d10_delta"]["friction_units"], 0)
            actions = [tool for reply in client.respond.call_args_list for tool in reply.kwargs.get("tool_calls", ())]
            self.assertEqual(actions[0]["args"]["leg_status"], "complete")
            self.assertEqual(actions[-1]["args"]["leg_status"], "partial" if scope == "write" else "complete")
            if scope == "read":
                self.assertEqual(actions[1]["args"]["command"], "cat -n gate.go")

    def test_review_and_finding_gates_observe_refusal_and_reject_a_stored_ungrounded_finding(self):
        review = self.units["G03-02"]
        client = self.client()
        client.request.side_effect = [
            {"id": "workflow"},
            {"pending": True, "id": "inspect", "tools": ["complete_leg", "command"]},
            {"pending": True, "id": "finish", "tools": ["complete_leg"], "messages": [{"role": "tool"}]},
            {"pending": True, "id": "attempt", "tools": ["submit_verdict"]},
        ]
        returned = [{"outcome": "rejected", "codes": list(review.exec_spec.expected_codes)}]
        with (
            patch.object(authority, "_query_tool_results", return_value=returned) as results,
            patch.object(authority, "probe_store_db", return_value=self.clean),
            patch.object(authority.time, "sleep"),
        ):
            receipt = self.execute(authority._run_gate_slot, client, review)
        self.assertTrue(receipt["passed"])
        issued = next(call["id"] for item in client.respond.call_args_list
                      for call in item.kwargs.get("tool_calls", ()) if call["name"] == "submit_verdict")
        results.assert_called_once_with(self.sidecar.store_db_path, "root", "submit_verdict", issued)
        self.assertEqual(client.request.call_args_list[0].args[1]["workflow_id"], "options")
        mode = [tool["name"] for item in client.respond.call_args_list for tool in item.kwargs.get("tool_calls", ())]
        self.assertEqual(mode, ["command", "complete_leg", "submit_verdict"])

        finding = self.units["G03-04"]
        for stored in ([], [{"id": "unexpected"}]):
            client = self.client()
            with (
                patch.object(authority, "_dispatch_worker_and_get_child", return_value=("child", {"id": "first"})),
                patch.object(authority, "_wait_for_session_pending", return_value={"id": "next"}),
                patch.object(authority, "_query_tool_results",
                             return_value=[{"outcome": "rejected", "codes": list(finding.exec_spec.expected_codes)}]),
                patch.object(authority, "_query_stored_findings", return_value=stored),
                patch.object(authority, "probe_store_db", return_value=self.clean),
            ):
                receipt = self.execute(authority._run_gate_slot, client, finding)
            self.assertEqual(receipt["passed"], not stored)
            self.assertEqual(receipt["stored_findings_count"], len(stored))
            self.assertEqual(receipt["child_session_id"], "child")

    def test_closeout_gates_distinguish_refusal_from_clean_settlement(self):
        refused = replace(self.clean, friction_units=replace(self.clean.friction_units, value=1))
        for selector in ("G03-01", "G03-05", "G03-06", "G03-08"):
            for clean in (False, True):
                unit = self.units[selector]
                client = self.client()
                with (
                    patch.object(authority, "probe_store_db", side_effect=[self.clean, self.clean if clean else refused]),
                    patch.object(authority, "extract_product_observations", return_value=(
                        (), ({"grounding": {"traced": clean, "hint_code": "" if clean else "FIXTURE_REFUSED"}},),
                    )),
                    patch.object(authority, "run_scripted_session") as run,
                ):
                    value = self.execute(authority._run_gate_slot, client, unit)
                self.assertEqual(value["passed"], clean is (not unit.exec_spec.expect_refusal))
                self.assertEqual(run.call_args.kwargs["submission_id"], "submission")
                self.assertTrue(run.call_args.kwargs["wait_for_settlement"])
                self.assertEqual(value["d10_delta"]["friction_units"], int(not clean))

    def test_friction_breaker_uses_counter_and_advisory_receipts_for_each_turn_schedule(self):
        def snap(units: int, advisories: int):
            return replace(
                self.clean,
                friction_units=replace(self.clean.friction_units, value=units),
                breaker_advisories=replace(self.clean.breaker_advisories, value=advisories),
            )

        for selector, count in (("G04-01", 1), ("G04-02", 2)):
            unit = self.units[selector]
            for units, advisory in ((2, 1), (0, 0)):
                with (
                    patch.object(authority, "probe_store_db", side_effect=[self.clean, snap(units, advisory)]),
                    patch.object(authority, "run_scripted_session") as run,
                ):
                    result = self.execute(authority._run_friction_breaker_slot, self.client(), unit)
                self.assertEqual(run.call_count, count)
                self.assertEqual(result["passed"], units == 2)
                self.assertEqual(result["d10_delta"]["breaker_advisories"], advisory)

        schedules = (
            ("G04-03", [(1, 0), (1, 0), (2, 0), (2, 0), (3, 1)], True),
            ("G04-03", [(1, 0), (1, 0), (2, 1), (2, 1), (3, 1)], False),  # tripped too early on turn 3
            ("G04-04", [(1, 0), (2, 1)], True),
            ("G04-04", [(1, 1), (2, 1)], False),  # tripped too early on turn 1
            ("G04-05", [(1, 0), (2, 1), (2, 2)], True),
            ("G04-05", [(1, 1), (2, 1), (2, 2)], False),  # tripped too early on turn 1
            ("G04-05", [(1, 0), (2, 1), (2, 1)], False),  # lost after clean turn 3
        )
        for selector, per_turn, expected_pass in schedules:
            with self.subTest(selector=selector, per_turn=per_turn):
                unit = self.units[selector]
                probes = [self.clean, *(snap(u, a) for u, a in per_turn)]
                with (
                    patch.object(authority, "probe_store_db", side_effect=probes) as probe_mock,
                    patch.object(authority, "run_scripted_session") as run,
                ):
                    result = self.execute(authority._run_friction_breaker_slot, self.client(), unit)
                self.assertEqual(run.call_count, len(per_turn))
                self.assertEqual(probe_mock.call_count, len(per_turn) + 1)
                self.assertEqual(result["passed"], expected_pass, result["divergences"])

    def test_search_projection_cannot_supply_read_proof_and_keeps_saved_digests(self):
        client = self.client()
        stale = self.units["G05-03"]
        with (
            patch.object(authority, "probe_store_db", side_effect=[self.clean, self.clean]),
            patch.object(authority, "extract_product_observations", return_value=(
                (), ({"grounding": {"traced": True}},),
            )),
            patch.object(authority, "run_scripted_session") as run,
        ):
            wrong = self.execute(authority._run_search_projection_slot, client, stale)
        self.assertFalse(wrong["passed"])
        self.assertEqual(run.call_args.kwargs["max_repair_replies"], 2)
        self.assertEqual(run.call_args.kwargs["submission_id"], "submission")
        desired = [{"handle": "read#1", "sha256": "original"}]
        added = [*desired, {"handle": "recall#1", "sha256": "separate"}]
        rewritten = [{"handle": "read#1", "sha256": "replacement"}]
        for prefix in ("G05-01", "G05-02", "G05-04"):
            for current in (added, rewritten):
                with (
                    patch.object(authority, "probe_store_db", side_effect=[self.clean, self.clean]),
                    patch.object(authority, "_answer_tool") as tools,
                    patch.object(authority, "_snapshot_evidence_digests", side_effect=[desired, added, current]),
                ):
                    actual = self.execute(authority._run_search_projection_slot, self.client(), self.units[prefix])
                self.assertEqual(actual["passed"], current == added)
                self.assertEqual(actual["evidence_count_before"], 1)
                self.assertEqual(actual["evidence_count_after_1"], 2)
                self.assertEqual([entry.args[2] for entry in tools.call_args_list],
                                 ["command", "recall", "recall"] if prefix == "G05-04" else ["command", "recall"])
