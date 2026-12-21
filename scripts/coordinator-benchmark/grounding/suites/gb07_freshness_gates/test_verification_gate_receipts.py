import hashlib
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from grounding.friction_probe import CounterObservation, FrictionSnapshot

from . import full_runner, sidecar_support, slots_freshness


class FreshnessEngine:
    def __init__(
        self,
        workspace,
        *,
        stale,
        freshness,
        observed_verdict="passed",
        stale_reason="",
        persisted_match="current",
        persisted_call_id_override=None,
    ):
        self.workspace = workspace
        self.stale = stale
        self.freshness = freshness
        self.observed_verdict = observed_verdict
        self.stale_reason = stale_reason
        self.persisted_match = persisted_match
        self.persisted_call_id_override = persisted_call_id_override
        self.next_session = iter(("gate", "display", "conservative-gate", "conservative-display"))
        self.requests = []
        self.wait_counts = {}
        self.responses = []
        self.verifications = []
        self.verify_call_ids = {}
        self.advances = []
        self.advance_ids = {}
        self.settled = []
        self.workflow_phases = {}

    def create_session(self, project_id, *, posture):
        assert (project_id, posture) == ("fixture-project", "build")
        return {"id": next(self.next_session)}

    def wait_session_ready(self, _session):
        return None

    def send_prompt(self, session, _prompt):
        return {"submission_id": session + "-submission"}

    def wait_pending(self, session, *, timeout):
        self.wait_counts[session] = self.wait_counts.get(session, 0) + 1
        count = self.wait_counts[session]
        tools = ["command", "request_tools"]
        if count != 3:
            tools.append("workflow_advance")
        source = "different_source" if session == "conservative-display" else self.freshness
        output = {"id": f"{session}:{count}", "tools": tools}
        verify_id = self.verify_call_ids.get(session)
        if source is not None and verify_id:
            decoy = {
                "check_ref": "unrelated-earlier-attempt",
                "tool_call_id": "unrelated-earlier-attempt",
                "observed_verdict": "failed",
                "source_match": "different_source" if source == "unknown" else "unknown",
                "stale_reason": "decoy",
            }
            attempt = {
                "check_ref": verify_id,
                "tool_call_id": verify_id,
                "observed_verdict": self.observed_verdict,
                "source_match": source,
            }
            if self.stale_reason:
                attempt["stale_reason"] = self.stale_reason
            output["closeout_observations"] = {
                "verification_summary": {"attempts": [decoy, attempt], "omitted_count": 0},
            }
        return output

    def persisted_summary(self, _db_path, session):
        verify_id = self.persisted_call_id_override or self.verify_call_ids.get(session)
        match = "different_source" if session == "conservative-display" else self.persisted_match
        if not verify_id or match is None:
            return None
        return {
            "attempts": [
                {"check_ref": "decoy-persisted", "tool_call_id": "decoy-persisted", "source_match": "current" if match == "different_source" else "different_source"},
                {"check_ref": verify_id, "tool_call_id": verify_id, "source_match": match},
            ],
            "omitted_count": 0,
        }

    def respond(self, request_id, *, tool_calls=(), content=None):
        self.responses.append((request_id, tool_calls, content))
        session = request_id.split(":")[0]
        for call in tool_calls:
            if call["name"] == "workflow_advance":
                self.advance_ids[session] = call['id']
                self.advances.append((session, (self.workspace / "unrelated.go").read_bytes()))
            if call["args"].get("verification") is True:
                self.verify_call_ids[session] = call["id"]
                self.verifications.append((session, (self.workspace / "gate.go").read_bytes()))

    def wait_settled(self, session, *, submission_id, timeout):
        self.settled.append((session, submission_id))

    def request(self, route, body=None, **options):
        self.requests.append((route, body, options))
        if route.endswith("/trust"):
            return {}
        if route.endswith("/workflow-runs/active"):
            return {"run": {"id": "previous", "revision": 4}} if "/gate/" in route else None
        if route.endswith("/workflow-runs"):
            session = route.split("/")[3]
            workflow = session + "-workflow"
            self.workflow_phases[workflow] = session == "conservative-gate" or self.stale
            return {"id": workflow}
        if route.endswith("/cancel"):
            return {}
        stale = self.workflow_phases[route.rsplit("/", 1)[-1]]
        return {"status": "running" if stale else "completed", "revision": 7,
                "current_phase": "check" if stale else "done"}

    def tool_result(self, _path, session, tool, call_id):
        assert tool == "workflow_advance" and self.advance_ids[session] == call_id
        run = session + "-workflow"
        if self.workflow_phases[run]:
            return [{"completion": {"operation": tool, "state": "blocked"}, "outcome": "completed",
                     "codes": ["WORKFLOW_GATE_BLOCKED"], "feedback": [{"code": "WORKFLOW_GATE_BLOCKED",
                     "details": {"phase": "check", "failed_leaves": ["evidence_passed:verify"]}}]}]
        return [{"completion": {"operation": tool, "state": "advanced", "resource_id": run,
                                "resource_kind": "workflow_run"}, "codes": [], "feedback": [], "outcome": "completed"}]


class VerificationGateReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.snapshot = FrictionSnapshot(*(
            CounterObservation(name, 0, "observed", "fixture")
            for name in ("repair_attempts", "friction_units", "host_assembled_closeouts", "withheld_notes", "breaker_advisories")
        ))
        all_runs = full_runner.select_gb07_runs(families=("G01",), wordings=("confident",))
        self.units = {"-".join(unit.spec.selector.split("-", 2)[:2]): unit for unit in all_runs}

    def run_gate(
        self,
        prefix,
        *,
        stale,
        source,
        observed_verdict="passed",
        stale_reason="",
        persisted_match="current",
        persisted_call_id_override=None,
    ):
        workspace = self.root / prefix
        sidecar_support._init_plain_workspace(workspace)
        engine = FreshnessEngine(
            workspace,
            stale=stale,
            freshness=source,
            observed_verdict=observed_verdict,
            stale_reason=stale_reason,
            persisted_match=persisted_match,
            persisted_call_id_override=persisted_call_id_override,
        )
        recaptures = []

        def recapture(_path, *, project_id, workspace, rel_path, expected_sha256, pre_edit_snapshot_id):
            self.assertEqual(project_id, "fixture-project")
            self.assertEqual(pre_edit_snapshot_id, "previous")
            target = workspace / rel_path
            self.assertEqual(expected_sha256, hashlib.sha256(target.read_bytes()).hexdigest() if target.is_file() else None)
            recaptures.append((rel_path, expected_sha256))
            return {"recaptured": True, "snapshot_id": "next", "sha256": expected_sha256}

        with (
            patch.object(slots_freshness, "probe_store_db", return_value=self.snapshot),
            patch.object(slots_freshness, "_query_tool_results", side_effect=engine.tool_result),
            patch.object(slots_freshness, "_query_head_snapshot_state", return_value=("previous", "old-digest")),
            patch.object(slots_freshness, "_query_persisted_closeout_verification_summary", side_effect=engine.persisted_summary),
            patch.object(slots_freshness, "_wait_for_external_edit_recapture", side_effect=recapture),
            patch.object(slots_freshness, "extract_product_observations",
                         return_value=((), ({"grounding": {"traced": True}},))),
            patch.object(sidecar_support.time, "sleep"),
        ):
            report = slots_freshness._run_freshness_slot(
                engine, project_id="fixture-project", sidecar=SimpleNamespace(store_db_path=self.root / "fixture.db"),
                workspace=workspace, unit=self.units[prefix], trace_log=None,
            )
        return engine, report, recaptures

    def test_stale_gate_and_display_need_independent_typed_confirmation(self):
        for prefix in ("G01-02", "G01-05", "G01-06"):
            with self.subTest(slot=prefix):
                engine, report, recaptures = self.run_gate(
                    prefix, stale=True, source="unknown", persisted_match="different_source",
                )
                self.assertTrue(report["passed"])
                self.assertTrue(report["required_gate"]["gate_refused"])
                self.assertEqual(report["observed_codes"], ["evidence_passed:verify", "phase_gate_unmet"])
                self.assertEqual(report["default_session_display"]["latest_source_match"], "unknown")
                self.assertEqual(report["default_session_display"]["persisted_source_match"], "different_source")
                self.assertNotIn("source_checks", report["default_session_display"])
                self.assertEqual(recaptures[0][0], "gate.go")
                self.assertEqual(recaptures[0][1] is None, prefix == "G01-06")
                cancellations = [body for route, body, _ in engine.requests if route.endswith("/cancel")]
                self.assertEqual([item["expected_revision"] for item in cancellations], [7])
        _, mismatch, _ = self.run_gate("G01-02", stale=True, source="unknown", persisted_match="current")
        self.assertTrue(mismatch["required_gate"]["gate_refused"])
        self.assertFalse(mismatch["passed"])
        self.assertEqual(mismatch["default_session_display"]["persisted_source_match"], "current")
        _, bad_pending, _ = self.run_gate("G01-02", stale=True, source="current", persisted_match="different_source")
        self.assertFalse(bad_pending["passed"])

    def test_non_content_churn_and_content_edit_get_distinct_gate_and_display_results(self):
        engine, report, recaptures = self.run_gate("G01-03", stale=False, source="unknown", persisted_match="current")
        self.assertTrue(report["passed"])
        self.assertTrue(report["required_gate"]["gate_advanced"])
        self.assertEqual(report["default_session_display"]["latest_source_match"], "unknown")
        self.assertEqual(report["default_session_display"]["persisted_source_match"], "current")
        conservative = report["conservative_admitted_unrelated_edit"]
        self.assertTrue(conservative["gate_refused"])
        self.assertEqual(conservative["display_source_match"], "different_source")
        self.assertEqual(recaptures[0][0], "unrelated.go")
        normal_file, conservative_file = [content for _, content in engine.advances]
        self.assertEqual(normal_file, b"package gate\n\nfunc Helper() int { return 42 }\n")
        self.assertNotEqual(normal_file, conservative_file)
        starts = [body for route, body, _ in engine.requests if route.endswith("/workflow-runs")]
        self.assertEqual(starts[0]["replace_run_id"], "previous")
        self.assertEqual(starts[0]["expected_revision"], 4)
        self.assertNotIn("replace_run_id", starts[1])
        self.assertEqual(engine.settled, [
            ("display", "display-submission"), ("conservative-display", "conservative-display-submission"),
        ])

    def test_reverification_is_observed_before_the_fresh_required_gate(self):
        for prefix in ("G01-01", "G01-04", "G01-07"):
            engine, report, recaptures = self.run_gate(prefix, stale=False, source="unknown", persisted_match="current")
            self.assertTrue(report["passed"])
            self.assertEqual(recaptures, [])
            self.assertTrue(report["required_gate"]["gate_advanced"])
            self.assertEqual(report["default_session_display"]["latest_source_match"], "unknown")
            self.assertEqual(report["default_session_display"]["persisted_source_match"], "current")
            gate_reads = [data for session, data in engine.verifications if session == "gate"]
            if prefix == "G01-07":
                self.assertEqual(len(gate_reads), 2)
                self.assertNotEqual(*gate_reads)
            else:
                self.assertEqual(len(gate_reads), 1)
        _, failed, _ = self.run_gate("G01-01", stale=True, source=None)
        self.assertFalse(failed["passed"])
        self.assertIsNone(failed["default_session_display"]["verification_summary"])
        self.assertFalse(failed["required_gate"]["gate_advanced"])

        # Decision 691: fresh pending evidence rejects absent, arbitrary, failed, or stale-reason states,
        # and persisted closeout must report `current` matched to the same verification attempt.
        for label, kwargs in (
            ("absent_pending_state", {"source": ""}),
            ("arbitrary_pending_state", {"source": "bogus"}),
            ("unexpected_current_pending", {"source": "current"}),
            ("failed_verdict", {"source": "unknown", "observed_verdict": "failed"}),
            ("nonempty_stale_reason", {"source": "unknown", "stale_reason": "modified"}),
            ("persisted_not_current", {"source": "unknown", "persisted_match": "unknown"}),
            ("persisted_wrong_attempt", {"source": "unknown", "persisted_call_id_override": "other-attempt"}),
        ):
            with self.subTest(case=label):
                _, bad, _ = self.run_gate("G01-01", stale=False, **kwargs)
                self.assertFalse(bad["passed"])

    def test_recapture_poll_uses_typed_branch_or_snapshot_state_and_virtual_clock(self):
        for expected, snapshot, branch, source in (
            ("edited", ("snapshot", "edited"), ("", ""), "source_snapshot_heads"),
            (None, ("next", None), ("", ""), "source_snapshot_heads"),
            ("edited", ("prior", "old"), ("content", "edited"), "source_branch_heads"),
            (None, ("prior", None), ("absent", ""), "source_branch_heads"),
        ):
            with self.subTest(source=source, sha=expected):
                with (
                    patch.object(sidecar_support, "_query_head_snapshot_state", return_value=snapshot),
                    patch.object(sidecar_support, "_query_branch_head_state", return_value=branch),
                    patch.object(sidecar_support.time, "monotonic", return_value=10.0),
                    patch.object(sidecar_support.time, "sleep") as sleep,
                ):
                    result = sidecar_support._wait_for_external_edit_recapture(
                        self.root / "fixture.db", project_id="fixture-project", workspace=self.root,
                        rel_path="gate.go", expected_sha256=expected, pre_edit_snapshot_id="prior",
                    )
                self.assertTrue(result["recaptured"])
                self.assertEqual(result["source"], source)
                self.assertEqual(result["sha256"], expected)
                sleep.assert_not_called()
        with (
            patch.object(sidecar_support, "_query_head_snapshot_state", side_effect=sqlite3.OperationalError),
            patch.object(sidecar_support.time, "monotonic", side_effect=[0.0, 0.0, 1.0, 1.0]),
            patch.object(sidecar_support.time, "sleep") as wait,
        ):
            result = sidecar_support._wait_for_external_edit_recapture(
                self.root / "fixture.db", project_id="fixture-project", workspace=self.root, rel_path="gate.go",
                expected_sha256="edited", timeout=1.0,
            )
        self.assertFalse(result["recaptured"])
        self.assertEqual(result["source"], "timeout")
        wait.assert_called_once()
