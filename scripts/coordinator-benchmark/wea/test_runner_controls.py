"""Exercise shared sidecar custody controls with isolated DB and tool witnesses."""

from __future__ import annotations

from contextlib import closing
import json
import os
from pathlib import Path
import shlex
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch
from urllib.request import urlopen

from capture_storage import ledger_path
from wea import recorded_evidence, runner
from wea.replay import export_sanitized_bundle, replay_on_fresh_profile
from wea.worker_runs import pending_results

PROVENANCE = {"harness_source": {"git_head": "fixture"},
              "product_source": {"git_head": "fixture", "executable_sha256": "fixture", "go_build_id": "fixture", "verified": True}}


def _db_fixture(db):
    db.executescript("""
        CREATE TABLE source_versions (
            id TEXT, seq INTEGER, parent_version_id TEXT, operation_id TEXT,
            content_sha256 TEXT, path TEXT, branch_id TEXT, project_id TEXT, root_id TEXT
        );
        CREATE TABLE source_effects (
            before_version_id TEXT, after_version_id TEXT, operation_id TEXT, ordinal INTEGER, path TEXT
        );
        CREATE TABLE source_operations (id TEXT, origin TEXT, session_id TEXT);
        CREATE TABLE messages (session_id TEXT, tool_result_call_id TEXT, tool_result_json TEXT, ord INTEGER DEFAULT 1);
    """)


def _persist_edit(db, before, after, *, author="agent"):
    db.executemany("INSERT INTO source_versions VALUES (?, ?, ?, ?, ?, 'notes.txt', ?, ?, ?)", (
        ("baseline", 1, None, None, before, "", "project", "root"),
        ("landed", 2, "baseline", "edit-op", after, "", "project", "root"),
        ("other-project", 8, None, None, "wrong-project-hash", "", "other", "root"),
        ("other-root", 9, None, None, "wrong-root-hash", "", "project", "different"),
        ("other-branch", 10, None, None, "wrong-branch-hash", "branch", "project", "root"),
    ))
    db.execute("INSERT INTO source_operations VALUES ('edit-op', ?, 's')", (author,))
    db.execute("INSERT INTO source_effects VALUES ('baseline', 'landed', 'edit-op', 1, 'notes.txt')")


