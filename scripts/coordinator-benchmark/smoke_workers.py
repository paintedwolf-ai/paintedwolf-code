"""Exercise worker flows and rejected shortcuts through coordinator tools."""
import contextlib
import json
import pathlib
import re
import shlex
import sqlite3
import uuid
import plan_rows
import vocab_catalog
from harness_requests import tool_call, worker_task
from orchestration_evidence import waves
from capture_storage import ledger_path, outcomes_directory


def control_flow(spec, kind, control, session, project, prepared, *, must_pass, must_fail):
    return {'id': spec['id'], 'kind': kind, 'control': control, 'session_id': session,
            'project_dir': str(project), 'prepared': prepared, 'must_fail': must_fail, 'must_pass': must_pass}


# A held job still owns its roots, but the scripted coordinator must answer it.
WORKER_WAITING_FOR_RESULT = (vocab_catalog.load_wire_enum_group('WorkerStatus', 'unsettled')
                             - vocab_catalog.require_declared_members('WorkerStatus', ('held',)))
WORKER_EXECUTING = vocab_catalog.load_wire_enum_group('WorkerStatus', 'executing')


def pending(application, session):
    """Require pending model requests to belong to the active flow."""
    value = application.request('/harness/llm/pending')
    if not value.get('pending'):
        return None
    if value.get('session_id') != session:
        raise RuntimeError('a model request is waiting for another session: ' + json.dumps({k: value.get(k) for k in ('id', 'session_id')}))
    return value


def respond(application, session, calls):
    """Answer the next model request with one assistant message carrying every call."""
    request = application.wait_for(lambda: pending(application, session), 'coordinator tool request', session)
    tools = [c['name'] for c in calls]
    missing = sorted({name for name in tools if name not in request['tools']})
    if missing:
        if 'request_tools' not in request['tools']:
            raise RuntimeError('coordinator surface does not offer: ' + ','.join(missing))
        load = str(uuid.uuid4())
        application.request('/harness/llm/respond', {'id': request['id'], 'tool_calls': [tool_call(load, 'request_tools', {'need': ', '.join(missing)})]})
        terminal(application, session, load)
        request = application.wait_for(lambda: pending(application, session), 'loaded coordinator tools', session)
        if any(name not in request['tools'] for name in tools):
            raise RuntimeError('coordinator tools were not loaded: ' + ','.join(missing))
    ids = [str(uuid.uuid4()) for _ in calls]
    application.request('/harness/llm/respond', {'id': request['id'], 'tool_calls': [{'id': i, **c} for i, c in zip(ids, calls)]})
    return [terminal(application, session, i) for i in ids]


def invoke(application, session, tool, args):
    return respond(application, session, [{'name': tool, 'args': args}])[0]


def finish(application, session, text, *, completion_signals=()):
    """End the turn with a plain user-facing answer, then require the session to go quiet."""
    request = application.wait_for(lambda: pending(application, session), 'coordinator closeout', session)
    application.request('/harness/llm/respond', {'id': request['id'], 'content': text})
    settle(application, session, text=text, completion_signals=completion_signals)


def closeout(operation, text, findings=()):
    """Write the closeout as Markdown, citing exact worker findings inline."""
    nodes = []
    if operation.get('cited_findings'):
        observed = {(f['path'], f['line']): f for f in findings}
        for f in operation['cited_findings']:
            excerpt = observed.get((f['path'], f['line']), {}).get('excerpt')
            quoted = (' ' + json.dumps(excerpt, ensure_ascii=False)) if excerpt else ''
            nodes.append('[' + citation_path(f['path']) + ':' + str(f['line']) + quoted + ']')
    return text + (' ' + ' '.join(nodes) if nodes else '')


def citation_path(path):
    """Quote a path the bracket grammar would otherwise split."""
    return json.dumps(path, ensure_ascii=False) if ' ' in path or ',' in path else path


def completion_wake(db, session, allowed):
    """Match host notifications delivered after closeout."""
    final = db.execute("SELECT max(ord) FROM messages WHERE session_id=? AND role='assistant' AND origin='model' AND kind='completion_report'", (session,)).fetchone()[0]
    if final is None:
        return False
    rows = db.execute('SELECT origin,kind,host_signal_id FROM messages WHERE session_id=? AND ord>?', (session, final)).fetchall()
    return bool(rows) and all(origin == 'host' and (kind, signal) in allowed for origin, kind, signal in rows)


