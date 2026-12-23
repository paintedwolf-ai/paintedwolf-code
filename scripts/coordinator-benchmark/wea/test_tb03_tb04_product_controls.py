"""Independent control receipts for worker identity and sidecar CLI admission."""

from contextlib import closing, redirect_stdout
import io
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

from wea import tb03_tb04_sidecar_runner as workers, tb06_sidecar_runner as edits


class TestWorkerSidecarProductControls(unittest.TestCase):
    def test_worker_edit_requires_the_exact_change_in_the_returned_snapshot(self):
        edit = workers.WorkerEdit("target.txt", "base", "alpha")
        row = {"path": edit.path, "before": "head\nbase\ntail\n", "after": "head\nalpha\ntail\n"}
        for edits in ([row], [], [row, row], [dict(row, path="other.txt")], [dict(row, after=row["before"])],
                      [dict(row, after="alpha")], [dict(row, deleted=True)], [dict(row, before="base base")]):
            with self.subTest(edits=edits), patch.object(workers, "_send_tool_call") as send:
                send.return_value = ("result", {"outcome": "completed", "file_edits": edits}, {})
                if edits == [row]:
                    workers._call_tool(None, "child", "command", {"command": edit})
                    self.assertEqual(send.call_args.args[3], {"command": edit.program()})
                else:
                    with self.assertRaises(AssertionError):
                        workers._call_tool(None, "child", "command", {"command": edit})
        for invalid in (workers.WorkerEdit("../outside", "a", "b"), workers.WorkerEdit("a", "x", "x"),
                        workers.WorkerEdit("a", ".*", "b")):
            with self.assertRaises(ValueError):
                invalid.program()

    def test_primary_edit_settles_as_the_exact_change_or_a_structured_confinement_refusal(self):
        reason = {"confinement_unavailable": "user_namespaces_denied_apparmor", "confinement_remedy": "install_package"}

        def refused(code="CONFINEMENT_UNAVAILABLE", details=reason, edits=None):
            body = {"state": "rejected", "status": 2, "refusal": {"code": code, "feedback": "Rejected.", "details": details}}
            return {"outcome": "rejected", "file_edits": edits, "content": "[command#2]\n" + json.dumps(body)}

        changed = {"outcome": "completed", "content": "[command#2]\n{}",
                   "file_edits": [{"path": "t.txt", "before": "base\n", "after": "alpha\n"}]}
        cases = [
            ("refused, untouched", "base\n", refused(), "confinement_refused"),
            ("changed on disk", "alpha\n", changed, "changed"),
            ("refused but changed", "alpha\n", refused(), None),
            ("refused with edits", "base\n", refused(edits=changed["file_edits"]), None),
            ("refused with a backup left", "base\n", refused(), None),
            ("other code", "base\n", refused(code="TOOL_OWNER_FAILED"), None),
            ("refusal without its reason", "base\n", refused(details={}), None),
            ("reported edit not on disk", "base\n", changed, None),
            ("no-op success", "base\n", dict(changed, file_edits=[]), None),
        ]
        for name, body, result, settlement in cases:
            with self.subTest(name), tempfile.TemporaryDirectory() as root, \
                    patch.object(workers, "_send_tool_call", return_value=("r", result, {})):
                (Path(root) / "t.txt").write_text(body, encoding="utf-8")
                if "backup" in name:
                    (Path(root) / "t.txt.bak").write_text(body, encoding="utf-8")
                edit = workers.PrimaryEdit("t.txt", "base", "alpha", Path(root))
                if settlement is None:
                    with self.assertRaises(AssertionError):
                        workers._call_tool(None, "coordinator", "command", {"command": edit})
                else:
                    workers._call_tool(None, "coordinator", "command", {"command": edit})
                    self.assertEqual(edit.outcome(result), settlement)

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
                        db.execute("INSERT INTO messages VALUES ('leak', 'tool', 'parent', ?)", ('{"command":"sed -i s/base/alpha/ target.txt","result":"alpha"}',))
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

    def test_worker_history_requires_its_own_delivery_of_the_settled_changed_round(self):
        round_ = {"changed": True, "overlay_id": "result", "round": 1, "settled": True}
        history = {"worker": "w05-hist", "state": "idle", "rounds": [round_], "messages": []}

        def delivered(body, tag="[worker_history#1]\n"):
            return tag + json.dumps(body)

        for defect, content, failed in (
            (None, delivered(history), []),
            ("coverage tag", delivered(history, '[worker_history#2 "a b.txt":3-4]\n'), []),
            ("untagged", json.dumps(history), ["returned_worker", "settled_result"]),
            ("other tool", delivered(history, "[recall#1]\n"), ["returned_worker", "settled_result"]),
            ("malformed", "[worker_history#1]\n{", ["returned_worker", "settled_result"]),
            ("other worker", delivered(dict(history, worker="other")), ["returned_worker"]),
            ("no rounds", delivered(dict(history, rounds=[])), ["settled_result"]),
            ("unsettled", delivered(dict(history, rounds=[dict(round_, settled=False)])), ["settled_result"]),
            ("unchanged", delivered(dict(history, rounds=[dict(round_, changed=False)])), ["settled_result"]),
            ("other overlay", delivered(dict(history, rounds=[dict(round_, overlay_id="x")])), ["settled_result"]),
        ):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                spec = workers.select_slots(slot="W05-sidecar-04")[0]
                ctx = workers.SlotContext("run", spec, Path(tmp), Mock(), Path(tmp), None, None, None)
                result = {"outcome": "completed", "content": content}
                with patch.object(workers, "_open_coordinator", return_value=("parent", "project", "root")), \
                        patch.object(workers, "_run_write_worker_edit", return_value={"worker_name": "w05-hist", "result_handle": "result"}), \
                        patch.object(workers, "_call_tool", return_value=("call", result, "")) as tool, \
                        patch.object(workers, "_finish_session"):
                    checks = spec.fn(ctx)["checks"]
                self.assertEqual(tool.call_args.args[2:], ("worker_history", {"worker": "w05-hist"}))
                self.assertEqual([c["name"] for c in checks if not c["passed"]], failed)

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
