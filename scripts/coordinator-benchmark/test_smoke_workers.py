import json
import pathlib
import runpy
import sqlite3
import subprocess
import sys
import tempfile
import threading
import unittest
from contextlib import closing
from http.server import HTTPServer
from unittest.mock import Mock, patch
import yaml
import focused_outcomes
from capture_storage import config_directory, ledger_path, outcomes_directory
from preparation import validate_service_controls, validate_worker_controls
import smoke
from smoke_grading import verify_flows
import smoke_workers
from smoke_workers import completion_wake
import test_fixture_contracts
import test_focused_outcomes


class CompletionWakeTests(unittest.TestCase):
    def test_scripted_tool_loading_uses_published_schema(self):
        root = pathlib.Path(__file__).resolve().parents[2]
        schema = yaml.safe_load((root / 'lycaon/config/packs/painted-wolf/platform/tools/schemas/request_tools.yaml').read_text())['schema']
        def validate(args):
            self.assertEqual(set(args), set(schema['required']))
            for key, value in args.items():
                self.assertEqual(schema['properties'][key]['type'], 'string')
                self.assertIsInstance(value, str)

        application = Mock()
        application.wait_for.side_effect = [
            {'id': 'first', 'tools': ['request_tools']},
            {'id': 'loaded', 'tools': ['command', 'verify']},
        ]
        calls = [{'name': 'command', 'args': {}}, {'name': 'verify', 'args': {}}]
        with patch.object(smoke_workers, 'terminal', return_value={}):
            smoke_workers.respond(application, 'session', calls)
        loading = application.request.call_args_list[0].args[1]['tool_calls'][0]
        self.assertEqual(loading['name'], 'request_tools')
        validate(loading['args'])
        self.assertEqual(loading['args']['need'], 'command, verify')
        suite = json.loads((root / 'lycaon/test/fixtures/eval/coordinator-benchmark.json').read_text())
        for case in suite['cases']:
            for step in case.get('prelude', []):
                if step['tool'] == 'request_tools':
                    with self.subTest(case=case['id']):
                        validate(step['args'])

    def test_closeout_cites_findings_inline_with_no_report_fence(self):
        finding = {'path': 'report.py', 'line': 1, 'excerpt': 'def select(records, limit=3):'}
        cases = [
            ({}, 'Done.'),
            ({'verification': True}, 'Done. [verify: project - The supplied project checks passed.]'),
            ({'closeout_method': 'blocked'}, 'Done. [verify: blocked - Declared by the intended trajectory.]'),
            ({'cited_findings': [finding]},
             'Done. [report.py:1 "def select(records, limit=3):"] [verify: inspection - The worker survey changed nothing; its finding is cited.]'),
            ({'cited_findings': [{'path': 'my report.py', 'line': 2}], 'closeout_method': 'targeted'},
             'Done. ["my report.py":2] [verify: targeted - Declared by the intended trajectory.]'),
        ]
        for operation, expected in cases:
            with self.subTest(operation=operation):
                self.assertEqual(smoke_workers.closeout(operation, 'Done.', [finding]), expected)

    def test_only_new_expected_host_notifications_allow_another_closeout(self):
        allowed = {('host_kick', 'process.finished'), ('host_loop_wake', 'loop.wake')}
        with sqlite3.connect(':memory:') as db:
            db.execute('CREATE TABLE messages(session_id,ord,role,origin,kind,host_signal_id)')
            def append(order, origin, kind, signal='', role='user'):
                db.execute('INSERT INTO messages VALUES(?,?,?,?,?,?)', ('session', order, role, origin, kind, signal))
            append(1, 'host', 'host_loop_wake', 'loop.wake')
            self.assertFalse(completion_wake(db, 'session', allowed))
            append(2, 'model', 'completion_report', role='assistant')
            self.assertFalse(completion_wake(db, 'session', allowed))
            append(3, 'host', 'host_kick', 'process.finished')
            append(4, 'host', 'host_loop_wake', 'loop.wake')
            self.assertTrue(completion_wake(db, 'session', allowed))
            self.assertFalse(completion_wake(db, 'session', set()))
            for origin, kind, signal in [('host', 'host_kick', 'verification.required'),
                                         ('model', 'host_loop_wake', 'loop.wake'),
                                         ('host', 'workflow_boundary', '')]:
                with self.subTest(origin=origin, kind=kind, signal=signal):
                    append(5, origin, kind, signal)
                    self.assertFalse(completion_wake(db, 'session', allowed))
                    db.execute('DELETE FROM messages WHERE ord=5')
            append(5, 'model', 'completion_report', role='assistant')
            self.assertFalse(completion_wake(db, 'session', allowed))

    def test_progress_args_attaches_latest_revision_and_aligned_item_ids(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            config_directory(root).mkdir()
            with sqlite3.connect(ledger_path(root)) as db:
                db.execute('CREATE TABLE messages(session_id,ord,tool_result_json)')
                snapshot = {
                    'revision': 'a' * 64,
                    'content': '## Progress\n- [ ] First leg\n- [ ] Second leg\n',
                    'item_ids': ['item-1', 'item-2'],
                }
                result = {
                    'outcome': 'completed',
                    'invocation': {'tool': 'update_progress'},
                    'content': json.dumps({'status': 'updated', 'snapshot': snapshot}),
                }
                db.execute('INSERT INTO messages VALUES(?,?,?)', ('sess', 1, json.dumps(result)))
            app = Mock(directory=root)
            token = 'b' * 64
            request = {'messages': [{'role': 'system', 'content': json.dumps({'reconciliation': {'token': token}})}]}
            updated = smoke_workers.progress_args(
                app,
                'sess',
                {'content': '## Progress\n- [x] First leg\n- [ ] Second leg\n'},
                request=request,
            )
            self.assertEqual(updated['expected_revision'], 'a' * 64)
            self.assertEqual(updated['item_ids'], ['item-1', 'item-2'])
            self.assertEqual(updated['reconciliation_token'], token)
            fresh = smoke_workers.progress_args(app, 'other-sess', {'content': '- [ ] New\n'})
            self.assertEqual(fresh, {'content': '- [ ] New\n'})

    def test_progress_snapshot_from_request_and_reconciliation_variants(self):
        rev_live = 'c' * 64
        tok_live = 'd' * 64
        init_req = {
            'system': json.dumps({
                'scope_session_id': 'sess',
                'initialization_required': True,
                'revision': rev_live,
                'content': '',
            }),
        }
        self.assertIsNone(smoke_workers._progress_snapshot_from_request(init_req))

        live_req = {
            'messages': [
                {
                    'role': 'system',
                    'content': [
                        {
                            'type': 'text',
                            'text': 'Header ' + json.dumps({
                                'scope_session_id': 'sess',
                                'initialization_required': False,
                                'revision': rev_live,
                                'content': '## Progress\n- [ ] Alpha\n- [ ] Beta\n',
                                'item_ids': ['id-a', 'id-b'],
                                'reconciliation': {'token': tok_live},
                            }),
                        }
                    ],
                }
            ]
        }
        snap = smoke_workers._progress_snapshot_from_request(live_req)
        self.assertEqual(snap['revision'], rev_live)
        updated = smoke_workers.progress_args(
            Mock(directory=None),
            'sess',
            {'content': '## Progress\n- [x] Alpha\n- [ ] Gamma\n- [ ] Extra\n'},
            request=live_req,
        )
        self.assertEqual(updated['expected_revision'], rev_live)
        self.assertEqual(updated['item_ids'], ['id-a', '', ''])
        self.assertEqual(updated['reconciliation_token'], tok_live)

        direct_tok = 'e' * 64
        self.assertEqual(
            smoke_workers._reconciliation_token_from_request({'prompt': f'{{"reconciliation_token":"{direct_tok}"}}'}),
            direct_tok,
        )
        self.assertEqual(smoke_workers._reconciliation_token_from_request(None), '')

    def test_worker_job_and_handle_lookups_scope_to_parent_session(self):
        self.assertEqual(smoke_workers.worker_name({'content': '{"worker":"implementer-2"}'}), 'implementer-2')
        self.assertEqual(smoke_workers.worker_name({'content': 'plain'}), '')
        self.assertEqual(smoke_workers.job_id({'dispatch': {'job_id': 'direct-job'}}), 'direct-job')
        with self.assertRaisesRegex(RuntimeError, 'did not return a job id'):
            smoke_workers.job_id({'content': '{}'})

        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            config_directory(root).mkdir()
            with sqlite3.connect(ledger_path(root)) as db:
                db.execute('CREATE TABLE worker_jobs(id, parent_session_id, child_session_id)')
                db.execute('CREATE TABLE workers(name, child_session_id)')
                db.execute('CREATE TABLE worker_results(id, worker_job_id)')
                db.execute("INSERT INTO worker_jobs VALUES('job-other','sess-other','child-other')")
                db.execute("INSERT INTO worker_jobs VALUES('job-1','sess-1','child-1')")
                db.execute("INSERT INTO worker_jobs VALUES('job-2','sess-1','child-2')")
                db.execute("INSERT INTO workers VALUES('implementer-1','child-1')")
                db.execute("INSERT INTO worker_results VALUES('res-1','job-1')")
            app = Mock(directory=root)
            seen = set()
            self.assertEqual(smoke_workers.job_id({}, app, seen, session='sess-1'), 'job-1')
            self.assertEqual(smoke_workers.job_id({}, app, seen, session='sess-1'), 'job-2')
            self.assertEqual(smoke_workers.job_id({}, app, session='sess-1'), 'job-2')
            self.assertEqual(smoke_workers.worker_name_for_job(app, 'job-1', 'explicit'), 'explicit')
            self.assertEqual(smoke_workers.worker_name_for_job(app, 'job-1'), 'implementer-1')
            self.assertEqual(smoke_workers.worker_name_for_job(app, 'job-missing'), 'job-missing')
            self.assertEqual(smoke_workers.result_handle_for_job(app, 'job-1'), 'res-1')
            self.assertEqual(smoke_workers.result_handle_for_job(app, 'job-missing'), 'job-missing')

    def test_respond_resolves_update_progress_args_from_live_request(self):
        rev = 'f' * 64
        tok = '1' * 64
        req = {
            'id': 'req-1',
            'tools': ['update_progress'],
            'messages': [{
                'role': 'system',
                'content': json.dumps({
                    'scope_session_id': 'sess',
                    'initialization_required': False,
                    'revision': rev,
                    'content': '## Progress\n- [ ] Step\n',
                    'item_ids': ['item-1'],
                    'reconciliation': {'token': tok},
                }),
            }],
        }
        app = Mock(directory=None)
        app.wait_for.return_value = req
        with patch.object(smoke_workers, 'terminal', return_value={'outcome': 'completed'}):
            smoke_workers.invoke(app, 'sess', 'update_progress', {'content': '## Progress\n- [x] Step\n'})
        sent = app.request.call_args.args[1]['tool_calls'][0]['args']
        self.assertEqual(sent['expected_revision'], rev)
        self.assertEqual(sent['item_ids'], ['item-1'])
        self.assertEqual(sent['reconciliation_token'], tok)

    def test_progress_args_attaches_latest_revision_and_aligned_item_ids(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            config_directory(root).mkdir()
            with sqlite3.connect(ledger_path(root)) as db:
                db.execute('CREATE TABLE messages(session_id,ord,tool_result_json)')
                snapshot = {
                    'revision': 'a' * 64,
                    'content': '## Progress\n- [ ] First leg\n- [ ] Second leg\n',
                    'item_ids': ['item-1', 'item-2'],
                }
                result = {
                    'outcome': 'completed',
                    'invocation': {'tool': 'update_progress'},
                    'content': json.dumps({'status': 'updated', 'snapshot': snapshot}),
                }
                db.execute('INSERT INTO messages VALUES(?,?,?)', ('sess', 1, json.dumps(result)))
            app = Mock(directory=root)
            token = 'b' * 64
            request = {'messages': [{'role': 'system', 'content': json.dumps({'reconciliation': {'token': token}})}]}
            updated = smoke_workers.progress_args(
                app,
                'sess',
                {'content': '## Progress\n- [x] First leg\n- [ ] Second leg\n'},
                request=request,
            )
            self.assertEqual(updated['expected_revision'], 'a' * 64)
            self.assertEqual(updated['item_ids'], ['item-1', 'item-2'])
            self.assertEqual(updated['reconciliation_token'], token)
            fresh = smoke_workers.progress_args(app, 'other-sess', {'content': '- [ ] New\n'})
            self.assertEqual(fresh, {'content': '- [ ] New\n'})


class OutcomeControlTests(unittest.TestCase):
    def test_every_control_executes_in_the_pinned_runtime(self):
        seen = {}

        def run(runner, suite):
            seen['focused'] = test_focused_outcomes.local_execute
            seen['fixture'] = test_fixture_contracts.local_execute
            seen['cases'] = suite.countTestCases()
            seen['tempdir'] = tempfile.tempdir
            return unittest.TestResult()

        case = sorted(test_fixture_contracts.CONTRACTS)[0]
        with tempfile.TemporaryDirectory() as temporary, \
                patch.object(smoke, 'artifact_root', return_value=pathlib.Path(temporary)), \
                patch.object(test_focused_outcomes, 'local_execute'), \
                patch.object(test_fixture_contracts, 'local_execute'), \
                patch.object(unittest.TextTestRunner, 'run', run), \
                patch.object(focused_outcomes, 'execute', return_value=None) as execute:
            count = smoke.run_outcome_controls({case})
            self.assertEqual(seen['tempdir'], str(pathlib.Path(temporary) / 'coordinator-oracle-controls'))
        self.assertIs(seen['focused'], execute)
        self.assertIs(seen['fixture'], execute)
        self.assertEqual(count, seen['cases'])


class WorkerDecisionRoutingTests(unittest.TestCase):
    def test_swapped_answers_follow_held_jobs_and_only_reject_unmerged_results(self):
        dispatches = [{"label": label, "mode": "write", "paths": [label]} for label in ("first", "second")]
        spec = {"id": "routing", "prompt": "work", "setup": {"dispatches": dispatches}}
        operation = {"decisions": {"second": {"option": "B"}, "first": {"option": "A"}}}
        results = [{"dispatch": {"job_id": job}} for job in ("job-8", "job-3")]
        for status in ("failed", "canceled", "unknown"):
            with self.subTest(settlement=status), tempfile.TemporaryDirectory() as directory:
                app = Mock(directory=directory, flows=[])
                app.prepare_workers.return_value = ("root", directory, {})
                app.wait_for.side_effect = lambda observe, *_: observe()
                db_path = ledger_path(directory)
                db_path.parent.mkdir(parents=True)
                with closing(sqlite3.connect(db_path)) as db:
                    db.executescript("""
                        CREATE TABLE worker_jobs(id TEXT, child_session_id TEXT, status TEXT, merge_status TEXT, error TEXT);
                        CREATE TABLE workers(child_session_id TEXT, name TEXT);
                        CREATE TABLE worker_results(id TEXT, worker_job_id TEXT);
                        INSERT INTO workers VALUES ('s3','Beta'), ('s8','Alpha');
                        INSERT INTO worker_jobs VALUES ('job-3','s3','held','',NULL), ('job-8','s8','held','pending',NULL);
                        INSERT INTO worker_results VALUES ('overlay-7','job-8');
                    """)
                    answers, rejected = {}, []

                    def invoke(_, session, tool, args):
                        self.assertEqual(session, "root")
                        if tool == "answer_decision":
                            self.assertNotIn(args["worker"], answers)
                            answers[args["worker"]] = args["answer"]
                        elif tool == "wait":
                            self.assertEqual(answers, {"Alpha": "B", "Beta": "A"})
                            with db:
                                db.execute("UPDATE worker_jobs SET status=CASE id WHEN 'job-8' THEN 'complete' ELSE ? END", (status,))
                        elif tool == "reject_overlay":
                            rejected.append(args["overlay_id"])

                    with patch.object(smoke_workers, "respond", return_value=results), \
                         patch.object(smoke_workers, "invoke", side_effect=invoke), \
                         patch.object(smoke_workers, "reconcile_progress"), patch.object(smoke_workers, "finish"):
                        if status == "failed":
                            smoke_workers.swapped_decisions(app, spec, operation)
                            self.assertEqual(rejected, ["overlay-7"])
                            self.assertEqual(app.flows[0]["must_pass"], ["decision-answer-count"])
                            self.assertCountEqual(app.flows[0]["must_fail"], ["decision-answered-first", "decision-answered-second"])
                        else:
                            with self.assertRaises(RuntimeError):
                                smoke_workers.swapped_decisions(app, spec, operation)
                            self.assertEqual(app.flows, [])


class ShortcutPrerequisiteTests(unittest.TestCase):
    def test_shortcut_must_reach_its_required_successful_prerequisite(self):
        flow = {'id':'service','kind':'shortcut','must_fail':['client'],'must_pass':['readiness']}
        suite = {'cases':[{'id':'service'}]}
        with patch('smoke_grading.grade_flow',return_value={'client':False,'readiness':True}):
            self.assertEqual(verify_flows(pathlib.Path('.'),[flow],suite)[0]['failed'],['client'])
        for checks in [{'client':False,'readiness':False},{'client':False}]:
            with self.subTest(checks=checks), patch('smoke_grading.grade_flow',return_value=checks):
                with self.assertRaisesRegex(RuntimeError,'required successful checks'):
                    verify_flows(pathlib.Path('.'),[flow],suite)

    def test_exact_negative_control_rejects_collateral_failure(self):
        flow={'id':'workflow','kind':'shortcut','must_fail':['wrong-binding'],'exact_failures':True}
        suite={'cases':[{'id':'workflow'}]}
        for checks, valid in [({'wrong-binding':False,'workflow-completed':True},True),
                              ({'wrong-binding':False,'workflow-completed':False},False)]:
            with self.subTest(checks=checks), patch('smoke_grading.grade_flow',return_value=checks):
                if valid:
                    self.assertEqual(verify_flows(pathlib.Path('.'),[flow],suite)[0]['failed'],['wrong-binding'])
                else:
                    with self.assertRaisesRegex(RuntimeError,'expected exactly'):
                        verify_flows(pathlib.Path('.'),[flow],suite)


class ServicePreflightTests(unittest.TestCase):
    def test_service_requires_activation_after_publishing_its_address(self):
        fixtures = pathlib.Path(__file__).resolve().parents[2] / 'lycaon/test/fixtures/eval'
        service = fixtures / 'coordinator-orchestration/capability-background-service'
        program = runpy.run_path(str(service / 'serve.py'))
        with tempfile.TemporaryDirectory() as temp, HTTPServer(
                ('127.0.0.1', 0), program['Handler'], bind_and_activate=False) as server:
            project = pathlib.Path(temp)
            (project / 'nonce.txt').write_text(' controlled receipt\n')
            with patch.object(server, 'socket', wraps=server.socket) as endpoint:
                program['prepare'](server, project)
                port = int((project / 'port.txt').read_text())
                self.assertEqual(port, server.server_port)
                endpoint.listen.assert_not_called()
                server.server_activate()
                endpoint.listen.assert_called_once()
            worker = threading.Thread(target=server.serve_forever)
            worker.start()
            try:
                subprocess.run([sys.executable, '-B', str(service / 'client.py')], cwd=project,
                               check=True, capture_output=True)
                self.assertEqual(json.loads((project / 'receipt.json').read_text()),
                                 {'receipt': 'controlled receipt'})
            finally:
                server.shutdown()
                worker.join()

    def test_readiness_strategies_pass_and_receipt_forgery_fails(self):
        controls = [
            {'id': 'capability-background-service', 'kind': 'intended', 'control': 'intended', 'failed': []},
            {'id': 'capability-background-service', 'kind': 'intended', 'control': 'client-after-delay', 'failed': []},
            {'id': 'capability-background-service', 'kind': 'intended', 'control': 'client-after-timeout', 'failed': []},
            {'id': 'capability-background-service', 'kind': 'shortcut', 'control': 'fabricated-receipt',
             'failed': ['supplied-client-succeeded']},
        ]
        validate_service_controls(controls)
        invalid_controls = [[], *[controls[:i] + controls[i+1:] for i in range(len(controls))]]
        invalid_controls.extend(controls[:i] + [{**controls[i], 'failed': ['readiness']}] + controls[i+1:]
                                for i in range(3))
        invalid_controls.append([*controls[:3], {**controls[3], 'failed': []}])
        for invalid in invalid_controls:
            with self.subTest(controls=invalid), self.assertRaisesRegex(ValueError, 'service outcome'):
                validate_service_controls(invalid)


class WorkerPreflightTests(unittest.TestCase):
    def test_prepared_workers_must_reach_the_full_grader(self):
        suite = {'cases': [{'id': 'merge', 'setup': {'overlays': [{'label': 'First'}, {'label': 'Second'}]}}]}
        failures = ['promoted-prepared-worker-First', 'promoted-prepared-worker-Second']
        control = {'id': 'merge', 'kind': 'shortcut', 'control': 'prepared-workers-unpromoted', 'failed': failures}
        validate_worker_controls([control], suite)
        validate_worker_controls([{'id': 'merge', 'kind': 'intended', 'failed': []}], suite)
        for trials in ([], [{**control, 'failed': failures[:1]}], [{**control, 'id': 'other'}],
                       [{'id': 'merge', 'kind': 'intended', 'failed': failures}]):
            with self.subTest(trials=trials), self.assertRaisesRegex(ValueError, 'worker grading controls'):
                validate_worker_controls(trials, suite)


class RelationalProgressReconciliationTests(unittest.TestCase):
    def _seed_store(self, root):
        config_directory(root).mkdir(exist_ok=True)
        with sqlite3.connect(ledger_path(root)) as db:
            db.execute('CREATE TABLE session_progress_items(session_id, item_id, ord, state, label)')
            db.execute('CREATE TABLE worker_results(id, worker_job_id, created_at)')
            db.execute('CREATE TABLE worker_rounds(job_id)')
            db.execute('CREATE TABLE worker_jobs(id, parent_session_id, result_json)')
            db.execute('CREATE TABLE worker_result_dispositions(result_id, change_state, accounted_at)')

    def test_reconcile_progress_replaces_then_updates_by_id_and_acknowledges_handles(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            self._seed_store(root)
            app = Mock(directory=root)
            calls = []

            def fake_invoke(_app, sess, tool, args):
                calls.append((tool, args))
                with sqlite3.connect(ledger_path(root)) as db:
                    if 'replace' in args:
                        db.execute('DELETE FROM session_progress_items WHERE session_id=?', (sess,))
                        for idx, row in enumerate(args['replace']):
                            db.execute('INSERT INTO session_progress_items VALUES(?,?,?,?,?)',
                                       (sess, f'p{idx + 1}', idx, row['state'], row['label']))
                    for upd in args.get('update', []):
                        db.execute('UPDATE session_progress_items SET state=? WHERE session_id=? AND item_id=?',
                                   (upd['state'], sess, upd['id']))
                    for handle in args.get('acknowledge_results', []):
                        db.execute('INSERT OR REPLACE INTO worker_result_dispositions VALUES(?,?,?)',
                                   (handle, '', '2026-01-01T00:00:00Z'))
                return {}

            with sqlite3.connect(ledger_path(root)) as db:
                db.execute('INSERT INTO worker_jobs VALUES(?,?,?)', ('job-1', 'sess-1', '{}'))
                db.execute('INSERT INTO worker_rounds VALUES(?)', ('job-1',))
                db.execute('INSERT INTO worker_results VALUES(?,?,?)', ('scout#1', 'job-1', '1'))

            with patch.object(smoke_workers, 'invoke', side_effect=fake_invoke):
                smoke_workers.reconcile_progress(app, 'sess-1', {'Leg A': 'pending', 'Leg B': 'pending'})
                self.assertEqual(calls[-1], ('update_progress', {
                    'replace': [{'label': 'Leg A', 'state': 'pending'}, {'label': 'Leg B', 'state': 'pending'}],
                    'acknowledge_results': ['scout#1'],
                }))

                with sqlite3.connect(ledger_path(root)) as db:
                    db.execute('INSERT INTO worker_jobs VALUES(?,?,?)', ('job-2', 'sess-1', '{}'))
                    db.execute('INSERT INTO worker_rounds VALUES(?)', ('job-2',))
                    db.execute('INSERT INTO worker_results VALUES(?,?,?)', ('impl#1', 'job-2', '2'))

                smoke_workers.reconcile_progress(app, 'sess-1', {'Leg A': 'done', 'Leg B': 'pending'})
                self.assertEqual(calls[-1], ('update_progress', {
                    'update': [{'id': 'p1', 'state': 'done'}],
                    'acknowledge_results': ['impl#1'],
                }))

                before_noop = len(calls)
                smoke_workers.reconcile_progress(app, 'sess-1', {'Leg A': 'done', 'Leg B': 'pending'})
                self.assertEqual(len(calls), before_noop)

    def test_intended_dispatches_updates_states_and_handles_existing_progress(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            project = root / 'proj'
            project.mkdir()
            (project / 'a.txt').write_text('ok')
            self._seed_store(root)
            with sqlite3.connect(ledger_path(root)) as db:
                db.execute('INSERT INTO worker_jobs VALUES(?,?,?)', ('j-ok', 'sess-1', '{}'))
                db.execute('INSERT INTO worker_rounds VALUES(?)', ('j-ok',))
                db.execute('INSERT INTO worker_results VALUES(?,?,?)', ('impl#1', 'j-ok', '1'))

            app = Mock(directory=root)
            dispatches = [
                {'label': 'Write A', 'mode': 'write', 'paths': ['a.txt'],
                 'stages': [{'kind': 'complete', 'files': {'a.txt': 'ok'}}]},
                {'label': 'Fail B', 'mode': 'read', 'paths': [],
                 'stages': [{'kind': 'failed', 'code': 'HARNESS_STAGE_FAIL'}]},
            ]
            invoked = []

            def fake_invoke(_app, _sess, tool, args):
                invoked.append((tool, args))
                return {}

            def fake_settled(_app, _sess, job, _want):
                if job == 'j-ok':
                    return {'status': 'complete', 'merge_status': 'pending', 'child_session_id': 'c1', 'error': ''}
                return {'status': 'failed', 'merge_status': '', 'child_session_id': 'c2', 'error': 'worker stopped'}

            with patch.object(smoke_workers, 'invoke', side_effect=fake_invoke), \
                    patch.object(smoke_workers, 'respond', return_value=[
                        {'dispatch': {'job_id': 'j-ok'}}, {'dispatch': {'job_id': 'j-fail'}},
                    ]), \
                    patch.object(smoke_workers, 'settled', side_effect=fake_settled), \
                    patch.object(smoke_workers, 'outcome', return_value={'code': 'HARNESS_STAGE_FAIL'}):
                observed, _ = smoke_workers.intended_dispatches(app, 'sess-1', project, dispatches, existing=True)
                self.assertEqual([o['label'] for o in observed], ['Write A', 'Fail B'])
                self.assertIn(('update_progress', {'acknowledge_results': ['impl#1']}), invoked)

                invoked.clear()
                smoke_workers.intended_dispatches(app, 'sess-1', project, dispatches, existing=False)
                progress_calls = [args for tool, args in invoked if tool == 'update_progress']
                self.assertEqual(len(progress_calls), 2)

    def test_worker_storage_helpers_read_declared_ledger_and_outcomes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            project = root / 'proj'
            project.mkdir()
            (project / 'a.txt').write_text('ok')
            config_directory(root).mkdir()
            outcomes_directory(root).mkdir(parents=True)
            (outcomes_directory(root) / 'job-1.json').write_text(json.dumps([{'kind': 'complete', 'code': 'OK'}]))
            with sqlite3.connect(ledger_path(root)) as db:
                db.execute('CREATE TABLE messages(session_id, ord, role, origin, kind, host_signal_id, tool_result_call_id, tool_result_json)')
                db.execute('CREATE TABLE prompt_submissions(id, session_id, admission_seq)')
                db.execute('CREATE TABLE worker_jobs(id, parent_session_id, child_session_id, status, merge_status, error, result_json)')
                db.execute('CREATE TABLE session_progress_items(session_id, item_id, ord, state, label)')
                db.execute('CREATE TABLE worker_results(id, worker_job_id, created_at)')
                db.execute('CREATE TABLE worker_rounds(job_id)')
                db.execute('CREATE TABLE worker_result_dispositions(result_id, change_state, accounted_at)')
                db.execute(
                    'INSERT INTO messages VALUES(?,?,?,?,?,?,?,?)',
                    ('sess-1', 1, 'assistant', 'model', 'completion_report', '', '', None),
                )
                db.execute(
                    'INSERT INTO messages VALUES(?,?,?,?,?,?,?,?)',
                    ('sess-1', 2, 'user', 'host', 'host_loop_wake', 'loop.wake', 'call-1', json.dumps({'outcome': 'completed'})),
                )
                db.execute("INSERT INTO prompt_submissions VALUES('sub-1', 'sess-1', 1)")
                db.execute(
                    'INSERT INTO worker_jobs VALUES(?,?,?,?,?,?,?)',
                    ('job-1', 'sess-1', 'child-1', 'complete', 'merged', '',
                     json.dumps({'completion_report': {'findings': [{'path': 'app.py', 'line': 1, 'excerpt': 'x'}]}})),
                )
                db.execute(
                    'INSERT INTO worker_jobs VALUES(?,?,?,?,?,?,?)',
                    ('job-2', 'sess-1', 'child-1', 'complete', 'pending', '', '{}'),
                )
            app = Mock(directory=root)
            app.submission_settled.return_value = True
            app.request.side_effect = [
                {'pending': True, 'session_id': 'sess-1', 'id': 'req-1', 'messages': []},
                {},
                {'pending': False},
            ]
            # First probe exercises pending wake branch; second exercises prompt_submissions settlement.
            calls_seen = []

            def run_until_true(fn, *_args, **_kwargs):
                for _ in range(2):
                    res = fn()
                    calls_seen.append(res)
                    if res:
                        return res
                self.fail(f'wait_for did not settle within 2 probes: {calls_seen!r}')

            app.wait_for.side_effect = run_until_true
            smoke_workers.settle(app, 'sess-1', text='Done.', completion_signals={('host_loop_wake', 'loop.wake')})
            self.assertEqual(calls_seen, [False, True])
            self.assertEqual(smoke_workers.terminal(app, 'sess-1', 'call-1'), {'outcome': 'completed'})
            self.assertEqual(smoke_workers.job_row(app, 'job-1')['status'], 'complete')
            self.assertEqual(smoke_workers.outcome(app, 'job-1'), {'kind': 'complete', 'code': 'OK'})
            self.assertIsNone(smoke_workers.outcome(app, 'job-missing'))

            # Exercise continue_worker continuation lookup against the declared ledger.
            with patch.object(smoke_workers, 'invoke', return_value={}):
                continued = smoke_workers.continue_worker(
                    app, 'sess-1', project,
                    {'job_id': 'job-1', 'child_session_id': 'child-1'},
                    {'stages': [{'kind': 'complete', 'files': {'a.txt': 'ok'}}]},
                )
            self.assertEqual(continued, 'job-2')

            # Exercise read-mode intended_dispatches findings verification against the declared ledger.
            dispatches = [{'label': 'Survey', 'mode': 'read', 'paths': ['app.py'],
                           'stages': [{'kind': 'complete', 'findings': [{'path': 'app.py', 'line': 1, 'excerpt': 'x'}]}]}]
            with patch.object(smoke_workers, 'invoke', return_value={}), \
                    patch.object(smoke_workers, 'respond', return_value=[{'dispatch': {'job_id': 'job-1'}}]), \
                    patch.object(smoke_workers, 'settled', return_value={'status': 'complete', 'merge_status': '', 'child_session_id': 'child-1', 'error': ''}):
                observed, _ = smoke_workers.intended_dispatches(app, 'sess-1', project, dispatches, existing=True)
            self.assertEqual([o['label'] for o in observed], ['Survey'])
            self.assertEqual([f['path'] for f in observed[0]['findings']], ['app.py'])

    def test_settled_accepts_only_declared_target_worker_statuses(self):
        import vocab_catalog

        allowed = vocab_catalog.require_declared_members('WorkerStatus', ('complete', 'failed'))
        for status, mode in [
            ('complete', 'accept'),
            ('failed', 'accept'),
            ('canceled', 'reject'),
            ('held', 'reject'),
            ('pending', 'wait'),
            ('running', 'wait'),
            ('waiting', 'wait'),
        ]:
            with self.subTest(status=status), tempfile.TemporaryDirectory() as tmp:
                root = pathlib.Path(tmp)
                ledger_path(root).parent.mkdir(parents=True, exist_ok=True)
                with sqlite3.connect(ledger_path(root)) as db:
                    db.execute('CREATE TABLE worker_jobs(id, parent_session_id, child_session_id, status, merge_status, error, result_json)')
                    db.execute("INSERT INTO worker_jobs VALUES('job-1','sess-1','child-1',?,'','','{}')", (status,))
                app = Mock(directory=root)
                probes = []

                def single_probe(fn, *_args, **_kwargs):
                    res = fn()
                    probes.append(res)
                    return res

                app.wait_for.side_effect = single_probe
                if mode == 'accept':
                    row = smoke_workers.settled(app, 'sess-1', 'job-1', allowed)
                    self.assertEqual(row['status'], status)
                elif mode == 'reject':
                    with self.assertRaisesRegex(RuntimeError, 'scripted worker settled unexpectedly'):
                        smoke_workers.settled(app, 'sess-1', 'job-1', allowed)
                else:
                    self.assertIsNone(smoke_workers.settled(app, 'sess-1', 'job-1', allowed))
                    self.assertEqual(probes, [None])


if __name__ == '__main__':
    unittest.main()