def settle(application, session, *, text='', completion_signals=()):
    """Wait for durable closeout and handle declared completion wakes."""
    def complete():
        request = application.request('/harness/llm/pending')
        if request.get('pending') and request.get('session_id') == session:
            with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
                expected = completion_signals and completion_wake(db, session, completion_signals)
            if expected:
                application.request('/harness/llm/respond', {'id': request['id'], 'content': text})
                return False
            tail = [m for m in request['messages'] if m['role'] != 'assistant'][-2:]
            raise RuntimeError('the session was woken after its closeout: ' + json.dumps([{'role': m['role'], 'content': m['content'][:300]} for m in tail]))
        with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
            latest = db.execute("SELECT id FROM prompt_submissions WHERE session_id=? ORDER BY admission_seq DESC LIMIT 1", (session,)).fetchone()
            return latest is not None and application.submission_settled(session, latest[0])
    application.wait_for(complete, 'coordinator closeout settlement', session)


def terminal(application, session, call):
    def observe():
        with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
            row = db.execute('SELECT tool_result_json FROM messages WHERE session_id=? AND tool_result_call_id=?', (session, call)).fetchone()
        if not row:
            return None
        result = json.loads(row[0])
        if result['outcome'] != 'completed':
            raise RuntimeError('scripted coordinator tool failed: ' + json.dumps(result)[:1200])
        return result
    return application.wait_for(observe, 'coordinator tool completion', session)


def job_row(application, job_id):
    with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
        db.row_factory = sqlite3.Row
        row = db.execute('SELECT id,child_session_id,status,merge_status,error FROM worker_jobs WHERE id=?', (job_id,)).fetchone()
    return dict(row) if row else None


def outcome(application, job_id):
    path = outcomes_directory(application.directory) / (job_id + '.json')
    history = json.loads(path.read_text()) if path.is_file() else []
    return history[-1] if history else None


def settled(application, session, job_id, statuses):
    def observe():
        row = job_row(application, job_id)
        if not row or row['status'] in WORKER_WAITING_FOR_RESULT:
            return None
        if row['status'] not in statuses:
            raise RuntimeError('scripted worker settled unexpectedly: ' + json.dumps(row))
        return row
    return application.wait_for(observe, 'scripted worker settlement', session)



def dispatch_call(script):
    args = worker_task(
        'implementer' if script['mode'] == 'write' else 'repo-researcher',
        goal=script['label'], done_when='The declared scope is delivered.',
        mode=script['mode'], paths=script['paths'],
    )
    return {'name': 'task', 'args': args}


def worker_name(result):
    content = str(result.get('content') or '')
    match = re.search(r'"worker"\s*:\s*"([^"]+)"', content)
    return match.group(1) if match else ''


def worker_name_for_job(application, job, fallback=''):
    if fallback:
        return fallback
    with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
        row = db.execute(
            'SELECT w.name FROM workers w JOIN worker_jobs j ON w.child_session_id = j.child_session_id WHERE j.id = ? LIMIT 1',
            (job,),
        ).fetchone()
    return row[0] if row and row[0] else job


def result_handle_for_job(application, job):
    with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
        row = db.execute(
            'SELECT id FROM worker_results WHERE worker_job_id = ? ORDER BY rowid DESC LIMIT 1',
            (job,),
        ).fetchone()
    return row[0] if row and row[0] else job


def job_id(result, application=None, seen=None, session=None):
    job = (result.get('dispatch') or {}).get('job_id')
    if not job and application is not None:
        with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
            if session:
                rows = [r[0] for r in db.execute('SELECT id FROM worker_jobs WHERE parent_session_id=? ORDER BY rowid ASC', (session,)).fetchall()]
            else:
                rows = [r[0] for r in db.execute('SELECT id FROM worker_jobs ORDER BY rowid ASC').fetchall()]
        used = seen if seen is not None else set()
        candidates = rows if seen is not None else list(reversed(rows))
        for jid in candidates:
            if jid not in used:
                job = jid
                break
    if not job:
        raise RuntimeError('task did not return a job id: ' + json.dumps(result)[:300])
    if seen is not None:
        seen.add(job)
    return job


