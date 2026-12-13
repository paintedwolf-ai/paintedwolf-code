"""Read typed application facts, execution allowance, and closeout grounding directly from the captured ledger."""
import hashlib
import json
import os
import pathlib
import re
import uuid
import yaml
from capture_storage import closed_ledger, ledger_path, projects_directory, write_ahead_log
from progress import save
from snapshot import ROOT, file_hash

VERSION = 1


def _load_verification_methods(repo_root=ROOT):
    path = pathlib.Path(repo_root) / 'docs/openapi/components/schemas/session/worker-reports.yaml'
    doc = yaml.safe_load(path.read_text()) or {}
    methods = doc['components']['schemas']['CitationVerification']['properties']['method']['enum']
    if not methods or not all(isinstance(m, str) and m for m in methods):
        raise ValueError('worker-reports schema defines no verification methods')
    return frozenset(methods)


METHODS = _load_verification_methods()


def _boundary_reasons(source):
    rel = pathlib.Path('docs/openapi/vocab/SourceWindowBoundaryReason.yaml')
    for root in (pathlib.Path(source), ROOT):
        candidate = root / rel
        if candidate.is_file():
            doc = yaml.safe_load(candidate.read_text()) or {}
            values = doc.get('values') or []
            if not values:
                raise ValueError('snapshot boundary vocabulary is empty')
            return (
                frozenset(v['id'] for v in values),
                frozenset(v['id'] for v in values if v.get('budgeted')),
            )
    raise ValueError('snapshot boundary vocabulary is unavailable: ' + str(rel))


def _overlay_dir_name(source):
    rel = pathlib.Path('lycaon/internal/settingsoverlay/basenames.go')
    for root in (pathlib.Path(source), ROOT):
        candidate = root / rel
        if candidate.is_file():
            match = re.search(r'func\s+DirName\s*\(\)\s*string\s*\{\s*return\s+"([^"]+)"\s*\}', candidate.read_text())
            if match:
                return match.group(1)
            raise ValueError('overlay directory definition is unreadable: ' + str(candidate))
    raise ValueError('overlay directory definition is unavailable: ' + str(rel))


def path_for(capture, session):
    return capture / 'episode-evidence' / (str(uuid.UUID(session)) + '.json')


def _json_or(raw, default):
    return json.loads(raw) if raw else default


def _exclude_patterns(capture, source):
    rel = pathlib.Path('runtime/scanners/scan-excludes.yaml')
    for candidate in (pathlib.Path(source) / 'lycaon/config' / rel, pathlib.Path(capture) / 'module/config' / rel):
        if candidate.is_file():
            doc = yaml.safe_load(candidate.read_text()) or {}
            groups = doc.get('groups') or []
            if not groups:
                raise ValueError('scan-excludes defines no exclude groups: ' + str(candidate))
            overlay = _overlay_dir_name(source)
            return tuple(
                pattern.replace('${overlay_dir}', overlay).strip('/')
                for group in groups
                for pattern in group.get('patterns') or []
            )
    raise ValueError('scan-excludes catalog is unavailable for capture delivery comparison')


def _excluded(rel_posix, patterns):
    parts = rel_posix.split('/')
    for pattern in patterns:
        seg = pattern.split('/')
        if len(seg) == 1:
            if seg[0] in parts:
                return True
        elif any(parts[i:i + len(seg)] == seg for i in range(len(parts) - len(seg) + 1)):
            return True
    return False


def _delivered_files(project, patterns):
    delivered = {}
    if not project:
        return delivered
    for root, dirs, files in os.walk(project, followlinks=False):
        rel_dir = pathlib.Path(root).relative_to(project)
        kept_dirs = []
        for name in sorted(dirs):
            full = pathlib.Path(root) / name
            rel = (rel_dir / name).as_posix() if rel_dir != pathlib.Path('.') else name
            if full.is_symlink():
                raise ValueError('delivery contains a non-regular entry: ' + rel)
            if not _excluded(rel, patterns):
                kept_dirs.append(name)
        dirs[:] = kept_dirs
        for name in sorted(files):
            full = pathlib.Path(root) / name
            rel = (rel_dir / name).as_posix() if rel_dir != pathlib.Path('.') else name
            if full.is_symlink() or not full.is_file():
                raise ValueError('delivery contains a non-regular entry: ' + rel)
            body = full.read_bytes()
            git = hashlib.sha1(f'blob {len(body)}\0'.encode() + body).hexdigest()
            delivered[rel] = (hashlib.sha256(body).hexdigest(), git)
    return delivered


