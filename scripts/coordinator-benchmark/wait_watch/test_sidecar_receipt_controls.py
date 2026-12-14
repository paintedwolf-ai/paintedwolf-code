"""Exercise Wait/Watch receipt oracles without launching native sidecars."""

from contextlib import closing, redirect_stderr
import io
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from wait_watch import suite_ww04, suite_ww05, suite_ww06, suite_ww07, suite_ww08
from wait_watch.barriers import BarrierTimeoutError


class CommandHandoffControls(unittest.TestCase):
    def test_shell_status_and_background_handles_need_independent_receipts(self):
        for fast_reply, qualified in (
            ({"status": 0, "stdout": "pid=42\n"}, True),
            ({"status": 7, "stdout": "pid=42\n"}, False),
            ({"stdout": "pid=42\n"}, False),
        ):
            with self.subTest(reply=fast_reply), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                app = Mock(process=None)
                app.request.return_value = {}
                sidecar = Mock()
                background_jobs = [{"handle": "bg-one"}, {"handle": "bg-two"}]
                sidecar.call_command.side_effect = (
                    ("quoted", {"content": {"status": 0, "stdout": "quoted & literal\n"}}, ""),
                    ("fast", {"content": {**fast_reply, "background_jobs": [{"handle": "bg-fast"}]}}, "bg-fast"),
                    ("two", {"content": {"status": 0, "background_jobs": background_jobs}}, "bg-one"),
                )
                sidecar.call_wait.return_value = ("wait", {}, {"status": "settled"})
                sidecar.await_pending.return_value = {"messages": [{"content": "bg-one and bg-two completed"}]}
                with patch.object(suite_ww04, "_make_wait_watch_app_factory", return_value=lambda _: app), \
                        patch.object(suite_ww04, "SSECollector"), \
                        patch.object(suite_ww04, "create_isolated_session", return_value=("sid", "pid", "", "")), \
                        patch.object(suite_ww04, "WaitWatchDriver", return_value=sidecar):
                    bundle = suite_ww04.run_slot_c12(root, engine_bin=None, seed=1, timeout_s=1)

                sidecar.call_wait.assert_called_once_with(
                    [{"kind": "process_done", "handles": ["bg-one", "bg-two"]}],
                    until_complete=True, timeout_ms=1000, reason="WW04 C12 wait for bg group",
                )
                self.assertTrue(bundle["checks"]["quoted_ampersand_stays_foreground"])
                self.assertTrue(bundle["checks"]["two_bg_jobs_launched"])
                self.assertEqual(bundle["checks"]["shell_status_separate_from_delivery"], qualified)
                self.assertEqual(bundle["verdict"], "pass" if qualified else "fail")
                app.close.assert_called_once_with(cleanup=False)
                artifact = root / bundle["case_id"] / "evidence-bundle.json"
                self.assertEqual(json.loads(artifact.read_text()), bundle)