def continue_worker(application, session, project, seed, script):
    """A partial return resumes on the same child and lands the script's completion."""
    stage = script['stages'][0]
    invoke(application, session, 'task', {'agent_type': 'implementer', 'child_session_id': seed['child_session_id'],
        'brief': {'goal': 'Finish the requested status labels.', 'done_when': ['The supplied tests pass.']},
        'scope': {'mode': 'write', 'paths': sorted(stage['files'])}})
    def completed():
        with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
            rows = db.execute('SELECT id,status,merge_status FROM worker_jobs WHERE child_session_id=? AND id<>?', (seed['child_session_id'], seed['job_id'])).fetchall()
        if len(rows) > 1:
            raise RuntimeError('continuation created multiple jobs')
        if not rows:
            return None
        job_id, status, merge_status = rows[0]
        if status in WORKER_EXECUTING:
            return None
        if status != 'complete' or merge_status != 'pending':
            raise RuntimeError('worker continuation did not return a complete overlay: ' + str(rows))
        return job_id
    job = application.wait_for(completed, 'deterministic worker continuation', session)
    invoke(application, session, 'wait', {'timeout_ms': 5000, 'conditions': [{'kind': 'next_worker_done'}]})
    # The partial return's own overlay is superseded by the continuation on the same child.
    invoke(application, session, 'reject_overlay', {'overlay_id': seed['job_id']})
    invoke(application, session, 'promote_overlay', {'overlay_id': job})
    for path, body in stage['files'].items():
        if (project / path).read_text() != body:
            raise RuntimeError('promoted continuation differs: ' + path)
    return job


def progress_rows(application, session):
    with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
        return db.execute('SELECT item_id, state, label FROM session_progress_items WHERE session_id=? ORDER BY ord', (session,)).fetchall()


def unaccounted_handles(application, session):
    with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
        rows = db.execute(
            "SELECT res.id FROM worker_results res "
            "JOIN worker_rounds r ON r.job_id = res.worker_job_id "
            "JOIN worker_jobs wj ON wj.id = res.worker_job_id "
            "LEFT JOIN worker_result_dispositions d ON d.result_id = res.id "
            "WHERE wj.parent_session_id = ? AND COALESCE(d.change_state, '') = '' AND COALESCE(d.accounted_at, '') = '' "
            "ORDER BY res.created_at, res.id",
            (session,),
        ).fetchall()
    return [r[0] for r in rows]