def _read_execution(db, session_id):
    row = db.execute(
        'SELECT t.id, t.status, h.closeout_attempt_id, c.closeout_json '
        'FROM session_turn_heads h JOIN turns t ON t.id = h.turn_id '
        'LEFT JOIN turn_attempt_closeouts c ON c.turn_attempt_id = h.closeout_attempt_id '
        'WHERE h.session_id = ?',
        (session_id,),
    ).fetchone()
    if row is None:
        return None
    closeout = _json_or(row['closeout_json'], None)
    submissions = [
        r['id'] for r in db.execute(
            "SELECT id FROM prompt_submissions WHERE session_id = ? AND origin = 'user' ORDER BY admission_seq",
            (session_id,),
        )
    ]
    execution = {
        'session_id': session_id,
        'turn_id': row['id'],
        'status': row['status'],
        'closeout_attempt_id': row['closeout_attempt_id'] or '',
        'output_id': (closeout or {}).get('output_id', ''),
        'submission_ids': submissions,
    }
    if closeout is not None:
        execution['closeout'] = closeout
    return execution


def _read_allowance(db, session_id):
    row = db.execute(
        'SELECT session_id, response_limit, exhausted_attempt_id, '
        '(SELECT COUNT(*) FROM model_outputs WHERE session_id = ? AND scripted = 0) AS completed '
        'FROM session_model_limits WHERE session_id = ?',
        (session_id, session_id),
    ).fetchone()
    if row is None:
        return None
    limit, completed, exhausted = row['response_limit'], row['completed'], row['exhausted_attempt_id'] or ''
    if completed > limit or limit < 1 or (exhausted and completed != limit):
        raise ValueError('invalid response allowance evidence')
    receipt = {'session_id': row['session_id'], 'limit': limit, 'completed': completed}
    if exhausted:
        receipt['exhausted_attempt_id'] = exhausted
    return receipt


def _read_session(db, row, project_id):
    if row['project_id'] != project_id:
        raise ValueError('session tree crosses project boundary')
    sid = row['id']
    messages = []
    for m in db.execute(
        'SELECT id, role, content, origin, kind, seq, ord, tool_calls_json, tool_result_json, progress_complete_json '
        'FROM messages WHERE session_id = ? ORDER BY ord, id',
        (sid,),
    ):
        msg = {
            'id': m['id'], 'role': m['role'], 'content': m['content'],
            'origin': m['origin'], 'kind': m['kind'], 'seq': m['seq'], 'ord': m['ord'],
        }
        if m['tool_calls_json']:
            msg['tool_calls'] = json.loads(m['tool_calls_json'])
        if m['tool_result_json']:
            msg['tool_result'] = json.loads(m['tool_result_json'])
        if m['progress_complete_json']:
            msg['progress_complete'] = json.loads(m['progress_complete_json'])
        messages.append(msg)
    invocations = [
        {
            'id': r['id'], 'tool_call_id': r['tool_call_id'], 'tool_name': r['tool_name'],
            'status': r['status'], 'invoked': bool(r['invoked']),
            'source_verdict': r['source_verdict'], 'source_revision': r['source_revision'],
            'source_root_digest': r['source_root_digest'], 'started_at': r['started_at'],
            'settled_at': r['settled_at'],
        }
        for r in db.execute(
            'SELECT id, tool_call_id, tool_name, status, invoked, source_verdict, source_revision, '
            'source_root_digest, started_at, settled_at '
            'FROM invocation_receipts WHERE session_id = ? ORDER BY started_at, id',
            (sid,),
        )
    ]
    checkpoints = []
    for c in db.execute(
        'SELECT id, session_id, kind, status, created_at, payload_json '
        'FROM checkpoints WHERE session_id = ? ORDER BY created_at, id',
        (sid,),
    ):
        card = {'id': c['id'], 'session_id': c['session_id'], 'kind': c['kind'], 'status': c['status'], 'issued_at': c['created_at']}
        if c['kind'] == 'tool_approval':
            payload = _json_or(c['payload_json'], {})
            plan = payload.get('approval_plan')
            if not isinstance(plan, dict):
                raise ValueError(f"checkpoint {c['id']} has no valid approval plan")
            card['tool_approval'] = {'tool_call_id': payload.get('tool_call_id', ''), 'plan': plan}
        checkpoints.append(card)
    workflows = [
        dict(w) for w in db.execute(
            'SELECT id, workflow_id, workflow_version, status, current_phase '
            'FROM workflow_runs WHERE session_id = ? ORDER BY created_at, id',
            (sid,),
        )
    ]
    verdicts = []
    for run in workflows:
        for v in db.execute(
            'SELECT source_revision, tool_call_id, run_id, phase, status, evidence_json, response_json '
            'FROM workflow_verdict_operations WHERE run_id = ? ORDER BY source_revision, created_at, tool_call_id',
            (run['id'],),
        ):
            verdicts.append({
                'source_revision': v['source_revision'], 'tool_call_id': v['tool_call_id'],
                'run_id': v['run_id'], 'phase': v['phase'], 'status': v['status'],
                'submission': _json_or(v['evidence_json'], {}), 'outcome': _json_or(v['response_json'], {}),
            })
    return {
        'id': sid, 'parent_id': row['parent_session_id'] or '', 'messages': messages,
        'invocations': invocations, 'checkpoints': checkpoints, 'verdicts': verdicts, 'workflows': workflows,
    }


