"""Exercise X02 receipt claims with deliberately wrong post-action observations."""

from contextlib import closing
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import record_rows
from capture_storage import ledger_path
from host_route_stub import host_route
from wea import tb10_history as history
from wea.observers import sha256_bytes


class LandedHistoryChecks(unittest.TestCase):
    def run_history(self, variant, defect=None):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            project = root / "project"
            project.mkdir()
            target = project / history.TARGET
            ledger_path(root).parent.mkdir(exist_ok=True)
            database = ledger_path(root)
            with closing(sqlite3.connect(database)) as connection, connection:
                connection.execute("CREATE TABLE source_versions(id TEXT PRIMARY KEY)")
                connection.execute("INSERT INTO source_versions VALUES ('baseline'), ('landing')")
            prompt = f"TB10 {variant}"
            root_id = "fixture-root"
            base_sha = sha256_bytes(history.BASE.encode())
            landed_sha = sha256_bytes(history.LANDED.encode())
            baseline = {"version_id": "baseline", "root_id": root_id, "content_sha256": base_sha, "file_id": "file"}
            landed = {"version_id": "landing", "root_id": root_id, "content_sha256": landed_sha,
                      "file_id": "file", "cause": "overlay_promote", "operation_id": "landing-op"}
            messages = [{"id": "anchor", "role": "user", "content": prompt}]
            paths = []
            requests = []

            def request(path, body=None):
                return {"messages": messages} if path.endswith("/messages") else {}

            def seed(*args, **kwargs):
                target.write_text(history.BASE)
                return {}, {"outcome": "completed"}, "baseline-prompt"

            def promote(app, session, tool, arguments):
                if record_rows.writes(arguments, "landings"):
                    self.assertEqual(arguments, record_rows.land("worker-result"))
                    target.write_text(history.LANDED)
                return "call", {"outcome": "completed"}, {"id": "promote-request"}

            def endpoint(app, path, body=None, *, method=None):
                path = host_route(method, path)
                paths.append(path)
                if path.endswith("/preview") and target.read_text() == history.LATER:
                    return 200, {"issues": [{"root_id": root_id, "path": history.TARGET, "code": "later_change"}]}
                if path.endswith("/preview"):
                    return 200, {"plan_digest": "digest", "files": [{"root_id": root_id, "path": history.TARGET}]}
                if method == "PUT":
                    self.assertEqual(body["base_sha256"], landed_sha)
                    target.write_text(body["content"])
                    return 200, {}
                if path.endswith("/restore"):
                    self.assertIn("/versions/baseline/", path)
                    self.assertEqual(body["base"], {"state": "content", "sha256": landed_sha})
                    if defect != "no_disk_restore":
                        target.write_text(history.BASE)
                    return 200, {}
                self.assertEqual(body["plan_digest"], "digest")
                if target.read_text() == history.LATER:
                    if defect == "mutated_ledger":
                        with closing(sqlite3.connect(database)) as connection, connection:
                            connection.execute("INSERT INTO source_versions VALUES ('unexpected')")
                    return 409, {"code": "rewind_blocked"}
                target.write_text(history.BASE)
                if defect != "anchor_left_behind":
                    messages.clear()
                return 200, {"restored_paths": [history.TARGET]}

            app = SimpleNamespace(directory=root, request=request)
            with patch.multiple(history, _run_agent_edit_turn=seed, _http_call=endpoint, _send_tool_call=promote,
                                observe_file_versions=lambda *args: (baseline, landed),
                                run_write_worker=lambda *args, **kwargs: {"job_id": "worker", "result_handle": "worker-result"},
                                _wait_pending=lambda *args: {"id": "first-request"},
                                _complete_progress=lambda *args: None, _finish_turn_text=lambda *args: None):
                outcome = history.exercise_landed_history(app, project, "session", "project", root_id, variant,
                                                           prompt, capture=requests.append)
            self.assertEqual([item["id"] for item in requests], ["first-request", "promote-request"])
            return outcome, paths

    def test_actions_are_distinct_and_bound_to_observed_state(self):
        cases = (
            ("X02-v1-rewind-landed-turn", "anchor_left_behind", "anchor_removed", "/rewind"),
            ("X02-v2-restore-pre-landing-version", "no_disk_restore", "bytes_restored", "/restore"),
            ("X02-v3-rewind-blocker-later-contrib", "mutated_ledger", "refused_rewind_unchanged", "/rewind"),
        )
        for variant, defect, check, action in cases:
            with self.subTest(variant=variant):
                normal, paths = self.run_history(variant)
                self.assertTrue(all(normal["history_checks"].values()), normal)
                self.assertTrue(paths[-1].endswith(action), paths)
                defective, _ = self.run_history(variant, defect)
                self.assertEqual([key for key, passed in defective["history_checks"].items() if not passed], [check])
