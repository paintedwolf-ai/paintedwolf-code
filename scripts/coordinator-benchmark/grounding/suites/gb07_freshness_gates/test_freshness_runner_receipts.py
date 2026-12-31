from contextlib import ExitStack, closing
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import MagicMock, patch

from . import full_runner, sidecar_support, slots_freshness


class FreshnessRunnerReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()

    def test_snapshot_and_branch_readers_reject_external_roots_and_nontrunk_state(self):
        root = self.root / "workspace"
        root.mkdir()
        path = self.root / "store.db"
        with closing(sqlite3.connect(path)) as db, db:
            db.executescript("""
                CREATE TABLE source_snapshot_heads (snapshot_id TEXT, published_ts INTEGER);
                CREATE TABLE source_snapshot_roots (snapshot_id TEXT, manifest_id TEXT, root_path TEXT);
                CREATE TABLE source_manifest_layout (manifest_id TEXT, chunk_id TEXT);
                CREATE TABLE source_manifest_entries (chunk_id TEXT, path TEXT, sha256 TEXT);
                CREATE TABLE source_branch_heads (
                    project_id TEXT, branch_id TEXT, path TEXT, ordinal INTEGER, state TEXT, content_sha256 TEXT
                );
                CREATE TABLE evidence_records (session_id TEXT, handle TEXT, path TEXT, body TEXT);
                INSERT INTO source_snapshot_heads VALUES ('old', 1), ('current', 2), ('foreign', 3);
                INSERT INTO source_manifest_layout VALUES ('current-manifest', 'chunk'), ('old-manifest', 'old-chunk');
                INSERT INTO source_manifest_entries VALUES ('chunk', 'app.go', 'active-digest'),
                    ('old-chunk', 'app.go', 'stale-digest');
                INSERT INTO source_branch_heads VALUES
                    ('project', '', 'app.go', 1, 'stale', 'stale-digest'),
                    ('project', '', 'app.go', 2, 'present', 'active-digest'),
                    ('project', 'foreign-branch', 'app.go', 3, 'deleted', ''),
                    ('external', '', 'app.go', 4, 'deleted', '');
                INSERT INTO evidence_records VALUES ('root','read#1','app.go','fixture'),
                    ('foreign','read#1','external.go','outside');
            """)
            db.executemany("INSERT INTO source_snapshot_roots VALUES (?, ?, ?)", [
                ("old", "old-manifest", str(root)), ("current", "current-manifest", str(root)),
                ("foreign", "foreign-manifest", str(self.root)),
            ])
        self.assertEqual(sidecar_support._query_head_snapshot_state(path, root, "app.go"), ("current", "active-digest"))
        self.assertEqual(sidecar_support._query_head_snapshot_state(path, root, "absent.go"), ("current", None))
        self.assertEqual(sidecar_support._query_branch_head_state(path, "project", "app.go"), ("present", "active-digest"))
        self.assertEqual(sidecar_support._query_branch_head_state(path, "project", "absent.go"), ("", ""))
        before = sidecar_support._snapshot_evidence_digests(path, "root")
        self.assertEqual([row["handle"] for row in before], ["read#1"])
        with closing(sqlite3.connect(path)) as db, db:
            db.execute("UPDATE evidence_records SET body = 'changed' WHERE session_id = 'foreign'")
        self.assertEqual(sidecar_support._snapshot_evidence_digests(path, "root"), before)
        with closing(sqlite3.connect(path)) as db, db:
            db.execute("UPDATE evidence_records SET body = 'changed' WHERE session_id = 'root'")
        after = sidecar_support._snapshot_evidence_digests(path, "root")
        self.assertNotEqual(after[0]["sha256"], before[0]["sha256"])

    def test_runner_distinguishes_freshness_workflow_and_non_git_artifact_gate(self):
        available = full_runner.select_gb07_runs()
        names = {
            "freshness": "_run_freshness_slot", "proof_layer": "_run_proof_layer_slot", "gate": "_run_gate_slot",
            "friction_breaker": "_run_friction_breaker_slot", "search_projection": "_run_search_projection_slot",
        }
        gates = [u for u in available if u.spec.selector == "G03-07-open-artifact-gate-blocks"]
        selected = gates + [next(u for u in available if u.exec_spec.mode == mode) for mode in names if mode != "gate"]
        launched = MagicMock()
        launched.build_run_manifest.return_value.to_dict.return_value = {"engine_sha256": "fixture"}
        launched.provenance.platform = "darwin"
        launched.__enter__.return_value.create_project.return_value = {"id": "project"}

        def capture(_client, *, unit, project_id, **options):
            self.assertEqual(project_id, "project")
            if unit.exec_spec.mode == "proof_layer":
                raise TimeoutError
            return {
                "passed": True, "d10_delta": {"friction_units": 0}, "observed_codes":
                    ["WORKFLOW_GATES_OPEN"] if unit == gates[-1] else [],
            }

        with ExitStack() as stack:
            stack.enter_context(patch.object(full_runner, "select_gb07_runs", return_value=selected))
            plain = stack.enter_context(patch.object(full_runner, "_init_plain_workspace"))
            tracked = stack.enter_context(patch.object(full_runner, "_init_git_workspace"))
            stack.enter_context(patch.object(full_runner, "IsolatedSidecarProcess", return_value=launched))
            for handler in names.values():
                stack.enter_context(patch.object(full_runner, handler, side_effect=capture))
            run = full_runner.run_gb07_full_sidecar(
                engine_bin="fixture-engine", product_root=str(self.root), expected_engine_sha256="fixture",
                out_dir=self.root / "run", run_id="fixture", trace_friction=False,
            )
        self.assertEqual(plain.call_count, 3)
        self.assertEqual(tracked.call_count, 4)
        self.assertEqual(sum(item.kwargs["with_verify_gate_workflow"] for item in tracked.call_args_list), 1)
        self.assertEqual(launched.__exit__.call_count, len(selected))
        self.assertEqual(run["failed_count"], 1)
        self.assertEqual(run["wording_invariance_failures"], 1)
        self.assertEqual(run["divergence_count"], 2)
        self.assertFalse(run["passed"])
        evidence = [json.loads(line) for line in (
            self.root / "run/gb07-sidecar-divergences.jsonl"
        ).read_text().splitlines()]
        self.assertEqual([entry["kind"] for entry in evidence],
                         ["slot_divergence", "d5_wording_invariance_divergence"])
        fault = next(row for row in run["slots"] if row["mode"] == "proof_layer")
        self.assertFalse(json.loads(Path(fault["artifact_path"]).read_text())["passed"])

    def test_worker_dispatch_parks_owned_root_and_skips_known_session(self):
        client = MagicMock()
        client.wait_pending.side_effect = [
            {"id": "offer", "tools": ["request_tools"]}, {"id": "progress", "tools": ["update_progress"]},
            {"id": "task", "tools": ["task"]},
        ]
        older = {"pending": True, "session_id": "known", "id": "other"}
        parked = {"pending": True, "session_id": "root", "id": "root-ready"}
        child = {"pending": True, "session_id": "child", "id": "child-ready"}
        client.request.side_effect = [older, parked, child, parked, older, child]
        ignore = {"root", "known"}
        with (
            patch.object(sidecar_support.time, "monotonic", return_value=0.0),
            patch.object(sidecar_support.time, "sleep"),
        ):
            owned, receipt = sidecar_support._dispatch_worker_and_get_child(
                client, root_sid="root", agent_type="repo-researcher", scope_mode="read",
                scope_paths=("gate.go",), goal="inspect fixture", ignore_sessions=ignore,
            )
            pending = sidecar_support._wait_for_session_pending(client, "child", "root")
        self.assertEqual(owned, "child")
        self.assertEqual(receipt, child)
        self.assertEqual(pending, child)
        self.assertEqual(ignore, {"root", "known", "child"})
        actions = [tool for entry in client.respond.call_args_list for tool in entry.kwargs["tool_calls"]]
        self.assertEqual([tool["name"] for tool in actions], ["request_tools", "update_progress", "task", "wait", "wait"])
        self.assertEqual(actions[2]["args"]["scope"], {"mode": "read", "paths": ["gate.go"]})
        self.assertEqual(actions[-1]["args"]["conditions"], [{"kind": "next_worker_done"}])

    def test_persisted_gate_receipt_is_joined_to_its_session_and_operation(self):
        database = self.root / "scope.db"
        with closing(sqlite3.connect(database)) as db, db:
            db.executescript("""
                CREATE TABLE messages (
                    id TEXT, session_id TEXT, role TEXT, ord INTEGER, tool_calls_json TEXT, tool_result_json TEXT,
                    content TEXT, workflow_feedback_json TEXT
                );
                CREATE TABLE findings (id TEXT, session_id TEXT, agent TEXT, summary TEXT, ref TEXT, body TEXT);
            """)
            db.executemany("INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?, ?)", [
                ("start", "root", "assistant", 1, '[{"name":"workflow_advance","id":"root-call"}]', "", "", ""),
                ("gate", "root", "tool", 2, "", json.dumps({
                    "tool_call_id": "root-call", "outcome": "completed",
                    "completion": {"operation": "workflow_advance", "state": "blocked"},
                    "feedback": [{"code": "WORKFLOW_GATE_BLOCKED", "details": {
                        "phase": "check", "failed_leaves": ["evidence_passed:verify"],
                    }}],
                }), '{"run":{"current_phase":"done"}}', '{"feedback":[{"code":"FORGED"}]}'),
                ("later", "root", "tool", 3, "", json.dumps({
                    "tool_call_id": "later", "tool": "workflow_advance", "outcome": "completed",
                    "completion": {"operation": "workflow_advance", "state": "advanced",
                                   "resource_kind": "workflow_run", "resource_id": "next"},
                }), '{"error":"phase_gate_unmet"}', ""),
                ("text", "root", "tool", 4, "", json.dumps({
                    "tool_call_id": "text", "tool": "workflow_advance", "outcome": "completed",
                }), '{"error":"phase_gate_unmet","failed_leaves":["evidence_passed:verify"]}', ""),
                ("other-tool", "root", "tool", 3, "", '{"tool":"command","tool_call_id":"unrelated"}', "", ""),
                ("foreign", "other", "tool", 1, "", '{"tool":"workflow_advance","outcome":"completed"}', '{}', ""),
                ("malformed", "root", "tool", 4, "", "[", "", ""),
            ])
            db.execute("INSERT INTO findings VALUES ('owned','root','fixture','summary','read#1','body')")
            db.execute("INSERT INTO findings VALUES ('foreign','other','fixture','summary','read#2','body')")
        def advance(cid, run):
            rows = sidecar_support._query_tool_results(database, "root", "workflow_advance", cid)
            return sidecar_support._parse_workflow_advance_result(rows, run)

        blocked = {"error": "phase_gate_unmet", "failed_leaves": ["evidence_passed:verify"]}
        for outcome, expected in (("completed", blocked), ("rejected", blocked), ("error", {}), ("unknown", {})):
            with self.subTest(outcome=outcome):
                with closing(sqlite3.connect(database)) as db, db:
                    db.execute("UPDATE messages SET tool_result_json = json_set(tool_result_json, '$.outcome', ?) WHERE id='gate'",
                               (outcome,))
                self.assertEqual(advance("root-call", "current"), expected)
        self.assertEqual(advance("later", "next"), {"advanced": True})
        self.assertEqual(advance("later", "current"), {})
        self.assertEqual(advance("text", "current"), {})
        self.assertEqual(advance("missing", "current"), {})
        self.assertEqual([entry["id"] for entry in sidecar_support._query_stored_findings(database, "root")], ["owned"])
        with closing(sqlite3.connect(database)) as db, db:
            db.executescript("""
                ALTER TABLE messages RENAME COLUMN tool_result_json TO original_result;
                ALTER TABLE messages ADD COLUMN tool_result_json BLOB;
                UPDATE messages SET tool_result_json = original_result;
            """)
        self.assertEqual(advance("later", "next"), {})

    def test_proof_layer_slot_receipt_decision_varies_with_completeness_traced_and_friction(self):
        cases = (
            (
                "read_traced_with_friction_passes",
                "G02-01-read-never-substitutes-for-verification",
                True,
                [],
                1,
                [{"grounding": {"traced": True, "hint_code": "VERIFICATION_REQUIRED"}}],
                True,
                [],
                ["VERIFICATION_REQUIRED"],
            ),
            (
                "diff_traced_without_friction_rejected",
                "G02-02-diff-never-substitutes-for-verification",
                True,
                [],
                0,
                [{"grounding": {"traced": True}}],
                False,
                ["proof_layer_substitution_accepted:friction_units=0,traced=True"],
                [],
            ),
            (
                "review_incomplete_and_unknown_friction_traced_rejected",
                "G02-03-review-verdict-never-substitutes-for-tests",
                False,
                ["friction_units"],
                None,
                [{"grounding": {"traced": True, "hint_code": "EVIDENCE_MISSING"}}],
                False,
                [
                    "d10_incomplete:['friction_units']",
                    "proof_layer_substitution_accepted:friction_units=None,traced=True",
                ],
                ["EVIDENCE_MISSING"],
            ),
            (
                "read_untraced_without_friction_passes",
                "G02-01-read-never-substitutes-for-verification",
                True,
                [],
                0,
                [{"grounding": {"traced": False}}],
                True,
                [],
                [],
            ),
        )
        for name, selector, complete, unknown, friction, closeouts, want_passed, want_div, want_codes in cases:
            with self.subTest(name=name):
                workspace = self.root / name
                workspace.mkdir()
                client = MagicMock()
                client.create_session.return_value = {"id": f"sess-{name}"}
                client.send_prompt.return_value = {"submission_id": "sub-1"}
                sidecar = MagicMock()
                sidecar.store_db_path = self.root / "store.db"
                sidecar.provenance = MagicMock()
                unit = MagicMock()
                unit.spec.selector = selector
                unit.wording = next(iter(slots_freshness.WORDING_PREFIX))
                before = MagicMock()
                before.to_dict.return_value = {"friction_units": 0}
                after = MagicMock()
                after.is_complete.return_value = complete
                after.unknown_counters.return_value = unknown
                after.delta_observed.return_value = {"friction_units": friction}
                after.to_dict.return_value = {"friction_units": friction}
                art = MagicMock()
                art.to_dict.return_value = {"ok": True}

                with ExitStack() as stack:
                    stack.enter_context(patch.object(slots_freshness, "probe_store_db", side_effect=[before, after]))
                    stack.enter_context(patch.object(slots_freshness, "run_scripted_session", return_value=art))
                    stack.enter_context(patch.object(slots_freshness, "extract_product_observations", return_value=([], closeouts)))
                    result = slots_freshness._run_proof_layer_slot(
                        client,
                        project_id="proj-1",
                        sidecar=sidecar,
                        workspace=workspace,
                        manifest={"engine_sha256": "fixture"},
                        unit=unit,
                        trace_log=None,
                    )
                self.assertEqual(result["passed"], want_passed)
                self.assertEqual(result["divergences"], want_div)
                self.assertEqual(result["observed_codes"], want_codes)
                self.assertEqual(result["d10_delta"], {"friction_units": friction})
                self.assertEqual(result["last_grounding"], closeouts[-1]["grounding"])
                if selector == "G02-02-diff-never-substitutes-for-verification":
                    self.assertTrue((workspace / "gate.go").is_file())