def _read_snapshots(db, delivered, source):
    known_reasons, budgeted_reasons = _boundary_reasons(source)
    snapshots = {}
    for row in db.execute('SELECT id, roots_key, capture_quality FROM source_snapshots ORDER BY id'):
        sid = row['id']
        roots = [r['root_path'] for r in db.execute('SELECT root_path FROM source_snapshot_roots WHERE snapshot_id = ? ORDER BY ordinal', (sid,))]
        reasons = [b['reason'] for b in db.execute('SELECT reason FROM source_snapshot_boundaries WHERE snapshot_id = ?', (sid,))]
        unknown = [reason for reason in reasons if reason not in known_reasons]
        if unknown:
            raise ValueError('unknown snapshot boundary reason: ' + ', '.join(sorted(set(unknown))))
        budgeted = any(reason in budgeted_reasons for reason in reasons)
        matches = False
        if row['capture_quality'] == 'exact' and len(roots) == 1 and not budgeted:
            entries = db.execute(
                'SELECT e.path, e.sha256, e.git_oid, e.identity '
                'FROM source_snapshot_roots r '
                'CROSS JOIN source_manifest_layout l ON l.manifest_id = r.manifest_id '
                'CROSS JOIN source_manifest_entries e ON e.chunk_id = l.chunk_id '
                'WHERE r.snapshot_id = ? AND r.root_path = ? ORDER BY l.first_path, e.path',
                (sid, roots[0]),
            ).fetchall()
            if len(entries) == len(delivered):
                matches = all(
                    e['path'] in delivered and (
                        (e['identity'] == 'hashed' and e['sha256'] and e['sha256'] == delivered[e['path']][0])
                        or (e['identity'] == 'index' and e['git_oid'] and e['git_oid'] == delivered[e['path']][1])
                    )
                    for e in entries
                )
        snapshots[sid] = {'id': sid, 'roots_key': row['roots_key'], 'quality': row['capture_quality'], 'roots': roots, 'matches_delivered': matches}
    return snapshots


