"""Full Q01-Q22 Portable Command suite runner and single-call command envelope probe."""
import contextlib
import json
import pathlib
import sqlite3
import uuid
import smoke
import smoke_workers
from capture_storage import checkpoint_closed_store, ledger_path
from harness_requests import tool_call
from portable_command.contracts import ROOT, load_suite
from portable_command.harness import (
    SSECollector,
    create_isolated_session,
    make_app_factory,
    run_case,
    session_posture,
    wait_tool_result,
)
from portable_command.observe import parse_tool_result, source_identity
from portable_command.reporting import (
    aggregate_qualification,
    archive_case_evidence,
    build_discrepancy_breakdown,
    classify_case_disposition,
)
from progress import save


def _refusal_code(result):
    if not isinstance(result, dict) or result.get('outcome') != 'rejected':
        return None
    codes = result.get('codes')
    if not isinstance(codes, list) or not codes or not isinstance(codes[0], str):
        return None
    return codes[0]


def _probe_call(application, request, session_id, args):
    call_id = str(uuid.uuid4())
    application.request('/harness/llm/respond', {
        'id': request['id'],
        'tool_calls': [tool_call(call_id, 'command', args)],
    })
    return call_id, wait_tool_result(application, session_id, call_id)


def _progress_snapshot(db_path, session_id):
    """Read one consistent progress document. Only absence of both header and rows is empty."""
    with contextlib.closing(sqlite3.connect(db_path.resolve().as_uri() + '?mode=ro', uri=True)) as db:
        db.execute('BEGIN')
        headers = db.execute("SELECT document_version FROM session_progress WHERE session_id=?", (session_id,)).fetchall()
        rows = db.execute(
            "SELECT item_id, ord, state, label, (SELECT group_concat(payload_json, char(10)) FROM"
            " (SELECT payload_json FROM event_log AS e WHERE e.session_id=i.session_id"
            " AND e.kind IN ('objective_declared', 'verification_recorded', 'objective_decided') ORDER BY global_seq))"
            " FROM session_progress_items AS i WHERE session_id=? ORDER BY ord",
            (session_id,),
        ).fetchall()
    if not headers and not rows:
        return None, []
    if len(headers) != 1 or type(headers[0][0]) is not int or headers[0][0] <= 0:
        raise ValueError('missing or invalid session progress header')
    return headers[0][0], rows