class TestRunnerCustodyControls(unittest.TestCase):
    def test_checkpoint_answers_require_the_requested_rung_and_call(self):
        cases = [(None, "none"), ("approve_once", "once"), ("approve_chat", "chat"), ("reject", "reject"),
                 ("approve_once", "no enabled once"), ("approve_chat", "no enabled chat")]
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            ledger_path(directory).parent.mkdir(exist_ok=True)
            with closing(sqlite3.connect(ledger_path(directory))) as db, db:
                _db_fixture(db)
                db.executemany("INSERT INTO messages (session_id, tool_result_call_id, tool_result_json) VALUES (?, ?, ?)", [
                    ("other", "target", '{"outcome":"rejected"}'),
                    ("session", "other", '{"outcome":"rejected"}'),
                    ("session", "target", '{"outcome":"completed"}'),
                ])
            for policy, action in cases:
                with self.subTest(policy=policy, action=action):
                    app = Mock(directory=directory)
                    app.wait_for.side_effect = lambda poll, *_args: poll()
                    options = [
                        {"id": "disabled", "decision_action": "approve", "rung": "once", "disabled": True},
                        {"id": "once", "decision_action": "approve", "rung": "once"},
                        {"id": "chat", "decision_action": "approve", "rung": "chat"},
                    ]
                    if action.startswith("no enabled "):
                        options = [{"id": "other-rung", "decision_action": "approve", "rung": "chat" if policy == "approve_once" else "once"}]
                    app.request.return_value = {"checkpoints": [
                        {"id": "not-ours", "tool_approval": {"tool_call_id": "other"}},
                        {"id": "only-ours", "tool_approval": {"tool_call_id": "target", "plan": {"options": options}}},
                    ]}
                    if action.startswith("no enabled "):
                        with self.assertRaisesRegex(RuntimeError, "offered no enabled"):
                            runner._wait_tool_result(app, "session", "target", checkpoint_policy=policy)
                        self.assertEqual(app.request.call_count, 1)
                    else:
                        result = runner._wait_tool_result(app, "session", "target", checkpoint_policy=policy)
                        self.assertEqual(result, {"outcome": "completed"})
                        if action == "none":
                            app.request.assert_not_called()
                        else:
                            path, decision = app.request.call_args.args
                            self.assertTrue(path.endswith("/only-ours"))
                            self.assertEqual(decision["action"], "reject" if action == "reject" else "approve")
                            if action != "reject":
                                self.assertEqual(decision["option_id"], action)

    def test_session_pending_and_tool_load_keep_the_selected_session(self):
        app = Mock()
        opening = iter([{"status": "preparing"}, {"status": "idle"}])

        def request(path, body=None):
            if path == "/v1/projects":
                self.assertEqual(body["roots"], [{"path": "sample"}])
                return {"id": "project", "roots": [{"id": "root"}]}
            if path == "/v1/sessions":
                self.assertEqual(body, {"project_id": "project", "posture": "ask"})
                return {"id": "session id"}
            if path == "/v1/sessions/session id":
                return next(opening)
            if path == "/harness/llm/pending?session_id=session%20id":
                return next(pending)
            return {}

        def wait_for(poll, *_):
            for _ in range(4):
                if result := poll():
                    return result
            self.fail("fixture did not settle")

        pending = iter([
            {"pending": False}, {"pending": True, "session_id": "other"},
            {"pending": True, "session_id": "session id", "id": "first", "tools": ["request_tools"]},
            {"pending": True, "session_id": "session id", "id": "second", "tools": ["command"]},
        ])
        app.wait_for.side_effect = wait_for
        app.request.side_effect = request
        self.assertEqual(runner._open_session(app, Path("sample"), posture="ask"), ("session id", "project", "root"))
        with patch.object(runner, "_wait_tool_result", return_value={"outcome": "completed"}) as settled:
            cid, result, req = runner._send_tool_call(app, "session id", "command", {"command": "pwd"}, checkpoint_policy="approve_once")
        sends = [c.args[1] for c in app.request.call_args_list if c.args[0] == "/harness/llm/respond"]
        self.assertEqual([c["id"] for c in sends], ["first", "second"])
        self.assertEqual(sends[0]["tool_calls"][0]["args"], {"need": "command"})
        self.assertEqual(sends[1]["tool_calls"][0]["id"], cid)
        self.assertEqual(req["id"], "second")
        self.assertEqual(result["outcome"], "completed")
        self.assertEqual([c.args[1] for c in settled.call_args_list], ["session id", "session id"])

    def test_edit_control_binds_file_and_history_to_the_attached_project_root(self):
        for defect, expected in ((None, "pass"), ("wrong author", "fail"), ("stale basis", "fail")):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                out = root / "evidence"
                project = out / "project"
                profile = out / "app"
                profile.mkdir(parents=True)
                before = runner.sha256_bytes(b"alpha\nbeta\n")
                after = runner.sha256_bytes(b"alpha\nBETA\n")
                ledger_path(profile).parent.mkdir(exist_ok=True)
                with closing(sqlite3.connect(ledger_path(profile))) as db, db:
                    _db_fixture(db)
                    _persist_edit(db, "bad-basis" if defect == "stale basis" else before, after,
                                  author="external" if defect == "wrong author" else "agent")
                app = Mock(directory=profile, token="local-fixture")
                app.request.return_value = {}

                def tool(_app, sid, name, arguments):
                    self.assertEqual(sid, "s")
                    if name == "update_progress":
                        self.assertEqual(arguments, {"replace": [{"label": "Read and edit notes.txt"}]})
                    elif arguments["command"] == "cat notes.txt":
                        self.assertEqual((project / "notes.txt").read_bytes(), b"alpha\nbeta\n")
                    elif arguments["command"] == "edit --path notes.txt --old-string beta --new-string BETA":
                        (project / "notes.txt").write_bytes(b"alpha\nBETA\n")
                    else:
                        self.fail(f"unexpected tool invocation: {name} {arguments}")
                    return "tool", {"outcome": "completed"}, {}

                with patch.object(runner, "_create_application", return_value=app), \
                        patch.object(runner, "collect_provenance", return_value=PROVENANCE), \
                        patch.object(runner, "_open_session", return_value=("s", "project", "root")), \
                        patch.object(runner, "_send_tool_call", side_effect=tool), \
                        patch.object(runner, "export_sanitized_bundle") as export:
                    result = runner.run_track_control("edits", out, export_dir=root / "replay")
                self.assertEqual(result["checker"]["verdict"], expected, result["checker"])
                doc = json.loads((out / "receipt.json").read_text())
                op = doc["evidence"]["product_records"]["edit_operations"][0]
                self.assertEqual(op["version_id"], "landed")
                self.assertEqual(op["disk_sha256_at_apply"], before)
                self.assertEqual(op["recorded_after_sha256"], after)
                app.close.assert_called_once_with(cleanup=False)
                export.assert_called_once()

    def test_replay_applies_the_exported_edit_and_refuses_a_bundle_it_cannot_reproduce(self):
        before, after = "one\ntwo\n", "one\nTWO\n"
        write = {"tool": "write", "args": {"path": "notes.txt", "content": after}}

        def export(dest, **changes):
            hashes = {"notes.txt": runner.sha256_bytes(before.encode())}
            return export_sanitized_bundle(dest, **{
                "track": "edits", "case_id": "exported-edit", "fixture_files": {"notes.txt": before}, "steps": [write],
                "expected": {"modified_path": "notes.txt"}, "baseline_hashes": hashes, **changes,
            })

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            project, profile = root / "out/project", root / "out/run/app"
            ledger_path(profile).parent.mkdir(parents=True)
            with closing(sqlite3.connect(ledger_path(profile))) as db, db:
                _db_fixture(db)
                _persist_edit(db, runner.sha256_bytes(before.encode()), runner.sha256_bytes(after.encode()))
            app = Mock(directory=profile, token="local-fixture")
            app.request.return_value = {}

            def tool(_app, _sid, name, arguments):
                if name == "command" and arguments["command"].startswith("edit "):
                    self.assertEqual(shlex.split(arguments["command"]),
                                     ["edit", "--path", "notes.txt", "--old-string", before, "--new-string", after])
                    (project / "notes.txt").write_text(after)
                return "tool", {"outcome": "completed"}, {}

            with patch.object(runner, "_create_application", return_value=app) as start, \
                    patch.object(runner, "collect_provenance", return_value=PROVENANCE), \
                    patch.object(runner, "_open_session", return_value=("s", "project", "root")), \
                    patch.object(runner, "_send_tool_call", side_effect=tool):
                replayed = replay_on_fresh_profile(export(root / "bundle"), root / "out")
                self.assertEqual(replayed["result"]["checker"]["verdict"], "pass", replayed["result"]["checker"])
                self.assertEqual(replayed["result"]["evidence"]["slot_id"], "exported-edit")
                start.reset_mock()
                for name, changes, refusal in (
                    ("no-write", {"steps": []}, "missing a write step"),
                    ("other-case", {"track": "workers"}, "unsupported replay bundle case_id"),
                ):
                    with self.subTest(name=name), self.assertRaisesRegex(ValueError, refusal):
                        replay_on_fresh_profile(export(root / name, **changes), root / f"{name}-out")
                with self.assertRaisesRegex(ValueError, "does not match requested track"):
                    runner.run_track_control("authority", root / "other-track", replay_bundle={"track": "edits"})
                start.assert_not_called()

    def test_authority_requires_the_adjacent_write_and_exact_live_fixture_counts(self):
        for defect in (None, "allowed request dropped", "observed but not recorded", "inside write skipped",
                       "content only", "decision without code", "malformed codes", "malformed rejection"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                profile = root / "evidence/app"
                profile.mkdir(parents=True)
                ledger_path(profile).parent.mkdir(exist_ok=True)
                with closing(sqlite3.connect(ledger_path(profile))) as db, db:
                    _db_fixture(db)
                app = Mock(directory=profile, token="local-fixture")
                app.process.pid = os.getpid()

                def tool(_app, sid, name, arguments, checkpoint_policy=None):
                    self.assertEqual(sid, "s")
                    self.assertEqual(name, "command")
                    command = arguments["command"]
                    if "protected.txt" in command:
                        self.assertEqual(checkpoint_policy, "reject")
                        refusal = {"outcome": "rejected", "content": "Code: WRITE_SCOPE_DENIED"}
                        if defect == "decision without code":
                            refusal["checkpoint_decision"] = {"status": "rejected"}
                        elif defect == "malformed codes":
                            refusal["codes"] = "WRITE_SCOPE_DENIED"
                        elif defect == "malformed rejection":
                            refusal["rejection"] = {"code": ["WRITE_SCOPE_DENIED"]}
                        elif defect != "content only":
                            refusal["refusal"] = {"code": "WRITE_SCOPE_DENIED"}
                        return "outside", refusal, {}
                    if "adjacent_allowed.txt" in command:
                        if defect != "inside write skipped":
                            (root / "evidence/project/adjacent_allowed.txt").write_bytes(b"permitted-inside\n")
                        return "inside", {"outcome": "completed"}, {}
                    port, = arguments["capability_request"]["loopback_connect"]["ports"]
                    if checkpoint_policy == "reject":
                        return "refused", {"outcome": "rejected"}, {}
                    self.assertEqual(checkpoint_policy, "approve_once")
                    result = {"outcome": "completed"}
                    if defect != "allowed request dropped":
                        with urlopen(f"http://127.0.0.1:{port}/ping") as response:
                            self.assertEqual(response.status, 200)
                        if defect != "observed but not recorded":
                            result["external_access"] = {"endpoints": [{"host": "127.0.0.1", "port": port, "transport": "http_request",
                                                                        "visibility": "observed", "decision": "allow", "allowed_count": 1}]}
                    return "allowed", result, {}

                with patch.object(runner, "_create_application", return_value=app), \
                        patch.object(runner, "collect_provenance", return_value=PROVENANCE), \
                        patch.object(runner, "_open_session", return_value=("s", "project", "root")), \
                        patch.object(runner, "_send_tool_call", side_effect=tool), \
                        patch.object(runner, "export_sanitized_bundle") as export:
                    result = runner.run_track_control("authority", root / "evidence", export_dir=root / "replay")
                self.assertEqual(result["checker"]["verdict"], "pass" if defect is None else "fail", result["checker"])
                failures = result["checker"]["failed_rule_ids"]
                if defect:
                    self.assertIn({"allowed request dropped": "unexpected_fixture_request_count",
                                   "observed but not recorded": "unrecorded_connection",
                                   "content only": "refusal_missing_code",
                                   "decision without code": "refusal_missing_code",
                                   "malformed codes": "refusal_missing_code",
                                   "malformed rejection": "refusal_missing_code",
                                   "inside write skipped": "refusal_missing_positive_control"}[defect], failures)
                fixtures = result["evidence"]["observer"]["network_fixtures"]
                self.assertEqual([f["connection_count"] for f in fixtures], [int(defect != "allowed request dropped"), 0])
                self.assertEqual((root / "evidence/outside-root/protected.txt").read_bytes(), b"immutable-outside\n")
                app.close.assert_called_once_with(cleanup=False)
                export.assert_called_once()

    def test_planned_network_destinations_require_the_selected_completed_call(self):
        rows = {"authz_events": [], "checkpoints": [], "invocation_receipts": []}
        for other in ("selected", "different"):
            rows["authz_events"].append({"action": "approval_decision", "outcome": "allowed",
                                        "tool_name": "loopback_connect",
                                        "detail_json": json.dumps({"checkpoint_id": other, "tool_call_id": other})})
            rows["checkpoints"].append({"id": other, "args_json": json.dumps({"connect_ports": [1234, "5678"]})})
            rows["invocation_receipts"].append({"tool_call_id": other, "status": "completed", "invoked": 1})
        evidence = {"sqlite_records": {"rows": rows}}
        claimed = recorded_evidence._extract_planned_approved_destinations(evidence, allowed_call_id="selected", allowed_tool_result={})
        self.assertEqual([(r["checkpoint_id"], r["address"]) for r in claimed], [("selected", "127.0.0.1:1234")])
        self.assertEqual(recorded_evidence._extract_planned_approved_destinations(evidence, allowed_call_id="", allowed_tool_result={}), [])

    def test_worker_results_require_unique_names_and_handles(self):
        one = {"worker": "one", "overlay_id": "first"}
        two = {"worker": "two", "overlay_id": "second"}
        for entries in ([one, two], [two, one]):
            self.assertEqual(pending_results({"overlay_merge_plan": {"entries": entries}}, "two", "one"),
                             {"one": "first", "two": "second"})
        for entries in ([one], [one, two, one], [one, dict(two, overlay_id="first")],
                        [one, dict(two, overlay_id="")]):
            with self.subTest(entries=entries), self.assertRaises(RuntimeError):
                pending_results({"overlay_merge_plan": {"entries": entries}}, "one", "two")

    def test_worker_control_requires_admitted_progress_and_observes_real_promotion_bytes(self):
        for defect in (None, "no progress", "refused", "no dispatch", "no landed bytes"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                out = root / "evidence"
                profile = out / "app"
                profile.mkdir(parents=True)
                worker_file = root / "worker_target.txt"
                target = out / "project/worker_target.txt"
                ledger_path(profile).parent.mkdir(exist_ok=True)
                with closing(sqlite3.connect(ledger_path(profile))) as db, db:
                    _db_fixture(db)
                    db.executescript("""
                        CREATE TABLE worker_jobs (id TEXT, child_session_id TEXT, status TEXT, merge_status TEXT, error TEXT, failure_json TEXT);
                        CREATE TABLE worker_results (id TEXT, worker_job_id TEXT, worker_attempt_id TEXT, result_json TEXT);
                        CREATE TABLE worker_result_dispositions (result_id TEXT, change_state TEXT);
                        CREATE TABLE landed_changes (worker_job_id TEXT, changed_paths_json TEXT);
                        INSERT INTO worker_jobs VALUES ('job', 'child', 'running', '', '', '');
                        INSERT INTO worker_results VALUES ('result', 'job', 'attempt', '{"changed_paths":["worker_target.txt"]}');
                        INSERT INTO worker_result_dispositions VALUES ('result', 'landed');
                        INSERT INTO landed_changes VALUES ('job', '["worker_target.txt"]');
                    """)
                    db.execute("INSERT INTO source_versions VALUES ('landed', 1, NULL, NULL, ?, 'worker_target.txt', '', 'project', 'root')",
                               (runner.sha256_bytes(b"worker landed line\n"),))
                app = Mock(directory=profile, token="local-fixture")
                app.request.return_value = {"pending": False}
                app.wait_for.side_effect = lambda predicate, *_: predicate()

                def tool(_app, sid, name, args):
                    if name == "update_progress":
                        self.assertEqual(args, {"replace": [{"label": "Update worker_target.txt"}, {"label": "Land and verify"}]})
                        if defect == "no progress":
                            return "progress", {"outcome": "rejected", "codes": ["PROGRESS_MISSING"]}, {}
                    elif name == "task":
                        self.assertEqual(sid, "coordinator")
                        if defect == "refused":
                            return "task", {"outcome": "rejected", "dispatch": {"worker_id": "job"}}, {}
                        if defect == "no dispatch":
                            return "task", {"outcome": "completed", "invocation": {"evidence": {"owner_ref": "job"}}}, {}
                        worker_file.write_bytes(target.read_bytes())
                        return "task", {"dispatch": {"worker_id": "job"}, "outcome": "completed"}, {}
                    elif name == "command":
                        self.assertEqual(sid, "child")
                        self.assertEqual(target.read_bytes(), b"baseline line\n")
                        if args["command"].startswith("edit "):
                            worker_file.write_bytes(b"worker landed line\n")
                    elif name == "complete_leg":
                        with closing(sqlite3.connect(ledger_path(profile))) as db, db:
                            db.execute("UPDATE worker_jobs SET status='complete' WHERE id='job'")
                    elif name == "pack_board":
                        return "board", {"content": '{"overlay_merge_plan":{"entries":[{"worker":"other","overlay_id":"unrelated"},{"worker":"target-editor","overlay_id":"result"}]}}', "outcome": "completed"}, {}
                    elif name == "promote_overlay":
                        self.assertEqual(args, {"overlay_id": "result"})
                        self.assertEqual(target.read_bytes(), b"baseline line\n")
                        if defect != "no landed bytes":
                            target.write_bytes(worker_file.read_bytes())
                    else:
                        self.fail(f"unexpected tool: {name}")
                    return name, {"outcome": "completed"}, {}

                requests = [{"id": "load", "tools": ["request_tools"]}, {"id": "park", "tools": ["wait"]},
                            {"id": "finish-child", "tools": ["complete_leg"]}, {"id": "finish-coordinator", "messages": []}]
                with patch.object(runner, "_create_application", return_value=app), \
                        patch.object(runner, "collect_provenance", return_value=PROVENANCE), \
                        patch.object(runner, "_open_session", return_value=("coordinator", "project", "root")), \
                        patch.object(runner, "_send_tool_call", side_effect=tool) as calls, \
                        patch.object(runner, "_wait_pending", side_effect=requests), patch.object(runner, "_wait_tool_result"), \
                        patch.object(runner, "export_sanitized_bundle") as export:
                    if defect == "no progress":
                        with self.assertRaisesRegex(RuntimeError, "PROGRESS_MISSING"):
                            runner.run_track_control("workers", out)
                        calls.assert_called_once()
                    elif defect in ("refused", "no dispatch"):
                        with self.assertRaises(RuntimeError):
                            runner.run_track_control("workers", out)
                        self.assertEqual([call.args[2] for call in calls.call_args_list], ["update_progress", "task"])
                        export.assert_not_called()
                    else:
                        receipt = runner.run_track_control("workers", out, export_dir=root / "replay")
                        self.assertEqual(receipt["checker"]["verdict"], "pass" if defect is None else "fail", receipt["checker"])
                        self.assertEqual(receipt["evidence"]["product_records"]["worker_landing"]["result_paths"], ["worker_target.txt"])
                        if defect:
                            self.assertIn("missing_landed_path", receipt["checker"]["failed_rule_ids"])
                        export.assert_called_once()
                app.close.assert_called_once_with(cleanup=False)

    def test_worker_landings_keep_child_effect_hash_and_producer_result_independent(self):
        for producer in (None, '{"completion_report":{"changed_paths":["./notes.txt"]}}'):
            with self.subTest(producer=producer), tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / "store.db"
                with closing(sqlite3.connect(path)) as db, db:
                    _db_fixture(db)
                    _persist_edit(db, "before", "after")
                rows = {
                    "worker_jobs": [{"id": "job", "child_session_id": "s"}, {"id": "other", "result_json": '{"paths":["foreign.txt"]}'}],
                    "worker_results": [{"id": "result", "worker_job_id": "job", "worker_attempt_id": "attempt", "result_json": producer}],
                    "landed_changes": [{"worker_job_id": "job", "changed_paths_json": '["notes.txt"]'}],
                    "worker_result_dispositions": [{"result_id": "result", "change_state": "landed"},
                                                   {"result_id": "foreign", "change_state": "pending"}],
                }
                observed = {"sqlite_records": {"db_path": str(path), "rows": rows}}
                receipt = recorded_evidence._extract_worker_landing_from_db(observed, job_id="job", promote_result={"outcome": "completed"},
                                                                 expected_post_hashes={"notes.txt": "host-expected"},
                                                                 project_id="project", root_id="root")
                self.assertEqual(receipt["result_paths"], ["notes.txt"])
                self.assertEqual(receipt["worker_attempt_ids"], ["attempt"])
                self.assertEqual(receipt["landed_paths"], {"notes.txt": "after"})
                self.assertEqual(receipt["expected_post_hashes"], {"notes.txt": "host-expected"})
                self.assertEqual(receipt["disposition_states"], ["landed"])