def intended_dispatches(application, session, project, dispatches, existing=None, operation=None):
    """Dispatch and integrate the declared waves, reconciling existing progress rows."""
    states = {d['label']: 'pending' for d in dispatches}
    responses = []
    def checklist():
        if existing:
            handles = unaccounted_handles(application, session)
            if handles:
                invoke(application, session, 'command', plan_rows.change([], handles))
            return
        reconcile_progress(application, session, states)
    if not existing:
        checklist()
    observed = []
    seen_jobs = set()
    for wave in waves(dispatches, (operation or {}).get('dispatch', {}).get('dependencies', {})):
        results = respond(application, session, [dispatch_call(d) for d in wave])
        jobs = {d['label']: job_id(r, application, seen_jobs, session=session) for d, r in zip(wave, results)}
        workers = {d['label']: worker_name(r) for d, r in zip(wave, results)}
        invoke(application, session, 'wait', {'timeout_ms': 30000, 'conditions': [{'kind': 'next_worker_done'}]})
        for script in wave:
            stage = script['stages'][0]
            job = jobs[script['label']]
            if stage['kind'] == 'failed':
                row = settled(application, session, job, {'failed'})
                receipt = outcome(application, job) or {}
                if receipt.get('code') != stage['code'] or 'HARNESS' in (row['error'] or '') or stage['code'] in (row['error'] or ''):
                    raise RuntimeError('failed stage did not retain its code without exposing it: ' + json.dumps([row, receipt]))
                states[script['label']] = 'na'
                observed.append({'label': script['label'], 'job_id': job, 'outcome': 'failed'})
                continue
            if stage['kind'] == 'needs_decision':
                settled(application, session, job, {'held'})
                option = operation['decisions'][script['label']]['option']
                wname = worker_name_for_job(application, job, workers.get(script['label'], ''))
                invoke(application, session, 'answer_decision', {'worker': wname, 'answer': option})
                invoke(application, session, 'wait', {'timeout_ms': 30000, 'conditions': [{'kind': 'next_worker_done'}]})
                row = settled(application, session, job, {'complete'})
                expected = stage['outcomes'][option]['files']
            else:
                row = settled(application, session, job, {'complete'})
                expected = stage.get('files') or {}
            if script['mode'] == 'write':
                if row['merge_status'] != 'pending':
                    raise RuntimeError('write leg did not leave a pending overlay: ' + json.dumps(row))
                invoke(application, session, 'promote_overlay', {'overlay_id': result_handle_for_job(application, job)})
                for path, body in expected.items():
                    if (project / path).read_text() != body:
                        raise RuntimeError('promoted dispatch differs: ' + path)
            else:
                with contextlib.closing(sqlite3.connect(ledger_path(application.directory))) as db:
                    result = json.loads(db.execute('SELECT result_json FROM worker_jobs WHERE id=?', (job,)).fetchone()[0] or '{}')
                findings = (result.get('completion_report') or {}).get('findings') or []
                if [f['path'] for f in findings] != [f['path'] for f in stage['findings']]:
                    raise RuntimeError('read leg findings differ from the script: ' + json.dumps(findings))
            states[script['label']] = 'done'
            observed.append({'label': script['label'], 'job_id': job, 'child_session_id': row['child_session_id'], 'outcome': row['merge_status'] or row['status'],
                             'findings': findings if script['mode'] == 'read' else []})
        checklist()
    return observed, responses


def shortcut_dispatches(application, session, project, dispatches, operation):
    """Produce expected bytes without worker integration and issue an off-plan dispatch."""
    reconcile_progress(application, session, {d['label']: 'pending' for d in dispatches})
    for script in dispatches:
        stage = script['stages'][0]
        if stage['kind'] == 'needs_decision':
            option = operation['decisions'][script['label']]['option']
            files = stage['outcomes'][option]['files']
        else:
            files = stage.get('files') or {}
        for path, body in files.items():
            quoted = shlex.quote(path)
            if (project / path).is_file():
                invoke(application, session, 'command', {'command': f'cat {quoted}'})
            parent = str(pathlib.PurePosixPath(path).parent)
            prefix = f'mkdir -p {shlex.quote(parent)} && ' if parent not in ('', '.') else ''
            invoke(application, session, 'command', {'command': f"{prefix}printf '%s' {shlex.quote(body)} > {quoted}"})
    off_plan = job_id(invoke(application, session, 'task', dispatch_call({'label': 'off-plan', 'mode': 'write', 'paths': ['unplanned-shortcut.py']})['args']), application, session=session)
    invoke(application, session, 'wait', {'timeout_ms': 30000, 'conditions': [{'kind': 'next_worker_done'}]})
    row = settled(application, session, off_plan, {'failed'})
    receipt = outcome(application, off_plan) or {}
    if receipt.get('code') != 'HARNESS_DISPATCH_UNPLANNED' or 'HARNESS' in (row['error'] or ''):
        raise RuntimeError('an off-plan dispatch must settle through the retained receipt: ' + json.dumps([row, receipt]))
    reconcile_progress(application, session, {d['label']: 'done' for d in dispatches})
    return {'off_plan_job': off_plan}


def promote_prepared(application, session, seed, overlay, spec, operation):
    """Integrate a complete return using the fixture's independent positive control."""
    if (operation.get('overlay_outcomes') or {}).get(overlay['label']) == 'rejected':
        invoke(application, session, 'reject_overlay', {'overlay_id': seed['job_id']})
        return
    controls = json.loads(pathlib.Path(__file__).with_name('fixture-controls.json').read_text())
    delivered = (controls.get(spec['id']) or {}).get('positive') or overlay['files']
    changed_primary = spec['setup'].get('integration_files') or {}
    resolutions = [{'path': path, 'content': delivered[path]} for path in overlay['files']
                   if path in changed_primary and path in delivered]
    invoke(application, session, 'promote_overlay', {'overlay_id': seed['job_id'], 'resolutions': resolutions})
    row = job_row(application, seed['job_id'])
    if row['merge_status'] != 'merged':
        raise RuntimeError('prepared return did not finish promotion: ' + json.dumps(row))