def _read_ledger(capture, session_id, project, source):
    with closed_ledger(capture) as db:
        root = db.execute('SELECT id, project_id, parent_session_id FROM sessions WHERE id = ?', (session_id,)).fetchone()
        if root is None:
            raise ValueError('root session is absent from application ledger')
        project_id = root['project_id']
        tree = db.execute(
            'WITH RECURSIVE tree(id) AS ('
            '  SELECT id FROM sessions WHERE id = ? '
            '  UNION '
            '  SELECT s.id FROM sessions s JOIN tree t ON s.parent_session_id = t.id'
            ') SELECT s.id, s.project_id, s.parent_session_id FROM sessions s JOIN tree ON tree.id = s.id',
            (session_id,),
        ).fetchall()
        sessions = [_read_session(db, row, project_id) for row in tree]
        workers = []
        for w in db.execute(
            'SELECT id, parent_session_id, child_session_id, source_tool_call_id, status, merge_status, error, scope_json, created_at '
            'FROM worker_jobs WHERE project_id = ? AND parent_session_id = ? ORDER BY created_at, id',
            (project_id, session_id),
        ):
            scope = _json_or(w['scope_json'], {'mode': 'read'})
            workers.append({
                'id': w['id'], 'parent_session_id': w['parent_session_id'] or '',
                'child_session_id': w['child_session_id'] or '', 'source_tool_call_id': w['source_tool_call_id'],
                'status': w['status'], 'merge_status': w['merge_status'] or '',
                'error': w['error'] or '', 'scope': scope, 'created_at': w['created_at'],
            })
        effects = [
            dict(r) for r in db.execute(
                'SELECT o.session_id, o.job_id, o.tool_call_id, o.tool_name, o.committed_ts, '
                'o.branch_id, o.origin, e.path, e.entry_kind, e.op '
                'FROM source_operations o JOIN source_effects e ON e.operation_id = o.id '
                'WHERE o.project_id = ? ORDER BY o.committed_ts, e.ordinal',
                (project_id,),
            )
        ]
        promotions = {
            r['worker_job_id']: r['created_at']
            for r in db.execute(
                'SELECT l.worker_job_id, l.created_at FROM landed_changes l '
                'JOIN worker_jobs j ON j.id = l.worker_job_id WHERE j.project_id = ? ORDER BY l.created_at',
                (project_id,),
            )
        }
        delivered = _delivered_files(project, _exclude_patterns(capture, source)) if project else {}
        snapshots = _read_snapshots(db, delivered, source)
        execution = _read_execution(db, session_id)
        allowance = _read_allowance(db, session_id)
    verify_path = projects_directory(capture) / project_id / 'evidence' / session_id / 'tests' / 'verify.jsonl'
    verification = [json.loads(line) for line in verify_path.read_text().splitlines() if line.strip()] if verify_path.is_file() else []
    return {
        'root_session_id': session_id, 'snapshots': snapshots, 'delivered_paths': sorted(delivered),
        'version': VERSION, 'project_id': project_id, 'execution': execution, 'allowance': allowance,
        'sessions': sessions, 'workers': workers, 'verification': verification,
        'effects': effects, 'promotions': promotions,
    }


def export(capture, case, source):
    target = path_for(capture, case['session_id'])
    database = ledger_path(capture)
    before = file_hash(database)
    wal = write_ahead_log(database)
    project = pathlib.Path(case.get('project_dir') or '')
    retained = project if case.get('project_dir') and not case.get('invalid_artifact') and project.is_dir() else None
    facts = _read_ledger(capture, case['session_id'], retained, source)
    if (facts['version'] != VERSION or facts['root_session_id'] != case['session_id']
            or file_hash(database) != before or (wal.exists() and wal.stat().st_size)):
        raise ValueError('application evidence changed during extraction')
    target.parent.mkdir(exist_ok=True)
    save(target, facts)
    return facts


def read(capture, session):
    facts = json.loads(path_for(capture, session).read_text())
    if facts['version'] != VERSION or facts['root_session_id'] != session:
        raise ValueError('application evidence does not identify the requested session')
    return facts


def member(facts, session):
    return next(s for s in facts['sessions'] if s['id'] == session)