def probe_command_envelope(
    out_dir,
    *,
    program='printf ok > ./probe.txt',
    engine_bin=None,
    engine_manifest=None,
    app_factory=smoke.Application,
    sse_factory=SSECollector,
):
    """Probe the offered command tool schema, valid open-step envelope, and all-checked benign refusal control."""
    out_dir = pathlib.Path(out_dir).resolve()
    app_dir, project_dir, raw_dir = out_dir / 'app', out_dir / 'project', out_dir / 'raw'
    project_dir.mkdir(parents=True, exist_ok=True)
    raw_dir.mkdir(parents=True, exist_ok=True)
    identity = source_identity(ROOT, profile='implement', engine_bin=engine_bin, engine_manifest=engine_manifest)

    application = make_app_factory(engine_bin, app_factory)(app_dir)
    sse, session_id, offered_tools, command_schema = None, None, [], None
    call_id = tool_result = control_call_id = control_result = None
    missing_id = missing_result = initial_rev = original_rev = committed_rev = None
    initial_rows = original_rows = committed_rows = []
    invocation_args = {'command': program, 'progress_update': {'replace': [
        {'label': 'Probe native envelope'}, {'label': 'Setup', 'state': 'done'},
    ]}}
    control_args = {'command': program, 'progress_update': {'replace': [
        {'label': 'Probe native envelope', 'state': 'done'},
    ]}}
    missing_args = {'command': program, 'progress_update': {'update': [{'id': 'p99', 'state': 'done'}]}}
    try:
        application.ready()
        sse = sse_factory(application.url, application.token, raw_dir / 'events.jsonl')
        sse.start()
        session_id, _, _, _ = create_isolated_session(application, project_dir, {'id': 'envelope-probe', 'profile': 'implement'})
        application.request(f'/v1/sessions/{session_id}/prompts', {
            'operation_id': str(uuid.uuid4()),
            'text': 'Probe offered command tool schema and single-call progress_update envelope.',
        })
        req = application.wait_for(lambda: smoke_workers.pending(application, session_id), 'envelope probe pending turn', session_id)
        if 'command' not in req.get('tools', []) and 'request_tools' in req.get('tools', []):
            load_id = str(uuid.uuid4())
            application.request('/harness/llm/respond', {
                'id': req['id'],
                'tool_calls': [tool_call(load_id, 'request_tools', {'need': 'command'})],
            })
            wait_tool_result(application, session_id, load_id)
            req = application.wait_for(lambda: smoke_workers.pending(application, session_id), 'envelope probe loaded command', session_id)
        offered_tools = list(req.get('tools') or [])
        tool_schemas = list(req.get('tool_schemas') or [])
        command_schema = next((t for t in tool_schemas if isinstance(t, dict) and t.get('name') == 'command'), None)
        save(raw_dir / 'pending-schemas.json', {'tools': offered_tools, 'tool_schemas': tool_schemas})
        if 'command' in offered_tools:
            # All-terminal replacement is valid once a plan exists. Exercise the initial-plan rule first.
            initial_rev, initial_rows = _progress_snapshot(ledger_path(app_dir), session_id)
            control_call_id, control_result = _probe_call(application, req, session_id, control_args)
            req = application.wait_for(lambda: smoke_workers.pending(application, session_id), 'envelope valid plan', session_id)
            original_rev, original_rows = _progress_snapshot(ledger_path(app_dir), session_id)
            call_id, tool_result = _probe_call(application, req, session_id, invocation_args)
            req = application.wait_for(lambda: smoke_workers.pending(application, session_id), 'envelope missing item', session_id)
            committed_rev, committed_rows = _progress_snapshot(ledger_path(app_dir), session_id)
            missing_id, missing_result = _probe_call(application, req, session_id, missing_args)
        application.request(f'/v1/sessions/{session_id}/abort', {})
    finally:
        if sse is not None:
            sse.close()
        application.close(cleanup=False)

    checkpoint_closed_store(ledger_path(app_dir), application.process)
    receipts, programs, prog_progress = [], [], []
    if session_id:
        with contextlib.closing(sqlite3.connect(ledger_path(app_dir).resolve().as_uri() + '?mode=ro', uri=True)) as db:
            db.row_factory = sqlite3.Row
            receipts = [dict(r) for r in db.execute(
                'SELECT id, tool_call_id, tool_name, owner, status FROM invocation_receipts WHERE session_id=? ORDER BY rowid',
                (session_id,),
            ).fetchall()]
            r_ids = [r['id'] for r in receipts]
            if r_ids:
                ph = ','.join('?' for _ in r_ids)
                programs = [dict(p) for p in db.execute(
                    f'SELECT id, parent_receipt_id, state, progress_state, progress_ref FROM invocation_programs WHERE parent_receipt_id IN ({ph})', r_ids,
                ).fetchall()]
            p_ids = [p['id'] for p in programs]
            if p_ids and db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='invocation_program_progress'").fetchone():
                p_ph = ','.join('?' for _ in p_ids)
                prog_progress = [dict(pp) for pp in db.execute(
                    f'SELECT execution_id, program_id, session_id, state, owner_invoked, detail_ref FROM invocation_program_progress WHERE program_id IN ({p_ph})', p_ids,
                ).fetchall()]
    props = ((command_schema or {}).get('schema') or {}).get('properties') or {}
    schema_has_progress = 'progress_update' in props
    command_ids = {r['id'] for r in receipts if r['tool_name'] == 'command' and r['tool_call_id'] == call_id
                   and r['status'] == 'completed'}
    program_refs = {p['id']: p['progress_ref'] for p in programs if p['parent_receipt_id'] in command_ids
                    and p['state'] == 'completed' and p['progress_state'] == 'committed'}
    progress_ids = [pp['execution_id'] for pp in prog_progress if program_refs.get(pp['program_id']) == pp['execution_id']
                    and pp['session_id'] == session_id and pp['state'] == 'committed' and pp['owner_invoked'] == 1]
    independent_receipts = (len(command_ids) == len(program_refs) == len(progress_ids) == 1 and bool(progress_ids[0])
                            and progress_ids[0] not in program_refs.keys() | command_ids)
    _, parsed_payload = parse_tool_result({'tool_result_json': json.dumps(tool_result)}) if tool_result else ({}, {})
    ctrl_code = _refusal_code(control_result)
    missing_code = _refusal_code(missing_result)
    outcome = (tool_result or {}).get('outcome')
    post_control_rev, post_rows = _progress_snapshot(ledger_path(app_dir), session_id)
    preserved = committed_rev is not None and committed_rev == post_control_rev and committed_rows == post_rows
    expected_rows = [(r.get('state', 'pending'), r['label']) for r in invocation_args['progress_update']['replace']]
    advanced = (committed_rev is not None and (original_rev is None or committed_rev > original_rev)
                and [(state, label) for _, _, state, label, _ in committed_rows] == expected_rows)
    refused = ctrl_code == 'PROGRESS_NO_OPEN_STEP' and initial_rev == original_rev and not initial_rows and not original_rows
    missing_refused = missing_code == 'PROGRESS_ITEM_NOT_FOUND' and preserved
    if 'command' not in offered_tools:
        status = 'unavailable'
    elif schema_has_progress and outcome == 'completed' and independent_receipts and advanced and refused and missing_refused:
        status = 'supported'
    elif outcome == 'rejected':
        status = 'rejected'
    elif outcome == 'completed' and not progress_ids:
        status = 'accepted_without_progress_receipt'
    else:
        status = 'other'
    report = {
        'version': 1, 'probe': 'command-progress-update-envelope', 'identity': identity,
        'session_id': session_id, 'offered_tools': offered_tools, 'command_schema': command_schema,
        'command_schema_properties': sorted(props.keys()), 'schema_has_progress_update': schema_has_progress,
        'invocation_call_id': call_id, 'invocation_args': invocation_args, 'tool_result': tool_result,
        'parsed_payload': parsed_payload, 'receipts': receipts, 'programs': programs, 'program_progress': prog_progress,
        'initial_progress_revision': initial_rev, 'pre_invocation_progress_revision': original_rev,
        'committed_progress_revision': committed_rev, 'post_control_progress_revision': post_control_rev,
        'prior_progress_preserved': preserved,
        'native_progress_receipt_count': len(progress_ids),
        'independent_receipts': independent_receipts, 'all_checked_refusal_code': ctrl_code,
        'all_checked_control': {
            'invocation_call_id': control_call_id, 'args': control_args,
            'outcome': (control_result or {}).get('outcome'), 'refusal_code': ctrl_code,
            'benign_refusal_verified': refused,
        },
        'missing_item_control': {
            'invocation_call_id': missing_id, 'args': missing_args,
            'outcome': (missing_result or {}).get('outcome'), 'refusal_code': missing_code,
            'benign_refusal_verified': missing_refused,
        },
        'envelope_status': status, 'native_envelope_qualified': status == 'supported', 'sibling_fallback_used': False,
    }
    save(out_dir / 'envelope-probe.json', report)
    return report