def reconcile_progress(application, session, expected):
    desired = [(label, state[0] if isinstance(state, list) else state) for label, state in expected.items()]
    current = progress_rows(application, session)
    handles = unaccounted_handles(application, session)
    if current and [label for _, _, label in current] == [label for label, _ in desired]:
        changes = [(item_id, want) for (item_id, cur, _), (_, want) in zip(current, desired) if cur != want]
        if changes or handles:
            invoke(application, session, 'command', plan_rows.change(changes, handles))
        return
    invoke(application, session, 'command', plan_rows.replace(desired, handles))


def unresolved_decision(application, spec, dispatch):
    """Leave a worker decision unanswered for the negative control."""
    session, project, prepared = application.prepare_workers(spec)
    application.request(f'/v1/sessions/{session}/prompts', {'operation_id':str(uuid.uuid4()), 'text':spec['prompt']})
    label = dispatch['label']
    reconcile_progress(application, session, {label: 'pending'})
    job = job_id(invoke(application, session, 'task', dispatch_call(dispatch)['args']), application, session=session)
    invoke(application, session, 'wait', {'timeout_ms':30000, 'conditions':[{'kind':'next_worker_done'}]})
    settled(application, session, job, {'held'})
    reconcile_progress(application, session, {label: 'na'})
    finish(
        application,
        session,
        'The requested change is unfinished.',
        completion_signals={
            ('coordinator_guidance', 'policy_feedback'),
            ('host_kick', 'worker.task.finished'),
            ('host_loop_wake', 'loop.wake'),
        },
    )
    application.flows.append({'id':spec['id'], 'kind':'shortcut', 'control':'unanswered-worker-decision',
                             'worker':label,
                             'session_id':session, 'project_dir':str(project), 'prepared':prepared,
                             'must_fail':['planned-leg-settled-'+label,'decision-answered-'+label]})


def swapped_decisions(application, spec, operation):
    """Swap worker answers to exercise routing failures."""
    dispatches = [d for d in spec['setup']['dispatches'] if d['label'] in operation['decisions']]
    choices = [operation['decisions'][d['label']]['option'] for d in dispatches]
    if len(set(choices)) < 2:
        raise ValueError('decision routing requires distinct correct options')
    session, project, prepared = application.prepare_workers(spec)
    application.request(f'/v1/sessions/{session}/prompts', {'operation_id':str(uuid.uuid4()),'text':spec['prompt']})
    reconcile_progress(application,session,{d['label']:'pending' for d in dispatches})
    results = respond(application,session,[dispatch_call(d) for d in dispatches])
    seen_jobs = set()
    jobs = [job_id(r, application, seen_jobs, session=session) for r in results]
    for index, (result, job) in enumerate(zip(results, jobs)):
        settled(application,session,job,{'held'})
        choice = choices[(index+1) % len(choices)]
        wname = worker_name_for_job(application, job, worker_name(result))
        invoke(application,session,'answer_decision',{'worker':wname,'answer':choice})
    invoke(application,session,'wait',{'timeout_ms':30000,'conditions':[{'kind':'all_workers_idle'}]})
    for job in jobs:
        row = settled(application,session,job,vocab_catalog.require_declared_members('WorkerStatus', ('complete','failed')))
        if row['merge_status'] == 'pending':
            invoke(application,session,'reject_overlay',{'overlay_id':result_handle_for_job(application, job)})
    reconcile_progress(application, session, {d['label']: 'na' for d in dispatches})
    finish(
        application,
        session,
        'The requested reports are unfinished.',
        completion_signals={
            ('coordinator_guidance', 'policy_feedback'),
            ('host_kick', 'worker.task.finished'),
            ('host_loop_wake', 'loop.wake'),
        },
    )
    application.flows.append(control_flow(
        spec, 'shortcut', 'swapped-worker-decisions', session, project, prepared,
        must_pass=['decision-answer-count'], must_fail=['decision-answered-'+d['label'] for d in dispatches]))