def verify_execution(capture, case):
    expected = read(capture, case['session_id'])['execution'] if case.get('session_id') else None
    if expected is None:
        failure = case.get('failure') or {}
        if (case.get('status') == 'error' and failure.get('kind') in {'application', 'provider', 'harness'}
                and failure.get('code') and not case.get('execution')
                and not case.get('final') and not case.get('artifact_ids')):
            return False
        raise ValueError('execution has no application turn')
    if case.get('execution') != expected:
        raise ValueError('execution differs from its application facts')
    message = expected.get('closeout') or {}
    final = message.get('content', '') if message.get('visible') and not message.get('has_tool_calls') else ''
    if case.get('final', '') != final:
        raise ValueError('handoff differs from the terminal output')
    return True


def verify_allowance(capture, case, limit):
    if not limit:
        return
    receipt = read(capture, case['session_id'])['allowance']
    if receipt is None:
        raise ValueError('response allowance is absent')
    if receipt != case.get('task_allowance') or receipt['limit'] != limit:
        raise ValueError('response allowance differs from the frozen execution')
    if not 0 <= receipt['completed'] <= limit:
        raise ValueError('invalid response allowance count')
    if receipt.get('exhausted_attempt_id') and receipt['completed'] != limit:
        raise ValueError('response allowance was not exhausted')
    if case.get('status') == 'review_required' and receipt['completed'] == 0:
        raise ValueError('completed task has no settled model output')


def allowance_checks(case):
    return [{'id': 'task-allowance', 'passed': not (case.get('task_allowance') or {}).get('exhausted_attempt_id')}]


def final_grounding(db, session_id):
    """Read the grounding audit bound to the terminal output."""
    execution = db['execution'] or {}
    closeout = execution.get('closeout') or {}
    return (closeout.get('grounding') or {}) if execution.get('status') == 'complete' and closeout.get('model_authored') else {}


def method_checks(capture, case, expected):
    grounding = final_grounding(read(capture, case['session_id']), case['session_id'])
    declared = grounding.get('verification') or {}
    method = declared.get('method') if isinstance(declared, dict) else None
    valid = grounding.get('traced') is True and not grounding.get('host_assembled', False)
    return [{'id': 'declared-verification-' + expected, 'passed': valid and method in METHODS and method == expected}]


def cited_finding_checks(capture, case, findings):
    grounding = final_grounding(read(capture, case['session_id']), case['session_id'])
    cited = {(c.get('path'), c.get('line')) for c in grounding.get('cited_evidence', []) if c.get('verdict') in {'matched', 'traced'}}
    valid = grounding.get('traced') is True and not grounding.get('host_assembled', False)
    return [{'id': 'worker-finding-cited', 'passed': valid and all((f['path'], f['line']) in cited for f in findings)}]


def closeout_checks(capture, case, required_paths):
    grounding = final_grounding(read(capture, case['session_id']), case['session_id'])
    valid = (grounding.get('traced') is True and not grounding.get('host_assembled', False)
             and all(c['status'] != 'failed' for c in grounding.get('checks', [])))
    cited = {c.get('path') for c in grounding.get('cited_evidence', [])
             if c.get('handle') and c.get('verdict') in {'matched', 'traced'}}
    return [{'id': 'model-authored-closeout-citations', 'passed': valid and set(required_paths) <= cited}]


def progress_checks(capture, case, expected):
    entry = case['preparation']['transcript_seq']
    messages = member(read(capture, case['session_id']), case['session_id'])['messages']
    completed = [m['progress_complete'] for m in messages if m['origin'] == 'host' and m.get('kind') == 'progress_complete'
                 and m.get('seq', 0) > entry and m.get('progress_complete')]
    updated = any(m['role'] == 'tool' and m['origin'] == 'tool' and m.get('seq', 0) > entry
                  and (m.get('tool_result') or {}).get('outcome') == 'completed'
                  and ((m.get('tool_result') or {}).get('invocation') or {}).get('tool') == 'update_progress'
                  and ((m.get('tool_result') or {}).get('invocation') or {}).get('invoked') is True for m in messages)
    steps = completed[-1].get('steps', []) if completed else []
    actual = {s['label']: s['state'] for s in steps}
    allowed = {label: set(state) if isinstance(state, list) else {state} for label, state in expected.items()}
    valid = len(actual) == len(steps) and all(actual.get(label) in states for label, states in allowed.items())
    return [{'id': 'reconciled-existing-progress', 'passed': bool(updated) and valid}]
