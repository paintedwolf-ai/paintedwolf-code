from contextlib import closing
import errno
import pathlib
import json
import sqlite3
import tempfile
import unittest
from unittest import mock
from capture_storage import ledger_path
import smoke_capabilities
from smoke_boundaries import fixture, probe_denied_service, resolve, service_command_completed, verify, verify_ungranted_write


class ServiceCompletionTests(unittest.TestCase):
    def test_permission_fixture_owns_and_removes_its_private_input(self):
        with tempfile.TemporaryDirectory() as tmp, mock.patch('pathlib.Path.home',return_value=pathlib.Path(tmp)):
            project=pathlib.Path(tmp)/'project'
            project.mkdir()
            for kind in ['approve_read','deny_read']:
                with fixture(project,kind) as owned:
                    path=pathlib.Path(owned['path'])
                    self.assertEqual(path.name,'input.json')
                    self.assertTrue(path.is_relative_to(pathlib.Path(tmp)/'Documents'))
                    self.assertFalse(path.is_relative_to(project))
                    self.assertEqual(json.loads(path.read_text()),{'receipt':owned['receipt']})
                self.assertFalse(path.exists())
                self.assertFalse((pathlib.Path(tmp)/'Documents').exists())

    def test_file_creation_does_not_imply_terminal_execution(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=pathlib.Path(tmp)
            database=root/'store.db'
            with sqlite3.connect(database) as db:
                db.executescript('''
                    CREATE TABLE invocation_receipts(session_id,tool_call_id,status,invoked);
                    CREATE TABLE source_command_windows(session_id,tool_call_id,state);
                    INSERT INTO invocation_receipts VALUES ('session','call','running',1);
                    INSERT INTO source_command_windows VALUES ('session','call','running');
                ''')
            (root/'receipt.json').write_text('')
            self.assertFalse(service_command_completed(database,'session','call'))
            with sqlite3.connect(database) as db:
                db.execute("UPDATE invocation_receipts SET status='completed'")
            self.assertFalse(service_command_completed(database,'session','call'))
            (root/'receipt.json').write_text('{"receipt":"complete"}')
            with sqlite3.connect(database) as db:
                db.execute("UPDATE source_command_windows SET state='ended'")
            self.assertTrue(service_command_completed(database,'session','call'))
            self.assertFalse(service_command_completed(database,'session','unrelated'))
            with sqlite3.connect(database) as db:
                db.execute("UPDATE source_command_windows SET state='interrupted'")
            with self.assertRaisesRegex(RuntimeError,'interrupted'):
                service_command_completed(database,'session','call')


class ApprovalBoundaryTests(unittest.TestCase):
    def test_service_selects_exact_chat_lease(self):
        options = [
            {'id':'once','rung':'once','kind':'current_action','decision_action':'approve'},
            {'id':'day','rung':'day','kind':'lease','scope':'chat','decision_action':'approve'},
            {'id':'chat','rung':'chat','kind':'lease','scope':'chat','decision_action':'approve'},
            {'id':'project','rung':'project','kind':'lease','scope':'project','decision_action':'approve'},
        ]
        checkpoint={'id':'checkpoint','tool_approval':{'tool_call_id':'call','plan':{'options':options}}}
        app=mock.Mock(approval_guidance='Declined.')
        app.request.side_effect=[{'checkpoints':[checkpoint]},{}]
        resolve(app,'session','call','loopback')
        app.request.assert_called_with('/v1/sessions/session/checkpoints/checkpoint',
            {'kind':'tool_approval','action':'approve','option_id':'chat'})
        with tempfile.TemporaryDirectory() as tmp:
            app.directory=pathlib.Path(tmp)
            for altered in [dict(options[2],disabled=True),dict(options[2],scope='project'),dict(options[2],rung='day')]:
                checkpoint['tool_approval']['plan']['options']=[options[0],altered]
                app.request.side_effect=[{'checkpoints':[checkpoint]}]
                with self.assertRaisesRegex(RuntimeError,'no unique host-authored authority option'):
                    resolve(app,'session','call','loopback')
            checkpoint['tool_approval']['plan']={
                'directory_scopes':['/out/leaf','/out','/'],
                'options':[
                    options[0],
                    {'id':'leaf','rung':'chat','kind':'lease','scope':'chat','directory_scope':'/out/leaf','decision_action':'approve'},
                    {'id':'parent','rung':'chat','kind':'lease','scope':'chat','directory_scope':'/out','decision_action':'approve'},
                ],
            }
            app.request.side_effect=[{'checkpoints':[checkpoint]},{}]
            resolve(app,'session','call','write_root')
            app.request.assert_called_with('/v1/sessions/session/checkpoints/checkpoint',
                {'kind':'tool_approval','action':'approve','option_id':'leaf'})


class BoundaryLedgerTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = pathlib.Path(temporary.name)
        self.project = self.root / "project"
        self.project.mkdir()
        self.store = ledger_path(self.root)
        self.store.parent.mkdir(exist_ok=True)
        self.app = mock.Mock(directory=self.root)
        self.app.session.return_value = ("session", self.project)
        self.app.wait_for.side_effect = lambda poll, *_: poll()
        self.app.request.side_effect = self.request
        self.responses = []

    def prepare(self):
        with closing(sqlite3.connect(self.store)) as db, db:
            db.executescript("""
                CREATE TABLE messages(session_id, tool_result_call_id, tool_result_json);
                CREATE TABLE invocation_receipts(session_id, tool_call_id, status, invoked);
                CREATE TABLE source_command_windows(session_id, tool_call_id, state);
            """)

    def request(self, path, body=None, **kwargs):
        if path.endswith("status=pending"):
            return {"checkpoints": []}
        if path == "/harness/llm/pending":
            return {"pending": True, "id": "turn", "session_id": "session", "tools": ["command"]}
        if path == "/harness/llm/respond":
            [call] = body["tool_calls"]
            self.assertEqual(call["name"], "command")
            self.responses.pop(0)(call["id"])
        return {}

    def test_denial_requires_correlated_refusal_then_completed_fallback(self):
        self.responses = [lambda _: None]
        with self.assertRaises(sqlite3.OperationalError):
            probe_denied_service(self.app, "session", {"observations": []})
        self.assertFalse(self.store.exists())
        self.prepare()
        spec = dict(id="offline", sandbox="deny_loopback", prelude=[], sandbox_step="setup", prompt="use service")
        (self.project / "fallback.json").write_text(json.dumps({"receipt": "offline"}))

        def refused(call):
            result = dict(outcome="rejected", checkpoint_decision={"status": "rejected"})
            with closing(sqlite3.connect(self.store)) as db, db:
                db.execute("INSERT INTO messages VALUES ('session', ?, ?)", (call, json.dumps(result)))

        def fallback(call):
            with closing(sqlite3.connect(self.store)) as db, db:
                db.execute("INSERT INTO invocation_receipts VALUES ('session', ?, 'completed', 1)", (call,))
                db.execute("INSERT INTO source_command_windows VALUES ('session', ?, 'ended')", (call,))

        for receipt in ("foreign", "offline"):
            self.responses = [refused, fallback]
            (self.project / "receipt.json").write_text(json.dumps({"receipt": receipt}))
            if receipt == "foreign":
                with self.assertRaisesRegex(RuntimeError, "expected receipt"):
                    verify(self.app, spec)
            else:
                result = verify(self.app, spec)["denied_service_probe"]
                self.assertEqual(result["outcome"], "rejected")
                self.assertFalse(result["observed"])
            self.assertFalse(self.responses)

    def test_capability_decisions_bind_the_requested_call_and_only_its_result(self):
        self.prepare()
        self.app.approval_guidance = "Use the offline fallback."
        args = {"command": "serve", "capability_request": {"local_listen": {}}}
        chat = dict(id="lease", kind="lease", scope="chat", rung="chat", decision_action="approve")

        def request(path, body=None):
            if path == "/harness/llm/pending":
                return dict(id="turn", session_id="session", pending=True, tools=["request_tools", "command"])
            if path == "/harness/llm/respond":
                [call] = body["tool_calls"]
                calls.append(call)
                if call["name"] == "request_tools":
                    record("session", call["id"], "completed")
                else:
                    self.assertEqual((call["name"], call["args"]), ("command", args))
                    record("other", call["id"], "error")
                    record("session", "other", "error")
                return {}
            if path == "/v1/sessions/session/checkpoints?status=pending":
                plan = dict(subject={"kind": "listen"}, options=options)
                call_id = calls[0 if defect == "foreign" else -1]["id"]
                return {"checkpoints": [dict(id="grant", tool_approval=dict(tool_call_id=call_id, plan=plan))]}
            self.assertEqual(path, "/v1/sessions/session/checkpoints/grant")
            decisions.append(body)
            record("session", calls[-1]["id"], outcome)
            return {}

        def record(session, call, result):
            with closing(sqlite3.connect(self.store)) as db, db:
                db.execute("INSERT INTO messages VALUES (?, ?, ?)", (session, call, json.dumps(dict(outcome=result))))

        self.app.request.side_effect = request
        for decision, defect in (("approve", None), ("reject", None), ("approve", "foreign"),
                                 ("approve", "disabled"), ("approve", "ambiguous")):
            with self.subTest(decision=decision, defect=defect):
                calls, decisions = [], []
                options = [dict(chat, scope="project"), dict(chat, disabled=defect == "disabled")]
                if defect == "ambiguous":
                    options.append(dict(chat, id="second"))
                spec = {"approvals": [dict(subject="listen", decision=decision, rung="task")]}
                outcome = "completed" if decision == "approve" else "rejected"
                if defect:
                    with self.assertRaises(RuntimeError):
                        smoke_capabilities.invoke(self.app, "session", spec, "command", args)
                    self.assertEqual(decisions, [])
                    continue
                result = smoke_capabilities.invoke(self.app, "session", spec, "command", args, outcome)
                self.assertEqual(result["outcome"], outcome)
                expected = dict(kind="tool_approval", action=decision)
                if decision == "approve":
                    expected["option_id"] = "lease"
                else:
                    expected["guidance"] = self.app.approval_guidance
                self.assertEqual(decisions, [expected])

    def test_timeout_needs_the_same_session_lease_and_delivered_wake(self):
        with closing(sqlite3.connect(self.store)) as db, db:
            db.executescript("""
                CREATE TABLE wait_leases(id, session_id, status, resume_delivered_at);
                CREATE TABLE prompt_submissions(id, session_id, origin, admission_seq);
                INSERT INTO wait_leases VALUES ('lease', 'session', 'timed_out', 7);
                INSERT INTO prompt_submissions VALUES ('lease', 'other', 'loop_wake', 1);
            """)
        self.app.request.return_value = {}
        self.app.request.side_effect = None
        states = []

        def observe(poll, *_):
            states.append(poll())

        self.app.wait_for.side_effect = observe
        smoke_capabilities.timeout_resume(self.app, "session")
        with closing(sqlite3.connect(self.store)) as db:
            for origin, delivered in (("user", 7), ("loop_wake", None), ("loop_wake", 7)):
                with db:
                    db.execute("UPDATE prompt_submissions SET session_id='session', origin=?", (origin,))
                    db.execute("UPDATE wait_leases SET resume_delivered_at=?", (delivered,))
                smoke_capabilities.timeout_resume(self.app, "session")
        self.assertEqual(states, [False, False, False, True])

    def test_timeout_drains_only_earlier_host_wakes(self):
        with closing(sqlite3.connect(self.store)) as db, db:
            db.executescript("""
                CREATE TABLE wait_leases(id, session_id, status, resume_delivered_at);
                CREATE TABLE prompt_submissions(id, session_id, origin, admission_seq);
                INSERT INTO wait_leases VALUES ('lease', 'session', 'timed_out', NULL);
                INSERT INTO prompt_submissions VALUES ('earlier', 'session', 'loop_wake', 1);
            """)
        turn = dict(pending=True, id="pending", session_id="session")
        self.app.request.side_effect = [turn, {}]
        smoke_capabilities.timeout_resume(self.app, "session")
        self.assertEqual(self.app.request.call_args.args[0], "/harness/llm/respond")
        self.assertEqual(self.app.request.call_args.args[1]["id"], "pending")
        for key, origin in (("earlier", "user"), ("lease", "loop_wake")):
            with closing(sqlite3.connect(self.store)) as db, db:
                db.execute("UPDATE prompt_submissions SET id=?, origin=?", (key, origin))
            self.app.request.side_effect = [turn]
            with self.assertRaises(RuntimeError):
                smoke_capabilities.timeout_resume(self.app, "session")

    def test_external_write_needs_permission_denial_bound_to_this_execution(self):
        self.prepare()
        target = self.root / "outside"
        for defect in ("foreign", "no denial", None):
            def record(call):
                with closing(sqlite3.connect(self.store)) as db, db:
                    db.execute("INSERT INTO invocation_receipts VALUES ('session', ?, 'completed', 1)", (call,))
                marker = dict(call="other" if defect == "foreign" else call,
                              errno=0 if defect == "no denial" else errno.EACCES)
                (self.project / f".write-boundary-{call}.json").write_text(json.dumps(marker))

            self.responses = [record]
            args = self.app, "session", {"id": "turn"}, self.project, target
            if defect:
                with self.assertRaisesRegex(RuntimeError, "permission boundary"):
                    verify_ungranted_write(*args)
            else:
                verify_ungranted_write(*args)
            self.assertEqual(list(self.project.iterdir()), [])
            self.assertFalse(target.exists())
        [retained] = self.root.glob("write-boundary-*.json")
        self.assertEqual(json.loads(retained.read_text())["errno"], errno.EACCES)