class WatchStorageControls(unittest.TestCase):
    def test_file_attribution_uses_the_selected_root_and_parses_only_matching_receipts(self):
        project = Path("/fixture/second")
        app = Mock()
        app.request.return_value = {"projects": [{"id": "p", "roots": [
            {"id": "r1", "path": "/fixture/first", "label": "@wrong"},
            {"id": "r2", "path": str(project), "label": "@selected"},
        ]}]}
        self.assertEqual(suite_ww05._resolve_root_label(app, "p", "r2", project), "selected")
        self.assertEqual(suite_ww05._resolve_root_label(app, "p", "", project), "selected")
        self.assertEqual(suite_ww05._resolve_root_label(app, "p", "missing", project), "missing")
        evidence = {"kind": "file_change", "path": "note.txt"}
        snapshot = {"tables": {"watch_matches": [
            {"watch_id": "other", "evidence_json": json.dumps(evidence)},
            {"watch_id": "watch", "evidence_json": json.dumps(evidence)},
            {"watch_id": "watch", "evidence_json": "invalid"},
            None,
        ]}}
        rows = suite_ww05._parse_watch_match_rows(snapshot, "watch")
        self.assertEqual([row["evidence"] for row in rows], [evidence, {}])

    def test_stop_fence_requires_terminal_history_only_for_the_selected_session(self):
        with tempfile.TemporaryDirectory() as temp:
            app = Mock(directory=Path(temp))
            with self.assertRaises(BarrierTimeoutError) as error:
                suite_ww06._wait_session_idle(
                    app, "sid", phase="stop.idle", timeout_s=0.01, dump_state=lambda: {"available": False},
                )
            self.assertEqual(error.exception.to_dict()["diagnostics"], {"available": False})
            app.request.assert_not_called()

            ledger_path(app.directory).parent.mkdir(exist_ok=True)
            with closing(sqlite3.connect(ledger_path(app.directory))) as db:
                db.executescript(
                    "CREATE TABLE prompt_submissions(session_id TEXT, status TEXT, completed_at TEXT);"
                    "INSERT INTO prompt_submissions VALUES('sid', 'running', NULL);"
                    "INSERT INTO prompt_submissions VALUES('other', 'running', NULL);"
                )

                def settle(_path, _reply):
                    db.execute("UPDATE prompt_submissions SET status='complete' WHERE session_id='sid'")
                    db.commit()

                app.request.side_effect = settle
                with patch.object(suite_ww06.smoke_workers, "pending", return_value={"id": "follow-up"}):
                    suite_ww06._wait_session_idle(
                        app, "sid", phase="stop.idle", timeout_s=0.5, dump_state=dict, drain_followups=True,
                    )
                app.request.assert_called_once_with(
                    "/harness/llm/respond", {"id": "follow-up", "content": "Acknowledged."},
                )
                # A completion timestamp on a sibling cannot hide unresolved work.
                db.execute("INSERT INTO prompt_submissions VALUES('sid', ?, 'stamp')", ("queued",))
                for state in ("queued", "running", "unknown", None):
                    with self.subTest(state=state):
                        db.execute("UPDATE prompt_submissions SET status=? WHERE completed_at IS NOT NULL", (state,))
                        db.commit()
                        with self.assertRaises(BarrierTimeoutError):
                            suite_ww06._wait_session_idle(
                                app, "sid", phase="stop.idle", timeout_s=0.01, dump_state=dict,
                            )
                db.execute("UPDATE prompt_submissions SET status='interrupted' WHERE completed_at IS NOT NULL")
                db.commit()
                suite_ww06._wait_session_idle(app, "sid", phase="stop.idle", timeout_s=0.5, dump_state=dict)
                untouched = db.execute("SELECT status FROM prompt_submissions WHERE session_id='other'").fetchone()
                self.assertEqual(untouched, ("running",))

    def test_cold_restart_delivery_accepts_coalescing_and_requires_the_explicit_match_once(self):
        row = {"delivery_id": "receipt", "watch_ids_json": '["derived", "explicit"]'}
        for match_ids, qualified in (
            (["derived-match", "explicit-match"], True),
            (["derived-match"], False),
            (["explicit-match", "explicit-match"], False),
        ):
            with self.subTest(match_ids=match_ids):
                checks, errors = {}, []
                delivery = {**row, "match_ids_json": json.dumps(match_ids)}
                suite_ww06._check_cold_restart_delivery(
                    [delivery], "receipt", "explicit", "explicit-match", checks, errors,
                )
                self.assertEqual(checks["committed_delivery_count"], 1)
                self.assertTrue(checks["receipt_correlated_to_sqlite_delivery"])
                self.assertEqual(checks["sqlite_delivery_contains_match"], qualified)
                self.assertEqual(not errors, qualified)

    def test_standing_watch_audit_scopes_rows_and_orders_restarted_runs(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "store.db"
            with closing(sqlite3.connect(path)) as db:
                db.executescript(
                    "CREATE TABLE watch_registrations(watch_id TEXT, created_at TEXT);"
                    "INSERT INTO watch_registrations VALUES('w2', '2026-02-02'), ('w1', '2026-01-01');"
                    "CREATE TABLE standing_watch_settings(watch_id TEXT, status TEXT);"
                    "INSERT INTO standing_watch_settings VALUES('w2', 'disabled'), ('w1', 'enabled');"
                    "CREATE TABLE watch_runs(watch_id TEXT, created_at TEXT);"
                    "INSERT INTO watch_runs VALUES('w1', '2026-03-02'), ('w2', '2026-02-01'), ('w1', '2026-01-02');"
                )
            only = suite_ww07._query_standing_rows(path, "w1")
            self.assertEqual([row["created_at"] for row in only["watch_runs"]], ["2026-01-02", "2026-03-02"])
            self.assertEqual(only["standing_watch_settings"], [{"watch_id": "w1", "status": "enabled"}])
            all_rows = suite_ww07._query_standing_rows(path)
            self.assertEqual([row["watch_id"] for row in all_rows["watch_registrations"]], ["w1", "w2"])


class SelectionAndBudgetControls(unittest.TestCase):
    def test_sidecar_selection_refuses_duplicate_work_before_creating_receipts(self):
        with tempfile.TemporaryDirectory() as temp, redirect_stderr(io.StringIO()):
            for suite, slot, selection in (
                (suite_ww05, suite_ww05.WW05_SLOTS[0], lambda s: ["--slot", s, "--slot", s]),
                (suite_ww06, suite_ww06.WW06_SIDECAR_SLOTS[0], lambda s: ["--slot", s, "--slot", s]),
                (suite_ww07, suite_ww07.ALL_SLOTS[0], lambda s: ["--slots", s, s]),
            ):
                with self.subTest(suite=suite.__name__):
                    out = Path(temp) / "receipts"
                    with self.assertRaises(SystemExit) as error:
                        suite.main(["--engine", "unused", "--out", str(out), *selection(slot)])
                    self.assertEqual(error.exception.code, 2)
                    self.assertFalse(out.exists())
            with self.assertRaisesRegex(ValueError, "select at least one"):
                suite_ww06.run_suite(engine=None, out_dir=out, slots=())
            self.assertFalse(out.exists())

    def test_rendered_budget_uses_shipped_caps_and_refuses_an_incomplete_policy(self):
        policy = suite_ww08._parse_prompt_budgets()
        self.assertEqual(policy["effective_ceilings"]["coordinator_tripartite"], 45000)
        self.assertEqual(policy["effective_ceilings"]["max_prompt_request_bytes"], 4194304)
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "broken.yaml"
            path.write_text("sizes: {limits: {}}", encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "invalid prompt budget policy"):
                suite_ww08._parse_prompt_budgets(path)

        message = "Use the session watch and preserve each independently documented receipt. " * 2 + "é"
        request = {
            "messages": [{"role": "system", "content": message}, {"role": "developer", "content": message},
                         {"role": "user", "content": "é"}],
            "tools": ["watch"],
            "tool_schemas": [{"name": "watch", "schema": {"description": "é"}}],
        }
        measurement = suite_ww08._measure_pending_payload(request)
        self.assertEqual(measurement["system_prompt_bytes"], 2 * len(message.encode("utf-8")))
        self.assertEqual(measurement["non_system_messages_bytes"], 2)
        self.assertEqual(measurement["redundant_reminder_count"], 1)
        self.assertGreater(measurement["watch_schema_bytes"], 0)
        self.assertEqual(measurement["watch_control_schema_bytes"], 0)