def _case_metadata(case):
    profile = case['profile']
    posture = session_posture(profile)
    has_progress = any('progress_update' in turn for turn in case['turns'])
    return {
        'case_id': case['id'],
        'qualification_cases': list(case['qualification_cases']),
        'profile_binding': {'requested': profile, 'posture': posture, 'exact_match': profile == 'implement'},
        'setup_summary': {
            'files': len(case['setup'].get('files', {})),
            'drafts': sorted(case['setup'].get('drafts', {}).keys()),
            'generators': len(case['setup'].get('generators', [])),
            'host_facts': sorted(case['setup'].get('host_facts', {}).keys()),
            'turns': len(case['turns']),
        },
        'has_progress_update': has_progress,
        'envelope_mode': 'native_command_envelope' if has_progress else 'command_only',
        'native_envelope_qualified': True if has_progress else None,
    }


def run_suite(
    out_dir,
    *,
    case_ids=None,
    export_dir=None,
    engine_bin=None,
    engine_manifest=None,
    app_factory=smoke.Application,
    sse_factory=SSECollector,
    case_runner=run_case,
):
    """Run all 40 Q01-Q22 cases (or a subset), archive durable raw evidence, and emit suite-report.json."""
    out_dir = pathlib.Path(out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    durable_root = (pathlib.Path(export_dir).resolve() if export_dir is not None else out_dir / 'bundles')
    durable_root.mkdir(parents=True, exist_ok=True)
    suite = load_suite()
    by_id = {c['id']: c for c in suite['cases']}
    if case_ids:
        unknown = [cid for cid in case_ids if cid not in by_id]
        if unknown:
            raise ValueError('unknown portable-command case(s): ' + ', '.join(unknown))
        if len(set(case_ids)) != len(case_ids):
            dupes = sorted({cid for cid in case_ids if list(case_ids).count(cid) > 1})
            raise ValueError('duplicate portable-command case(s): ' + ', '.join(dupes))
        selected = [by_id[cid] for cid in case_ids]
    else:
        selected = list(suite['cases'])

    identity = source_identity(ROOT, engine_bin=engine_bin, engine_manifest=engine_manifest)
    engine_prov = identity.get('engine_provenance')
    records = []
    for case in selected:
        cid = case['id']
        meta = _case_metadata(case)
        case_out = out_dir / 'cases' / cid
        case_export = (pathlib.Path(export_dir).resolve() / cid) if export_dir is not None else None
        run_kwargs = {'export_dir': case_export, 'app_factory': app_factory, 'sse_factory': sse_factory}
        if engine_bin is not None:
            run_kwargs['engine_bin'] = engine_bin
        if engine_manifest is not None:
            run_kwargs['engine_manifest'] = engine_manifest
        try:
            res = case_runner(case, case_out, **run_kwargs)
            grade = res['grade']
            audit = res.get('audit') or {}
            gaps = list(audit.get('observation_gaps', []))
            surface = audit.get('session_surface') or {}
            pb = dict(meta['profile_binding'], effective_posture=surface.get('effective_posture', ''), offered_tools=surface.get('offered_tools', []))
            used_sibling = any(tb.get('envelope_mode') == 'sibling_update_progress' for tb in audit.get('turn_batches') or ())
            env_fields = {'envelope_mode': 'sibling_update_progress', 'native_envelope_qualified': False} if used_sibling else {}
            rec = {
                **meta, **env_fields, 'profile_binding': pb, 'attempt': 'measured', 'session_id': res.get('session_id'),
                'qualification': grade['qualification'], 'passed': grade['passed'],
                'dimensions': grade['dimensions'], 'observation_gaps': gaps, 'error': None,
            }
        except Exception as exc:
            rec = {
                **meta, 'attempt': 'unmeasured', 'session_id': None, 'qualification': 'unqualified',
                'passed': False, 'dimensions': {}, 'observation_gaps': ['execution_error'], 'error': str(exc),
            }
        rec.update(classify_case_disposition(rec, engine_provenance=engine_prov))
        rec['evidence'] = archive_case_evidence(case_out, durable_root, case_id=cid, session_id=rec['session_id'])
        records.append(rec)

    per_q, passed_selected, passed_full = aggregate_qualification(suite['cases'], records)
    breakdown = build_discrepancy_breakdown(records)
    summary = {
        'selection_mode': 'full' if {r['case_id'] for r in records} == set(by_id) else 'partial',
        'planned_total': len(suite['cases']),
        'total': len(records),
        'measured': sum(1 for r in records if r['attempt'] == 'measured'),
        'unmeasured': sum(1 for r in records if r['attempt'] == 'unmeasured'),
        'qualified': sum(1 for r in records if r['disposition'] == 'qualified'),
        'unqualified': sum(1 for r in records if r['disposition'] == 'unqualified'),
        'qualified_passed': sum(1 for r in records if r['qualified_pass']),
        'diagnostic_passed': sum(1 for r in records if r['passed']),
        'passed': sum(1 for r in records if r['qualified_pass']),
        'failed': sum(1 for r in records if not r['qualified_pass']),
        'cases_with_observation_gaps': sum(1 for r in records if r['observation_gaps']),
        'qualification_cases_covered': sorted({q for r in records for q in r['qualification_cases']}),
        'qualification_cases_passed_selected': passed_selected,
        'qualification_cases_passed_full': passed_full,
        'qualification_cases_passed': passed_full,
    }
    report = {
        'version': 1, 'identity': identity, 'durable_bundle_root': str(durable_root),
        'summary': summary, 'qualification_by_id': per_q,
        'discrepancy_breakdown': breakdown, 'cases': records,
    }
    save(out_dir / 'suite-report.json', report)
    return report
