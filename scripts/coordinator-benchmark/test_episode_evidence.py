"""Typed evidence builders and acceptance-rule controls for episode evidence."""
import contextlib
import copy
import hashlib
import json
import pathlib
import sqlite3
import tempfile
import unittest
from unittest.mock import patch
import episode_evidence
from capture_storage import config_directory, ledger_path, outcomes_directory, projects_directory, write_ahead_log
from episode_evidence import verify_allowance, allowance_checks, verify_execution, final_grounding
from ledger import scripted_execution_errors, scripted_outcome
from snapshot import ROOT


def empty_facts():
    return {'version':2,'root_session_id':'root','project_id':'project','execution':None,'allowance':None,'workers':[],
            'effects':[],'promotions':{},'snapshots':{},'verification':[],'delivered_paths':[],
            'sessions':[{'id':'root','parent_id':'','messages':[],'invocations':[],'checkpoints':[],'workflows':[],'verdicts':[],'records':[],'waits':[]}]}


class EvidenceCase(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.addCleanup(self.temp.cleanup)
        self.root=pathlib.Path(self.temp.name)
        self.facts=empty_facts()
        mock=patch.object(episode_evidence,'path_for',return_value=self.root/'facts.json')
        mock.start();self.addCleanup(mock.stop)
        self.save()

    @property
    def session(self): return self.facts['sessions'][0]

    def save(self):
        (self.root/'facts.json').write_text(json.dumps(self.facts))

    def job_by_id(self, id_): return next(j for j in self.facts['workers'] if j['id']==id_)

    def tool_result(self, ord_): return next(m['tool_result'] for m in self.session['messages'] if m['ord']==ord_)


LEDGER_SCHEMA = '''
CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_session_id TEXT);
CREATE TABLE turns (id TEXT PRIMARY KEY, status TEXT NOT NULL);
CREATE TABLE session_turn_heads (session_id TEXT PRIMARY KEY, turn_id TEXT NOT NULL, closeout_attempt_id TEXT);
CREATE TABLE turn_attempt_closeouts (turn_attempt_id TEXT PRIMARY KEY, closeout_json TEXT);
CREATE TABLE prompt_submissions (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, origin TEXT NOT NULL, admission_seq INTEGER NOT NULL);
CREATE TABLE session_model_limits (session_id TEXT PRIMARY KEY, response_limit INTEGER NOT NULL, exhausted_attempt_id TEXT);
CREATE TABLE model_outputs (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, scripted INTEGER NOT NULL DEFAULT 0);
CREATE TABLE messages (
    id TEXT PRIMARY KEY, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT NOT NULL,
    origin TEXT NOT NULL, kind TEXT NOT NULL DEFAULT '', seq INTEGER NOT NULL DEFAULT 0, ord INTEGER NOT NULL DEFAULT 0,
    tool_calls_json TEXT, tool_result_json TEXT, progress_complete_json TEXT
);
CREATE TABLE invocation_receipts (
    id TEXT PRIMARY KEY, session_id TEXT NOT NULL, tool_call_id TEXT NOT NULL, tool_name TEXT NOT NULL,
    status TEXT NOT NULL, invoked INTEGER NOT NULL DEFAULT 0, source_verdict TEXT NOT NULL DEFAULT '',
    source_revision TEXT NOT NULL DEFAULT '', source_root_digest TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL, settled_at TEXT
);
CREATE TABLE checkpoints (
    id TEXT PRIMARY KEY, session_id TEXT NOT NULL, kind TEXT NOT NULL, status TEXT NOT NULL,
    created_at TEXT NOT NULL, payload_json TEXT
);
CREATE TABLE workflow_runs (
    id TEXT PRIMARY KEY, session_id TEXT NOT NULL, workflow_id TEXT NOT NULL,
    workflow_version TEXT NOT NULL, status TEXT NOT NULL, current_phase TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE TABLE workflow_verdict_operations (
    tool_call_id TEXT PRIMARY KEY, run_id TEXT NOT NULL, source_revision INTEGER NOT NULL,
    phase TEXT NOT NULL, status TEXT NOT NULL, evidence_json TEXT NOT NULL, response_json TEXT, created_at TEXT NOT NULL
);
CREATE TABLE worker_jobs (
    id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_session_id TEXT, child_session_id TEXT,
    source_tool_call_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, merge_status TEXT,
    error TEXT, scope_json TEXT, created_at TEXT NOT NULL
);
CREATE TABLE source_operations (
    id TEXT PRIMARY KEY, project_id TEXT NOT NULL, session_id TEXT NOT NULL, job_id TEXT NOT NULL,
    tool_call_id TEXT NOT NULL, tool_name TEXT NOT NULL, committed_ts TEXT NOT NULL,
    branch_id TEXT NOT NULL, origin TEXT NOT NULL
);
CREATE TABLE source_effects (
    operation_id TEXT NOT NULL, ordinal INTEGER NOT NULL, path TEXT NOT NULL,
    entry_kind TEXT NOT NULL, op TEXT NOT NULL
);
CREATE TABLE record_commits (
    session_id TEXT NOT NULL, operation_id TEXT NOT NULL, position INTEGER NOT NULL, tool_call_id TEXT NOT NULL,
    commit_outcome TEXT, end_outcome TEXT, created_at TEXT NOT NULL
);
CREATE TABLE wait_leases (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, tool_call_id TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE landed_changes (worker_job_id TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE source_snapshots (id TEXT PRIMARY KEY, roots_key TEXT NOT NULL, capture_quality TEXT NOT NULL);
CREATE TABLE source_snapshot_roots (snapshot_id TEXT NOT NULL, root_path TEXT NOT NULL, ordinal INTEGER NOT NULL, manifest_id TEXT NOT NULL);
CREATE TABLE source_snapshot_boundaries (snapshot_id TEXT NOT NULL, reason TEXT NOT NULL);
CREATE TABLE source_manifest_layout (manifest_id TEXT NOT NULL, chunk_id TEXT NOT NULL, first_path TEXT NOT NULL);
CREATE TABLE source_manifest_entries (chunk_id TEXT NOT NULL, path TEXT NOT NULL, sha256 TEXT NOT NULL, git_oid TEXT NOT NULL, identity TEXT NOT NULL);
'''


def seed_ledger(database, session, project_id='proj', populate=None):
    database.parent.mkdir(parents=True, exist_ok=True)
    with contextlib.closing(sqlite3.connect(database)) as db:
        db.executescript(LEDGER_SCHEMA)
        db.execute('INSERT INTO sessions VALUES (?, ?, ?)', (session, project_id, None))
        if populate:
            populate(db)
        db.commit()


class EpisodeExportTests(unittest.TestCase):
    def test_export_reads_captured_ledger_directly_and_compares_delivery(self):
        with tempfile.TemporaryDirectory() as temporary:
            capture = pathlib.Path(temporary)
            project = capture / 'delivery'
            (project / 'vendor').mkdir(parents=True)
            (project / '.yarn/cache').mkdir(parents=True)
            body = b'print("ok")\n'
            (project / 'app.py').write_bytes(body)
            (project / 'vendor/dep.py').write_bytes(b'ignored\n')
            (project / '.yarn/cache/pkg.js').write_bytes(b'ignored\n')
            sha = hashlib.sha256(body).hexdigest()
            git = hashlib.sha1(f'blob {len(body)}\0'.encode() + body).hexdigest()
            session = '00000000-0000-0000-0000-000000000001'
            child = '00000000-0000-0000-0000-000000000002'

            def populate(db):
                db.execute('INSERT INTO sessions VALUES (?, ?, ?)', (child, 'proj', session))
                db.execute("INSERT INTO turns VALUES ('turn-1', 'complete')")
                db.execute("INSERT INTO session_turn_heads VALUES (?, 'turn-1', 'att-1')", (session,))
                db.execute("INSERT INTO turn_attempt_closeouts VALUES ('att-1', ?)", (json.dumps({'output_id': 'out-1', 'content': 'Done.', 'visible': True}),))
                db.execute("INSERT INTO prompt_submissions VALUES ('sub-1', ?, 'user', 1)", (session,))
                db.execute("INSERT INTO session_model_limits VALUES (?, 2, 'att-2')", (session,))
                db.execute("INSERT INTO model_outputs VALUES ('o1', ?, 0), ('o2', ?, 0)", (session, session))
                db.execute(
                    'INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
                    ('m1', session, 'assistant', '', 'model', '', 1, 1, json.dumps([{'id': 'c1', 'name': 'verify'}]), None, None),
                )
                db.execute(
                    'INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
                    ('m2', session, 'tool', '', 'tool', '', 2, 2, None, json.dumps({'tool_call_id': 'c1', 'outcome': 'completed'}), None),
                )
                db.execute(
                    'INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
                    ('m3', session, 'assistant', '', 'host', 'progress_complete', 3, 3, None, None, json.dumps({'steps': [{'label': 'a', 'state': 'done'}]})),
                )
                db.execute(
                    'INSERT INTO invocation_receipts VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
                    ('inv-1', session, 'c1', 'verify', 'completed', 1, 'passed', 'snap-1', 'rk-1', '2026-09-07T12:00:00Z', '2026-09-07T12:00:01Z'),
                )
                db.execute(
                    'INSERT INTO checkpoints VALUES (?, ?, ?, ?, ?, ?)',
                    ('cp-1', session, 'tool_approval', 'approved', '2026-09-07T12:00:00Z',
                     json.dumps({'tool_call_id': 'c1', 'approval_plan': {'subject': {'kind': 'loopback_connect'}}})),
                )
                db.execute(
                    'INSERT INTO workflow_runs VALUES (?, ?, ?, ?, ?, ?, ?)',
                    ('run-1', session, 'wf', '1', 'complete', 'done', '2026-09-07T12:00:00Z'),
                )
                db.execute(
                    'INSERT INTO workflow_verdict_operations VALUES (?, ?, ?, ?, ?, ?, ?, ?)',
                    ('vc-1', 'run-1', 1, 'done', 'committed', json.dumps({'session_id': session, 'verdict': {'ok': True}}),
                     json.dumps({'Applied': True, 'Valid': True, 'Terminal': True}), '2026-09-07T12:00:00Z'),
                )
                db.execute(
                    'INSERT INTO worker_jobs VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
                    ('job-1', 'proj', session, child, 'c1', 'complete', 'merged', '', json.dumps({'mode': 'write', 'paths': ['app.py']}), '2026-09-07T12:00:00Z'),
                )
                db.execute(
                    'INSERT INTO source_operations VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)',
                    ('op-1', 'proj', session, 'job-1', 'c1', 'write', '2026-09-07T12:00:01Z', '', 'agent'),
                )
                started = {'status': 'applied', 'rows': [{'relation': 'workers', 'row_id': 'w-1', 'job_id': 'job-1', 'outcome': 'started'}]}
                refused = {'status': 'refused', 'relation': 'landings', 'refused': {'code': 'X'}}
                db.execute('INSERT INTO record_commits VALUES (?, ?, 1, ?, ?, NULL, ?)', (session, 'op-a', 'c1', json.dumps(started), '2026-09-07T12:00:00Z'))
                db.execute('INSERT INTO record_commits VALUES (?, ?, 1, ?, NULL, ?, ?)', (session, 'op-b', 'c2', json.dumps(refused), '2026-09-07T12:00:01Z'))
                db.execute("INSERT INTO wait_leases VALUES ('w1', ?, 'c3', 'resolved', '2026-09-07T12:00:01Z')", (session,))
                db.execute("INSERT INTO source_effects VALUES ('op-1', 1, 'app.py', 'file', 'write')")
                db.execute("INSERT INTO landed_changes VALUES ('job-1', '2026-09-07T12:00:02Z')")
                db.execute("INSERT INTO source_snapshots VALUES ('snap-1', 'rk-1', 'exact'), ('snap-2', 'rk-2', 'exact')")
                db.execute("INSERT INTO source_snapshot_roots VALUES ('snap-1', '/orig', 0, 'm-1'), ('snap-2', '/orig', 0, 'm-2')")
                db.execute("INSERT INTO source_manifest_layout VALUES ('m-1', 'ch-1', 'app.py'), ('m-2', 'ch-2', 'app.py')")
                db.execute('INSERT INTO source_manifest_entries VALUES (?, ?, ?, ?, ?)', ('ch-1', 'app.py', sha, '', 'hashed'))
                db.execute('INSERT INTO source_manifest_entries VALUES (?, ?, ?, ?, ?)', ('ch-2', 'app.py', '', git, 'index'))

            seed_ledger(ledger_path(capture), session, populate=populate)
            verify = projects_directory(capture) / 'proj/evidence' / session / 'tests/verify.jsonl'
            verify.parent.mkdir(parents=True)
            verify.write_text(json.dumps({'type': 'verify', 'slot': 'tests', 'run_id': session, 'verdict': 'passed'}) + '\n')

            facts = episode_evidence.export(capture, {'session_id': session, 'project_dir': str(project)}, ROOT)
            self.assertEqual(episode_evidence.read(capture, session), facts)
            self.assertEqual(facts['delivered_paths'], ['app.py'])
            self.assertTrue(facts['snapshots']['snap-1']['matches_delivered'])
            self.assertTrue(facts['snapshots']['snap-2']['matches_delivered'])
            self.assertEqual(facts['execution']['output_id'], 'out-1')
            self.assertEqual(facts['allowance']['exhausted_attempt_id'], 'att-2')
            self.assertEqual(len(facts['sessions']), 2)
            self.assertEqual(facts['workers'][0]['id'], 'job-1')
            root = episode_evidence.member(facts, session)
            self.assertEqual([(r['tool_call_id'], r['relation'], r['status'], r['job_id']) for r in root['records']],
                             [('c1', 'workers', 'applied', 'job-1'), ('c2', 'landings', 'refused', '')])
            self.assertEqual([w['status'] for w in root['waits']], ['resolved'])
            self.assertEqual(facts['promotions'], {'job-1': '2026-09-07T12:00:02Z'})
            self.assertEqual(len(facts['verification']), 1)
            with self.assertRaises(ValueError):
                episode_evidence.export(capture, {'session_id': 'not-a-session'}, ROOT)

    def test_export_rejects_corrupt_ledger_symlinks_and_concurrent_store_changes(self):
        session = '00000000-0000-0000-0000-000000000001'
        for fault in ['missing_root', 'cross_project', 'bad_allowance', 'bad_checkpoint', 'symlink_file', 'symlink_dir']:
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as temporary:
                capture = pathlib.Path(temporary)
                project = capture / 'delivery'
                project.mkdir()
                def populate(db):
                    if fault == 'cross_project':
                        db.execute('INSERT INTO sessions VALUES (?, ?, ?)', ('child', 'other', session))
                    elif fault == 'bad_allowance':
                        db.execute('INSERT INTO session_model_limits VALUES (?, 1, ?)', (session, 'att-1'))
                    elif fault == 'bad_checkpoint':
                        db.execute("INSERT INTO checkpoints VALUES ('cp-1', ?, 'tool_approval', 'approved', '2026-09-07T12:00:00Z', '{}')", (session,))
                seed_ledger(ledger_path(capture), 'other' if fault == 'missing_root' else session, populate=populate)
                if fault == 'symlink_file':
                    (project / 'a.py').write_text('x')
                    (project / 'link.py').symlink_to(project / 'a.py')
                elif fault == 'symlink_dir':
                    (project / 'sub').mkdir()
                    (project / 'linkdir').symlink_to(project / 'sub', target_is_directory=True)
                with self.assertRaises(ValueError):
                    episode_evidence.export(capture, {'session_id': session, 'project_dir': str(project)}, ROOT)
        # Missing revision inputs in source must be refused without falling back to the current checkout.
        with tempfile.TemporaryDirectory() as temporary:
            capture = pathlib.Path(temporary)
            project = capture / 'delivery'
            project.mkdir()
            seed_ledger(ledger_path(capture), session)
            with self.assertRaisesRegex(ValueError, 'scan-excludes catalog is unavailable'):
                episode_evidence.export(capture, {'session_id': session, 'project_dir': str(project)}, capture)
            scanners = capture / 'lycaon/config/runtime/scanners'
            scanners.mkdir(parents=True)
            (scanners / 'scan-excludes.yaml').write_text('version: 1\ngroups: [{id: engine, patterns: [.git]}]\n')
            with self.assertRaisesRegex(ValueError, 'overlay directory metadata is unavailable'):
                episode_evidence.export(capture, {'session_id': session, 'project_dir': str(project)}, capture)
            with self.assertRaisesRegex(ValueError, 'snapshot boundary vocabulary is unavailable'):
                episode_evidence.export(capture, {'session_id': session}, capture)
        # Unknown snapshot boundary reason must be refused rather than silently treated as non-budgeted.
        with tempfile.TemporaryDirectory() as temporary:
            capture = pathlib.Path(temporary)
            def bad_boundary(db):
                db.execute("INSERT INTO source_snapshots VALUES ('snap-bad', 'rk', 'exact')")
                db.execute("INSERT INTO source_snapshot_roots VALUES ('snap-bad', '/orig', 0, 'm-1')")
                db.execute("INSERT INTO source_snapshot_boundaries VALUES ('snap-bad', 'unknown_reason')")
            seed_ledger(ledger_path(capture), session, populate=bad_boundary)
            with self.assertRaisesRegex(ValueError, 'unknown snapshot boundary reason'):
                episode_evidence.export(capture, {'session_id': session}, ROOT)
        for fault in ['root', 'version', 'store', 'wal']:
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as temporary:
                capture = pathlib.Path(temporary)
                database = ledger_path(capture)
                seed_ledger(database, session)
                facts = empty_facts()
                facts['root_session_id'] = 'other' if fault == 'root' else session
                if fault == 'version':
                    facts['version'] = 99
                def mutate(*args, **kwargs):
                    if fault == 'store':
                        database.write_bytes(b'changed')
                    if fault == 'wal':
                        write_ahead_log(database).write_bytes(b'pending write')
                    return facts
                with patch.object(episode_evidence, '_read_ledger', side_effect=mutate):
                    with self.assertRaises(ValueError):
                        episode_evidence.export(capture, {'session_id': session}, capture)
                self.assertFalse(episode_evidence.path_for(capture, session).exists())


class AllowanceEvidenceTests(EvidenceCase):
    def setUp(self):
        super().setUp()
        self.case={'session_id':'root','status':'review_required','task_allowance':{'session_id':'root','limit':2,'completed':2}}
        self.facts['allowance']=copy.deepcopy(self.case['task_allowance'])
        self.save()

    def test_last_response_can_finish_without_exhaustion(self):
        verify_allowance(self.root,self.case,2)
        self.assertTrue(allowance_checks(self.case)[0]['passed'])

    def test_next_request_requires_recorded_exhaustion(self):
        self.facts['allowance']['exhausted_attempt_id']='attempt'
        self.save()
        with self.assertRaises(ValueError):verify_allowance(self.root,self.case,2)
        self.case['task_allowance']['exhausted_attempt_id']='attempt'
        verify_allowance(self.root,self.case,2)
        self.assertFalse(allowance_checks(self.case)[0]['passed'])

    def test_count_or_policy_cannot_be_changed_by_report(self):
        for field,value in [('completed',1),('limit',3),('session_id','child')]:
            case={**self.case,'task_allowance':{**self.case['task_allowance'],field:value}}
            with self.assertRaises(ValueError): verify_allowance(self.root,case,2)


class ExecutionEvidenceTests(EvidenceCase):
    def setUp(self):
        super().setUp()
        self.message={'message_id':'message','output_id':'output','content':'Done.','model_authored':True,
                      'visible':True,'has_tool_calls':False,'grounding':{'traced':True}}
        self.case={'session_id':'root','final':'Done.','execution':{'session_id':'root','turn_id':'turn','status':'complete',
            'closeout_attempt_id':'attempt','output_id':'output','submission_ids':['submission'],'closeout':self.message}}
        self.facts['execution']=copy.deepcopy(self.case['execution'])
        self.save()

    def test_transcript_changes_do_not_move_closeout_or_grounding(self):
        self.session['messages'].append({'id':'later-host-repair','content':'different'})
        self.save()
        verify_execution(self.root,self.case)
        self.assertEqual(final_grounding(self.facts,'root'),{'traced':True})

    def test_report_cannot_substitute_a_handoff(self):
        with self.assertRaises(ValueError):verify_execution(self.root,{**self.case,'final':'Other'})

    def test_unadmitted_infrastructure_failure_has_no_execution(self):
        self.facts['execution']=None
        self.save()
        case = {'session_id': 'root', 'status': 'error',
                'failure': {'kind': 'provider', 'code': 'provider_unreachable', 'retryable': False}}
        self.assertFalse(verify_execution(self.root, case))
        self.assertFalse(verify_execution(self.root, {**case, 'session_id': ''}))
        with self.assertRaisesRegex(ValueError, 'no application turn'):
            verify_execution(self.root, {'status': 'review_required'})
        for changed in [{'status': 'review_required'}, {'final': 'Done'},
                        {'execution': self.case['execution']}, {'artifact_ids': ['artifact']},
                        {'failure': {'kind': 'model', 'code': 'model_failed'}},
                        {'failure': {'kind': 'provider'}}, {'failure': None}]:
            with self.subTest(changed=changed), self.assertRaisesRegex(ValueError, 'no application turn'):
                verify_execution(self.root, {**case, **changed})

    def test_infrastructure_error_does_not_hide_an_existing_execution(self):
        case = {'session_id': 'root', 'status': 'error',
                'failure': {'kind': 'provider', 'code': 'provider_unreachable'}}
        with self.assertRaisesRegex(ValueError, 'differs from its application facts'):
            verify_execution(self.root, case)

    def test_new_execution_does_not_inherit_old_grounding(self):
        self.facts['execution'].update(turn_id='next',status='running',closeout_attempt_id='',output_id='')
        self.facts['execution'].pop('closeout')
        self.save()
        self.assertEqual(final_grounding(self.facts,'root'),{})
        with self.assertRaises(ValueError):verify_execution(self.root,self.case)

    def test_host_fallback_is_never_a_model_handoff(self):
        message={**self.message,'model_authored':False}
        self.facts['execution']['closeout']=message
        self.save()
        case={**self.case,'final':'Done.','execution':{**self.case['execution'],'closeout':message}}
        verify_execution(self.root,case)
        self.assertEqual(final_grounding(self.facts,'root'),{})

    def test_host_continuation_keeps_the_current_closeout(self):
        self.facts['execution']['turn_id']='host'
        self.save()
        case={**self.case,'execution':{**self.case['execution'],'turn_id':'host'}}
        verify_execution(self.root,case)
        self.assertEqual(final_grounding(self.facts,'root'),{'traced':True})


class ReceiptTests(EvidenceCase):
    def setUp(self):
        super().setUp()
        outcomes_directory(self.root).mkdir(parents=True)

    def job(self,id_,child,mode,paths,status='complete'):
        self.facts['workers'].append({'id':id_,'child_session_id':child,'parent_session_id':'root','status':status,
            'merge_status':'merged','scope':{'mode':mode,'paths':paths},'created_at':'2026-09-09T10:00:00Z',
            'source_tool_call_id':'call-'+id_,'agent_type':'implementer'})
        self.save()

    def test_missing_or_failed_execution_cannot_be_a_model_measurement(self):
        self.job('job','child','write',['report.py'])
        case={'session_id':'root'}
        spec={'setup':{'policy':'scripted'}}
        self.assertEqual(scripted_execution_errors(self.root,case,spec),['job'])
        path=outcomes_directory(self.root)/'job.json'
        path.write_text(json.dumps([{'job_id':'job','kind':'complete'}]))
        self.assertEqual(scripted_execution_errors(self.root,case,spec),[])
        path.write_text(json.dumps([{'job_id':'job','kind':'error','code':'HARNESS_EXECUTION_FAILED'}, {'job_id':'job','kind':'complete'}]))
        self.assertEqual(scripted_execution_errors(self.root,case,spec),['job'])
        self.assertEqual(scripted_outcome(self.root,'job')['kind'],'complete')

    def test_prepared_seed_requires_no_execution_receipt(self):
        self.job('seed','child','write',['report.py'])
        self.assertEqual(scripted_execution_errors(self.root, {'session_id':'root','prepared_overlays':{'overlays':[{'job_id':'seed'}]}}, {'setup':{'policy':'scripted'}}),[])

    def test_cancellation_before_execution_is_a_model_outcome(self):
        self.job('canceled','child','write',['report.py'],status='canceled')
        self.assertEqual(scripted_execution_errors(self.root, {'session_id':'root'}, {'setup':{'policy':'scripted'}}),[])
