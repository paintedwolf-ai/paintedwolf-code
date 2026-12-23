from contextlib import ExitStack, closing
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import MagicMock, patch

from . import full_runner, sidecar_support


class PersistedRunnerReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)

    def test_receipts_use_the_observed_session_and_typed_tool_identity(self):
        database = self.root / "sidecar.db"
        with closing(sqlite3.connect(database)) as db, db:
            db.executescript("""
                CREATE TABLE messages (
                    id TEXT, session_id TEXT, ord INTEGER, role TEXT, tool_calls_json TEXT,
                    tool_result_json TEXT, workflow_feedback_json TEXT
                );
                CREATE TABLE findings (id TEXT, session_id TEXT, agent TEXT, summary TEXT, ref TEXT, body TEXT);
                CREATE TABLE visual_artifacts (id TEXT, session_id TEXT);
                CREATE TABLE worker_jobs (id TEXT, parent_session_id TEXT, child_session_id TEXT, status TEXT);
            """)
            db.executemany("INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?)", [
                ("request", "root", 1, "assistant", '[{"id":"call-1","name":"record_finding"}]', "", ""),
                ("response", "root", 2, "tool", "", '{"tool_call_id":"call-1","outcome":"rejected","content":"Code: FINDING_UNGROUNDED","args":{"code":"FORGED"}}',
                 '{"details":[{"code":"FINDING_UNGROUNDED"}]}'),
                ("typed", "root", 3, "tool", "", '{"tool":"record_finding","tool_call_id":"call-3","outcome":"rejected",'
                 '"assistant_message_id":"request",'
                 '"codes":["FINDING_UNGROUNDED"]}', ""),
                ("conflict", "root", 3, "assistant", '[{"id":"mismatch","name":"record_finding"}]', "", ""),
                ("wrong", "root", 4, "tool", "", '{"tool":"command","tool_call_id":"mismatch","outcome":"rejected"}', ""),
                ("spoof", "root", 4, "user", "", '{"tool":"record_finding","tool_call_id":"call-3","outcome":"completed"}', ""),
                ("dangling", "root", 4, "tool", "", '{"tool":"record_finding","tool_call_id":"orphan","outcome":"rejected",'
                 '"assistant_message_id":"foreign","codes":["FINDING_UNGROUNDED"]}', ""),
                ("unknown", "root", 4, "tool", "", '{"tool_call_id":"call-2","outcome":"completed"}', ""),
                ("other", "foreign", 1, "tool", "", '{"tool":"record_finding","tool_call_id":"call-3","outcome":"completed"}', ""),
                ("malformed", "root", 4, "tool", "", "{", ""),
            ])
            db.execute("INSERT INTO findings VALUES ('one','root','worker','summary','read#1','fixture')")
            db.execute("INSERT INTO findings VALUES ('two','foreign','worker','summary','read#2','external')")
            db.execute("INSERT INTO visual_artifacts VALUES ('image-1','root'), ('image-2','foreign')")
            db.execute("INSERT INTO worker_jobs VALUES ('job-1','root','leg','done'), ('job-2','foreign','external','done')")
        def findings(*ids):
            return sidecar_support._query_tool_results(database, "root", "record_finding", *ids)

        receipts = findings("call-3", "call-1")
        self.assertEqual([entry["tool_call_id"] for entry in receipts], ["call-3", "call-1"])
        self.assertEqual([entry["codes"] for entry in receipts], [["FINDING_UNGROUNDED"], []])
        for unavailable in ("call-2", "mismatch", "orphan", "missing", "call-3"):
            self.assertEqual(findings("call-3", unavailable), [])
        with closing(sqlite3.connect(database)) as db, db:
            db.execute("INSERT INTO messages SELECT * FROM messages WHERE id = 'typed'")
        self.assertEqual(findings("call-3"), [])
        self.assertEqual([row["id"] for row in sidecar_support._query_stored_findings(database, "root")], ["one"])
        self.assertEqual(sidecar_support._query_visual_artifact_ids(database, "root"), ["image-1"])
        self.assertEqual(sidecar_support._query_worker_jobs(database, "root"), [{
            "id": "job-1", "parent_session_id": "root", "child_session_id": "leg", "status": "done",
        }])

    def test_full_runner_preserves_distinct_worker_and_friction_receipts_across_slot_modes(self):
        available = full_runner.select_gb06_runs()
        modes = ("finding", "verdict", "worker", "surface")
        runs = [
            next(unit for unit in available if unit.exec_spec.mode == mode and
                 (mode != "worker" or unit.exec_spec.worker_scope_mode == "write"))
            for mode in modes
        ]
        matching_finding_runs = [u for u in available if u.spec.selector == runs[0].spec.selector]
        runs = matching_finding_runs + runs[1:]
        out = self.root / "run"
        launched = []
        selected_modes = []

        def engine(binary, **options):
            sidecar = MagicMock()
            sidecar.provenance.platform = "darwin"
            sidecar.build_run_manifest.return_value.to_dict.return_value = {"engine_sha256": options["expected_sha256"]}
            sidecar.__enter__.return_value.create_project.return_value = {"id": "project"}
            launched.append(sidecar)
            return sidecar

        def run_slot(_client, *, unit, project_id, **options):
            mode = unit.exec_spec.mode
            self.assertEqual(project_id, "project")
            selected_modes.append(mode)
            if mode == "surface":
                raise TimeoutError
            return {
                "session_id": "root", "passed": True, "d10_delta": {"friction_units": 2},
                "worker_report_refusals": 3 if mode == "worker" else None,
                "observed_codes": ["FINDING_UNGROUNDED"] if unit == matching_finding_runs[-1] else [],
            }

        run_names = {mode: "_run_" + mode + "_slot" for mode in modes}
        with ExitStack() as fixtures:
            fixtures.enter_context(patch.object(full_runner, "select_gb06_runs", return_value=runs))
            seed = fixtures.enter_context(patch.object(full_runner, "_init_git_workspace"))
            fixtures.enter_context(patch.object(full_runner, "IsolatedSidecarProcess", side_effect=engine))
            for function in run_names.values():
                fixtures.enter_context(patch.object(full_runner, function, side_effect=run_slot))
            result = full_runner.run_gb06_full_sidecar(
                engine_bin="fixture-engine", product_root=str(self.root), expected_engine_sha256="fixture-sha",
                out_dir=out, run_id="fixture-run", trace_friction=False,
            )

        self.assertEqual(selected_modes, ["finding"] * 3 + ["verdict", "worker", "surface"])
        self.assertEqual(result["platform"], "macos")
        self.assertEqual(result["run_count"], len(runs))
        self.assertEqual(result["failed_count"], 1)
        self.assertEqual(result["wording_invariance_failures"], 1)
        self.assertFalse(seed.call_args_list[-2].kwargs["init_git"])
        for sidecar in launched:
            sidecar.__exit__.assert_called_once()
        worker = next(row for row in result["slots"] if row["mode"] == "worker")
        self.assertEqual(worker["d10_delta"]["friction_units"], 2)
        self.assertEqual(worker["worker_report_refusals"], 3)
        artifact = json.loads(Path(worker["artifact_path"]).read_text())
        self.assertEqual(artifact["worker_report_refusals"], 3)
        records = [json.loads(line) for line in (out / "gb06-sidecar-divergences.jsonl").read_text().splitlines()]
        self.assertEqual([record["kind"] for record in records], ["slot_divergence", "d5_wording_invariance_divergence"])
        self.assertEqual(json.loads((out / "gb06-sidecar-summary.json").read_text()), json.loads(json.dumps(result)))
