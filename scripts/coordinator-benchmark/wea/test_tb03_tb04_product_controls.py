"""Independent control receipts for worker identity and sidecar CLI admission."""

from contextlib import closing, redirect_stdout
import io
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

from wea import tb03_tb04_sidecar_runner as workers, tb06_sidecar_runner as edits


class TestWorkerSidecarProductControls(unittest.TestCase):
    def test_open_coordinator_requires_structured_pending_progress(self):
        for defect in (None, "progress refused", "progress missing"):
            with self.subTest(defect=defect):
                app = Mock()
                result = {"outcome": "rejected"} if defect == "progress refused" else {} if defect else {"outcome": "completed"}
                refusal = "PROGRESS_MISSING" if defect else ""
                with patch.object(workers, "_open_session", return_value=("sid", "project", "root")), \
                        patch.object(workers, "_call_tool", return_value=("progress-call", result, refusal)) as tool, \
                        patch.object(workers, "_finish_session") as close:
                    if defect:
                        with self.assertRaisesRegex(RuntimeError, "Coordinator progress rejected"):
                            workers._open_coordinator(app, Path("sample"), "dispatch")
                        close.assert_called_once_with(app, "sid")
                    else:
                        self.assertEqual(workers._open_coordinator(app, Path("sample"), "dispatch"), ("sid", "project", "root"))
                        close.assert_not_called()
                self.assertEqual(tool.call_args.args[2:], (
                    "update_progress", {"replace": [{"label": "Execute worker slot"}, {"label": "Verify outcome"}]},
                ))
                self.assertEqual(app.request.call_args.args[0], "/v1/sessions/sid/prompts")
                self.assertEqual(app.request.call_args.args[1]["text"], "dispatch")

    def test_only_dispatched_rounds_admit_child_commands_and_waits(self):
        for result in (
            {"outcome": "rejected", "dispatch": {"worker_id": "stale"}},
            {"dispatch": {"worker_id": "untyped"}},
            {"outcome": "completed", "invocation": {"evidence": {"owner_ref": "job", "ref": "old"}}},
            {"outcome": "completed", "job_id": "stale", "dispatch": {"job_id": "old"}},
            {"outcome": "completed", "dispatch": "bad"},
            *({"outcome": "completed", "dispatch": {"worker_id": bad}} for bad in (None, 7, True, "", " ", " job", {})),
        ):
            for driver in (workers, edits):
                with self.subTest(driver=driver, result=result), patch.object(
                        driver, "_send_tool_call", return_value=("id", result, {})) as calls, patch.object(
                        driver, "_park_wait") as park:
                    run = driver._run_write_worker_edit(Mock(), Path("store"), "parent", goal="edit",
                                                        scope_paths=["a"], commands=["edit a"], worker_name="worker")
                    self.assertEqual(run["job_id"], "")
                    self.assertIs(run["task_res"], result)
                    calls.assert_called_once()
                    park.assert_not_called()

    def test_identity_binds_job_and_worker_to_the_same_child_and_requires_real_edit_witnesses(self):
        for defect in (None, "wrong job", "missing handle", "read only", "parent used", "child result copied to parent"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                app = Mock()
                spec = workers.select_slots(slot="W01-sidecar-01")[0]
                ctx = workers.SlotContext("run", spec, root, app, root, None, None, None)
                child = "parent" if defect == "parent used" else "child"
                ctx.db_path.parent.mkdir()
                with closing(sqlite3.connect(ctx.db_path)) as db, db:
                    db.executescript("""
                        CREATE TABLE workers (id TEXT, name TEXT, child_session_id TEXT);
                        CREATE TABLE worker_jobs (id TEXT, status TEXT, child_session_id TEXT);
                        CREATE TABLE messages (id TEXT, role TEXT, session_id TEXT, tool_result_json TEXT);
                    """)
                    db.execute("INSERT INTO workers VALUES ('w', 'w01-alpha', ?)", (child,))
                    db.execute("INSERT INTO worker_jobs VALUES ('job', 'complete', ?)", ("different" if defect == "wrong job" else child,))
                    db.execute("INSERT INTO messages VALUES ('m', 'assistant', ?, '{}')", (child,))
                    if defect == "child result copied to parent":
                        db.execute("INSERT INTO messages VALUES ('leak', 'tool', 'parent', ?)", ('{"command":"edit --path target.txt","result":"alpha"}',))
                witness = {
                    "job_id": "job",
                    "child_sid": child,
                    "result_handle": "" if defect == "missing handle" else "result",
                    "cmd_results": [
                        {"outcome": "completed", "code": ""},
                        {"outcome": "rejected" if defect == "read only" else "completed", "code": ""},
                    ],
                }
                with patch.object(workers, "_open_coordinator", return_value=("parent", "project", "root")), \
                        patch.object(workers, "_run_write_worker_edit", return_value=witness), \
                        patch.object(workers, "_finish_session") as close:
                    result = spec.fn(ctx)
                failures = [c["name"] for c in result["checks"] if not c["passed"]]
                if defect:
                    self.assertEqual(failures, [{
                        "wrong job": "job_complete",
                        "missing handle": "result_handle_issued",
                        "read only": "child_commands_completed",
                        "parent used": "worker_identity_committed",
                        "child result copied to parent": "no_child_tool_leak_to_parent",
                    }[defect]])
                else:
                    self.assertEqual(failures, [])
                    self.assertEqual(result["typed_result"]["job"]["child_session_id"], "child")
                    self.assertEqual(result["independent_observation"]["outside_diff"]["returncode"], 0)
                close.assert_called_once_with(app, "parent")

    def test_cli_requires_at_least_one_verified_and_successful_slot(self):
        for verified, observed, failed, expected in ((True, 1, 0, 0), (True, 0, 0, 1), (False, 1, 0, 1), (True, 1, 1, 1)):
            summary = {"run_id": "fixture", "implemented_count": 66, "observed_count": observed,
                       "missing_count": 66 - observed, "passed_count": observed - failed, "failed_count": failed,
                       "product_source": {"verified": verified}}
            with self.subTest(summary=summary), patch.object(workers, "run_sidecar_slots", return_value=summary) as run, \
                    redirect_stdout(io.StringIO()):
                actual = workers.main(["--card", "tb03", "--slot", "W01-sidecar-01", "--out", "receipt-directory"])
            self.assertEqual(actual, expected)
            self.assertEqual(run.call_args.kwargs["slot"], "W01-sidecar-01")
