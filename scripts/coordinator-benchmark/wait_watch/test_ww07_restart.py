"""Controls for WW07 restart ownership, calendar and budget receipts."""

from contextlib import closing, redirect_stdout
import io
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch
from urllib.error import HTTPError

from wait_watch import suite_ww07 as ww
from wait_watch.observers import canonical_sha256


class TestRestartableSidecar(unittest.TestCase):
    def test_restart_keeps_the_profile_and_checkpoints_the_closed_process(self) -> None:
        first = Mock(pid=101)
        second = Mock(pid=202)
        first.poll.return_value = None
        second.poll.return_value = None
        first.wait.side_effect = [subprocess.TimeoutExpired("engine", 20), 0]
        transient = True
        requests = []

        def open_request(req):
            nonlocal transient
            path = req.selector
            requests.append((req.get_method(), path, req.headers["Authorization"], req.data))
            if path == "/health" and transient:
                transient = False
                raise OSError("startup in progress")
            if path in ("/missing", "/error"):
                data = b'{"code":"NOT_FOUND"}' if path == "/missing" else b"gateway error"
                raise HTTPError(req.full_url, 404 if path == "/missing" else 503, "", {}, io.BytesIO(data))
            response = io.BytesIO(b'{"ok":true}' if path != "/empty" else b"")
            response.status = 200
            return response

        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(ww.subprocess, "Popen", side_effect=[first, second]) as popen, \
                patch.object(ww, "checkpoint_closed_store") as checkpoint, \
                patch.object(ww, "open_request", side_effect=open_request), \
                patch.object(ww.time, "sleep"):
            profile = Path(tmp) / "profile"
            app = ww.RestartableSidecar(profile, Path("engine"))
            first_token = app.token
            try:
                app.ready()
                self.assertEqual(app.request("/empty"), None)
                self.assertIsNone(app.request("/missing", missing=True))
                with self.assertRaisesRegex(RuntimeError, "HTTP 404 GET /missing"):
                    app.request("/missing")
                with self.assertRaisesRegex(RuntimeError, "HTTP 503 PATCH /error"):
                    app.request("/error", {"revision": 2}, method="PATCH")
                db = profile / "config" / "store.db"
                with closing(sqlite3.connect(db)) as connection, connection:
                    connection.execute("CREATE TABLE marker (value TEXT)")
                app.restart(timeout_s=5)
                checkpoint.assert_called_once_with(db, first)
                self.assertEqual(app.token, first_token)
                self.assertEqual(app.restart_count, 1)
                self.assertEqual(popen.call_args_list[0].args, popen.call_args_list[1].args)
                self.assertEqual(popen.call_args.kwargs["env"]["LYCAON_CONFIG_DIR"], str(profile / "config"))
                owner = json.loads((profile / "ownership.json").read_text())
                self.assertEqual(owner, {"pid": 202, "port": app.port, "restarts": 1})
                self.assertTrue(popen.call_args_list[0].kwargs["stdout"].closed)
                first.terminate.assert_called_once()
                first.kill.assert_called_once()
                self.assertEqual(len([r for r in requests if r[1] == "/harness/llm/auto"]), 2)
                self.assertTrue(all(r[2] == "Bearer " + first_token for r in requests))
                lines = profile / "events"
                lines.write_text("\n".join(str(i) for i in range(30)))
                with patch.object(ww.StorageObserver, "snapshot", side_effect=OSError("diagnostic error")):
                    diagnostic = app.dump_diagnostics("session", lines)
                self.assertEqual(diagnostic["sse_tail"], [str(i) for i in range(10, 30)])
                self.assertEqual(diagnostic["storage_error"], "diagnostic error")
                with self.assertRaisesRegex(RuntimeError, "timed out"):
                    app.wait_for(lambda: None, "never", timeout=-1)
                second.poll.return_value = 2
                with self.assertRaisesRegex(RuntimeError, "exited during dead"):
                    app.wait_for(lambda: None, "dead")
            finally:
                app.close()
            self.assertTrue(popen.call_args.kwargs["stdout"].closed)

    def test_launch_failure_closes_the_owned_log(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(ww.subprocess, "Popen", side_effect=FileNotFoundError("engine")) as popen:
            with self.assertRaisesRegex(FileNotFoundError, "engine"):
                ww.RestartableSidecar(Path(tmp), Path("missing"))
            self.assertTrue(popen.call_args.kwargs["stdout"].closed)


class TestWw07RestartReceipts(unittest.TestCase):
    def setUp(self) -> None:
        self.enterContext(patch.object(ww, "choose_watch_model"))

    def test_kept_draft_owner_matches_the_persisted_watch_after_restart(self) -> None:
        for stored_owner in ("owner", "another-person"):
            with self.subTest(stored_owner=stored_owner), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "app" / "config").mkdir(parents=True)
                with closing(sqlite3.connect(root / "app" / "config" / "store.db")) as db, db:
                    db.executescript("""
                        CREATE TABLE watch_registrations (watch_id TEXT, created_at TEXT, owner_kind TEXT, owner_person_id TEXT);
                        CREATE TABLE standing_watch_settings (watch_id TEXT);
                        CREATE TABLE watch_runs (watch_id TEXT, created_at TEXT);
                    """)
                    db.execute("INSERT INTO watch_registrations VALUES ('kept', 'now', 'person', ?)", (stored_owner,))
                app = Mock(restart_count=1, url="http://127.0.0.1:1", token="fixture")
                app.request.side_effect = [
                    {"accepted": True},
                    {"receipt": {"terminal_outcome": "dismissed"}},
                    {"terminal_outcome": "dismissed"},
                    {"state": "live"},
                    {"standing_watch": {"watch_id": "kept", "owner_person_id": "owner", "state": "enabled"}},
                ]
                driver = Mock()
                driver.propose_standing_watch.side_effect = [
                    {"handle": "discard", "standing_draft": True}, {"handle": "retain", "standing_draft": True},
                ]
                observer = Mock()
                with patch.object(ww, "RestartableSidecar", return_value=app), \
                        patch.object(ww, "WaitWatchDriver", return_value=driver), \
                        patch.object(ww, "SSECollector", return_value=observer), \
                        patch.object(ww, "create_isolated_session", return_value=("session", "project", None, None)):
                    bundle = ww.run_c23_draft_sidecar_restart(root, Path("engine"), timeout_s=4)
                self.assertEqual(bundle["status"], "passed" if stored_owner == "owner" else "failed")
                self.assertEqual(bundle["checks"]["sqlite_owner_matches"], stored_owner == "owner")
                self.assertTrue(bundle["checks"]["dismissal_survived_restart"])
                self.assertEqual(app.request.call_args_list[1].args[0], "/v1/sessions/session/watches/discard/cancel")
                self.assertEqual(app.request.call_args_list[-1].args[0], "/v1/sessions/session/watches/retain/keep")
                observer.close.assert_called_once()
                app.restart.assert_called_once()
                app.close.assert_called_once()

    def test_calendar_schedule_uses_the_durable_settings_and_records_a_restart_failure(self) -> None:
        settings = {"watch_id": "calendar", "state": "enabled", "time_zone": "America/New_York",
                    "next_run_at": "2026-12-01T14:00:00Z", "condition_summary": "Weekdays at 09:00"}
        for defect in (None, "changed schedule", "restart failed"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "app" / "config").mkdir(parents=True)
                with closing(sqlite3.connect(root / "app" / "config" / "store.db")) as db, db:
                    db.executescript("""
                        CREATE TABLE watch_registrations (watch_id TEXT, created_at TEXT);
                        CREATE TABLE standing_watch_settings (watch_id TEXT, time_zone TEXT);
                        CREATE TABLE watch_runs (watch_id TEXT, created_at TEXT);
                        INSERT INTO standing_watch_settings VALUES ('calendar', 'America/New_York');
                    """)
                app = Mock(restart_count=1)
                if defect == "restart failed":
                    app.restart.side_effect = RuntimeError("failed before second boot")
                after = {**settings, "next_run_at": "a different time"} if defect == "changed schedule" else settings
                app.request.side_effect = [{"id": "project"}, settings, {"standing_watch": after}]
                with patch.object(ww, "RestartableSidecar", return_value=app):
                    bundle = ww.run_c24_calendar_sidecar_restart(root, Path("engine"), timeout_s=3)
                self.assertEqual(bundle["status"], "passed" if defect is None else "failed")
                self.assertEqual(bundle["sha256_digests"]["bundle_payload"], canonical_sha256(bundle["checks"]))
                self.assertEqual(bundle["observers"]["den"]["status"], "not_run")
                app.close.assert_called_once()
                if defect == "restart failed":
                    self.assertIn("failed before second boot", bundle["error"])
                else:
                    self.assertEqual(bundle["checks"]["calendar_survived_restart"], defect is None)
                    self.assertTrue(bundle["checks"]["sqlite_calendar_persisted"])

    def test_budget_resume_requires_an_observed_empty_run_list_and_persists_failed_cli_receipt(self) -> None:
        for run_response in ({"runs": []}, {}, {"runs": [{"id": "catch-up"}]}):
            with self.subTest(run_response=run_response), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                engine = root / "engine"
                cap = {"daily_run_cap": 3, "run_spend_limit_nano_usd": 1_500_000_000}
                app = Mock(restart_count=1)
                app.request.side_effect = [
                    {"id": "project"},
                    {"watch_id": "watch", "state": "enabled", "revision": 1, **cap},
                    {"state": "paused", "revision": 2},
                    {"standing_watch": {"state": "paused", "revision": 2, **cap}},
                    {"state": "enabled", "revision": 3},
                    run_response,
                ]
                slot = "C26-lifecycle-budget-sidecar-restart"
                with patch.object(ww, "RestartableSidecar", return_value=app), \
                        patch.object(ww, "resolve_engine_binary", return_value=(engine, {"identity": "fixture"})), \
                        redirect_stdout(io.StringIO()):
                    status = ww.main(["--out", str(root), "--engine", str(engine), "--slots", slot, "--timeout", "4"])
                observed = run_response == {"runs": []}
                self.assertEqual(status, 0 if observed else 1)
                summary = json.loads((root / "ww07-summary.json").read_text())
                self.assertEqual(summary["all_passed"], observed)
                self.assertEqual(summary["engine_meta"], {"identity": "fixture"})
                receipt = json.loads(Path(summary["slots"][0]["evidence_path"]).read_text())
                self.assertTrue(receipt["checks"]["spend_budget_survived_restart"])
                self.assertEqual(receipt["checks"]["resume_no_catchup"], observed)
                self.assertEqual(app.request.call_args_list[2].args[1], {"revision": 1})
                self.assertEqual(app.request.call_args_list[4].args[1], {"revision": 2})
                app.restart.assert_called_once_with(timeout_s=4.0)
                app.close.assert_called_once()

    def test_c25_dispatch_accepts_only_declared_dispatched_watch_run_statuses(self) -> None:
        for run_status, expected in [
            ("queued", True),
            ("running", True),
            ("completed", True),
            ("waiting_for_owner", False),
            ("pending", False),
            ("failed", False),
            ("canceled", False),
            ("fenced", False),
        ]:
            with self.subTest(run_status=run_status), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "app" / "config").mkdir(parents=True)
                with closing(sqlite3.connect(root / "app" / "config" / "store.db")) as db, db:
                    db.executescript("""
                        CREATE TABLE watch_registrations (watch_id TEXT, created_at TEXT, owner_kind TEXT, owner_person_id TEXT);
                        CREATE TABLE standing_watch_settings (watch_id TEXT);
                        CREATE TABLE watch_runs (watch_id TEXT, created_at TEXT);
                    """)
                    db.execute("INSERT INTO watch_registrations VALUES ('watch-1', 'now', 'person', 'owner')")
                    db.execute("INSERT INTO watch_runs VALUES ('watch-1', 'now')")
                app = Mock(restart_count=1, url="http://127.0.0.1:1", token="fixture")
                app.request.side_effect = [
                    {"accepted": True},
                    {"standing_watch": {"watch_id": "watch-1", "state": "enabled", "revision": 1}},
                    {"run_id": "run-1", "session_id": "run-sess-1", "status": run_status},
                    {"runs": [{"run_id": "run-1", "session_id": "run-sess-1", "status": run_status}]},
                ]
                driver = Mock()
                driver.propose_standing_watch.return_value = {"handle": "draft-1", "standing_draft": True}
                observer = Mock()
                with patch.object(ww, "RestartableSidecar", return_value=app), \
                        patch.object(ww, "WaitWatchDriver", return_value=driver), \
                        patch.object(ww, "SSECollector", return_value=observer), \
                        patch.object(ww, "create_isolated_session", return_value=("session", "project", None, None)):
                    bundle = ww.run_c25_sidecar_dispatch_restart(root, Path("engine"), timeout_s=4)
                self.assertIs(bundle["checks"]["run_dispatched"], expected)
                self.assertEqual(bundle["status"], "passed" if expected else "failed")
                app.restart.assert_called_once()
                app.close.assert_called_once()
