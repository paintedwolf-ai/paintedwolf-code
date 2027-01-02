"""Read-only SQLite audit loader and canonical receipt normalizer for Portable Command runs."""
import contextlib
import pathlib
import sqlite3
from vocab_catalog import load_wire_enum_group

# Eligible structural orchestration wrappers emitted by the program runtime
# (pipeline/list/loop containers with no direct native command or file effect).
ELIGIBLE_WRAPPER_OPS = {'program |', 'program ;', 'program &&', 'program ||', 'program for', 'program while', 'program if', 'program $()', 'program &'}

# Every commit that asked for a change of the plan, with what became of it.
PLAN_COMMITS = '''SELECT operation_id, position, tool_call_id, json_extract(commit_outcome, '$.status') AS outcome
    FROM record_commits
    WHERE session_id=? AND EXISTS (SELECT 1 FROM json_each(commit_requests) WHERE value->>'relation' = 'plan')
    ORDER BY created_at, operation_id, position'''


def _rows(db, sql, params):
    return [dict(r) for r in db.execute(sql, params).fetchall()]


def _table_exists(db, name):
    return db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", (name,)).fetchone() is not None


def query_db_audit(db_path, session_id, prelude_call_ids=()):
    """Read ALL authoritative SQLite rows for the isolated session, separating prelude from tested work."""
    uri = pathlib.Path(db_path).resolve().as_uri() + '?mode=ro'
    prelude_set = set(prelude_call_ids or ())
    with contextlib.closing(sqlite3.connect(uri, uri=True)) as db:
        db.row_factory = sqlite3.Row
        all_receipts = _rows(db, 'SELECT * FROM invocation_receipts WHERE session_id=? ORDER BY rowid', (session_id,))
        prelude_receipts = [r for r in all_receipts if r['tool_call_id'] in prelude_set]
        receipts = [r for r in all_receipts if r['tool_call_id'] not in prelude_set]
        r_ids = [r['id'] for r in receipts]
        r_ph = ','.join('?' for _ in r_ids) or "''"
        programs = _rows(db, f'SELECT * FROM invocation_programs WHERE parent_receipt_id IN ({r_ph}) ORDER BY rowid', r_ids) if r_ids else []
        p_ids = [p['id'] for p in programs]
        p_ph = ','.join('?' for _ in p_ids) or "''"
        executions = _rows(db, f'SELECT * FROM invocation_program_executions WHERE program_id IN ({p_ph}) ORDER BY program_id, ordinal', p_ids) if p_ids else []
        pins = _rows(db, f'SELECT * FROM invocation_program_revision_pins WHERE program_id IN ({p_ph}) ORDER BY program_id, execution_id, ordinal', p_ids) if p_ids else []
        out_cols = {r[1] for r in db.execute('PRAGMA table_info(invocation_program_outputs)').fetchall()} if p_ids else set()
        blob_json_expr = 'blob_json' if 'blob_json' in out_cols else "'' AS blob_json"
        outputs = _rows(db, f'SELECT id,program_id,execution_id,stream,reference,complete,redacted,preview,preview_truncated,line_count,inline_digest,blob_id,{blob_json_expr} FROM invocation_program_outputs WHERE program_id IN ({p_ph}) ORDER BY rowid', p_ids) if p_ids else []
        publications = _rows(db, f'SELECT * FROM invocation_program_publications WHERE program_id IN ({p_ph})', p_ids) if p_ids else []
        plan_commits = [
            {'id': f"{r['operation_id']}:{r['position']}", 'execution_id': r['operation_id'], 'tool_call_id': r['tool_call_id'], 'outcome': r['outcome']}
            for r in _rows(db, PLAN_COMMITS, (session_id,)) if r['tool_call_id'] not in prelude_set
        ] if _table_exists(db, 'record_commits') else []
        program_sources = _rows(db, f'SELECT program_id,source_unit_id,source_id,revision,sha256 FROM invocation_program_sources WHERE program_id IN ({p_ph})', p_ids) if p_ids and _table_exists(db, 'invocation_program_sources') else []
        plan_items = _rows(db, 'SELECT * FROM session_progress_items WHERE session_id=? ORDER BY ord', (session_id,)) if _table_exists(db, 'session_progress_items') else []
        o_ids = [o['id'] for o in outputs]
        o_ph = ','.join('?' for _ in o_ids) or "''"
        deliveries = _rows(db, f'SELECT * FROM invocation_program_deliveries WHERE output_id IN ({o_ph}) ORDER BY rowid', o_ids) if o_ids and _table_exists(db, 'invocation_program_deliveries') else []
        pin_segments = _rows(db, f'SELECT program_id,execution_id,first_ordinal,pin_count,body_sha256 FROM invocation_program_revision_pin_segments WHERE program_id IN ({p_ph}) ORDER BY execution_id, first_ordinal', p_ids) if p_ids and _table_exists(db, 'invocation_program_revision_pin_segments') else []
        windows = [w for w in _rows(db, 'SELECT id,session_id,tool_call_id,state FROM source_command_windows WHERE session_id=?', (session_id,))
                   if w['tool_call_id'] not in prelude_set]
        messages = [m for m in _rows(db, 'SELECT id,ord,role,tool_result_call_id,tool_result_json FROM messages WHERE session_id=? AND tool_result_call_id IS NOT NULL AND tool_result_call_id != "" ORDER BY ord', (session_id,))
                    if m['tool_result_call_id'] not in prelude_set]
        inventory = _rows(db, 'SELECT s.project_id,i.requested_generation,i.completed_generation,i.phase,i.file_count,i.snapshot_id FROM sessions s JOIN source_inventory_state i ON i.project_id=s.project_id WHERE s.id=?', (session_id,)) if _table_exists(db, 'sessions') and _table_exists(db, 'source_inventory_state') else []
        snap_ids = [r['snapshot_id'] for r in inventory if r.get('snapshot_id')]
        s_ph = ','.join('?' for _ in snap_ids) or "''"
        snapshots = _rows(db, f'SELECT id,file_count,capture_quality FROM source_snapshots WHERE id IN ({s_ph})', snap_ids) if snap_ids and _table_exists(db, 'source_snapshots') else []
        snap_roots = _rows(db, f'SELECT snapshot_id,root_path FROM source_snapshot_roots WHERE snapshot_id IN ({s_ph}) ORDER BY ordinal', snap_ids) if snap_ids and _table_exists(db, 'source_snapshot_roots') else []
        source_ledger_writes = [
            r for r in _rows(
                db,
                "SELECT o.id AS operation_id, o.tool_call_id, o.tool_name, o.origin, o.cause, "
                "e.path, e.op, e.before_version_id, e.after_version_id, "
                "COALESCE(vb.content_sha256, '') AS before_sha256, COALESCE(va.content_sha256, '') AS after_sha256 "
                "FROM source_operations o "
                "JOIN source_effects e ON e.operation_id = o.id "
                "LEFT JOIN source_versions vb ON vb.id = e.before_version_id "
                "JOIN source_versions va ON va.id = e.after_version_id "
                "WHERE o.session_id = ? AND o.tool_call_id != '' "
                "ORDER BY e.ordinal",
                (session_id,),
            )
            if r['tool_call_id'] not in prelude_set
        ] if (_table_exists(db, 'source_operations') and _table_exists(db, 'source_effects') and _table_exists(db, 'source_versions')) else []
    return {
        'prelude_receipts': prelude_receipts, 'invocation_receipts': receipts, 'invocation_programs': programs,
        'invocation_program_executions': executions, 'invocation_program_revision_pins': pins,
        'invocation_program_outputs': outputs, 'invocation_program_publications': publications,
        'plan_commits': plan_commits, 'invocation_program_sources': program_sources,
        'plan_items': plan_items, 'invocation_program_deliveries': deliveries,
        'invocation_program_revision_pin_segments': pin_segments,
        'source_inventory_state': inventory, 'source_snapshots': snapshots, 'source_snapshot_roots': snap_roots,
        'source_command_windows': windows, 'tool_result_messages': messages,
        'source_ledger_writes': source_ledger_writes,
    }


def _canonical_op(ex):
    op_id, native_cmd = ex.get('operation_id') or '', ex.get('native_command') or ''
    owner, canonical = ex.get('owner') or '', ex.get('canonical') or ''
    if op_id == 'write':
        return 'write'
    if (op_id == 'sed' or native_cmd == 'sed') and (ex.get('accepted_revision') or ex.get('published_revision')):
        return 'write'
    if op_id == 'http_request' or native_cmd == 'curl':
        return 'http_request'
    if op_id == 'read' and native_cmd in {'', 'cat', 'head', 'read'}:
        return 'read'
    if op_id == 'command' and native_cmd == 'external' and owner == 'processes':
        return 'external_exec'
    if native_cmd == 'tar' and owner == 'filesystem':
        if '-cjf' in canonical or ' -c' in f' {canonical}':
            return 'tar_create'
        if '-xjf' in canonical or ' -x' in f' {canonical}':
            return 'tar_extract'
    if owner == 'git' and (op_id == 'git add' or native_cmd == 'git add'):
        return 'git_add'
    if owner == 'git' and (op_id in {'git commit', 'git_commit'} or native_cmd == 'git commit'):
        return 'git_commit'
    if owner == 'filesystem' and (op_id == 'delete' or native_cmd == 'rm'):
        return 'delete'
    return native_cmd or op_id


def receipt_rows(audit, draft_bindings=None, check_calls=()):
    possible_effects = load_wire_enum_group("InvocationEffectCertainty", "possible")
    pubs_by_prog = {p['program_id']: p for p in audit['invocation_program_publications']}
    receipt_by_id = {r['id']: r for r in audit.get('invocation_receipts') or ()}
    call_by_prog = {
        p['id']: (receipt_by_id.get(p.get('parent_receipt_id')) or {}).get('tool_call_id') or ''
        for p in audit.get('invocation_programs') or ()
    }
    ledger_by_call = {}
    for w in audit.get('source_ledger_writes') or ():
        if w.get('op') in {'write', 'create'} and w.get('after_sha256'):
            ledger_by_call.setdefault(w['tool_call_id'], []).append(w)
    check_rids = {r['id'] for r in audit.get('invocation_receipts') or () if r.get('tool_call_id') in check_calls}
    check_pids = {p['id'] for p in audit.get('invocation_programs') or () if p.get('parent_receipt_id') in check_rids}
    receipts, effects = [], []
    wrappers = []
    for ex in audit['invocation_program_executions']:
        if ex.get('program_id') in check_pids:
            continue
        op_id, native_cmd = ex.get('operation_id') or '', ex.get('native_command') or ''
        if (op_id in ELIGIBLE_WRAPPER_OPS and not native_cmd
                and ex.get('effect_certainty') in {None, '', 'none'}
                and not ex.get('accepted_revision') and not ex.get('published_revision')):
            wrappers.append({
                'execution_id': ex['id'], 'program_id': ex.get('program_id'), 'operation_id': op_id,
                'owner': ex.get('owner'), 'state': ex.get('state'), 'status_code': ex.get('status_code'),
            })
            continue
        op = _canonical_op(ex)
        call_id = call_by_prog.get(ex.get('program_id'), '')
        call_ledger = ledger_by_call.get(call_id) or []
        ledger_write = call_ledger[0] if (call_ledger and ex.get('state') == 'completed' and (op == 'write' or op_id == 'sed' or native_cmd == 'sed')) else None
        if ledger_write is not None:
            op = 'write'
        write_pre_refused = op == 'write' and ex.get('state') == 'refused' and not ex.get('accepted_revision') and ex.get('effect_certainty') not in possible_effects
        outcome = 'rejected' if (op in {'source', 'unzip', 'delete', 'sed', 'awk', 'http_request'} and ex.get('state') == 'refused') or write_pre_refused else ex['state']
        row = {'execution_id': ex['id'], 'operation': op, 'outcome': outcome}
        effect = {'operation': op, 'outcome': outcome}
        if isinstance(ex.get('status_code'), int):
            row['status'] = ex['status_code']
        if ex.get('publication_eligible') in {0, 1}:
            row['publication_eligible'] = bool(ex['publication_eligible'])
        if ex.get('consumer_closed') == 1:
            row['closure'] = 'expected-consumer'
        dest_pin = next((p for p in audit['invocation_program_revision_pins']
                         if p['execution_id'] == ex['id'] and p.get('role') == 'destination'), None)
        if dest_pin and dest_pin.get('path'):
            pin_path = str(dest_pin['path'])
            if ('/scratch/' in pin_path or pin_path.startswith('@scratch/')) and op in {'mktemp', 'write'}:
                row['namespace'] = effect['namespace'] = 'session-temp'
            elif op in {'tar_create', 'tar_extract', 'mkdir'}:
                row['path'] = effect['path'] = pin_path.lstrip('./')
        if op == 'mkdir' and 'path' not in effect:
            toks = [t.rstrip(';') for t in (ex.get('canonical') or '').split() if not t.startswith('-') and t != 'mkdir']
            toks = [t for t in toks if t]
            if toks:
                row['path'] = effect['path'] = toks[-1].lstrip('./')
        if op == 'read' and draft_bindings:
            src_pin = next((p for p in audit['invocation_program_revision_pins']
                            if p['execution_id'] == ex['id'] and p.get('role') == 'source' and p.get('mode') in {'accepted_document', 'published_disk'}), None)
            if src_pin:
                b = draft_bindings.get(str(src_pin.get('path') or '').lstrip('./'))
                if isinstance(b, dict) and b.get('injected') is True and b.get('alias'):
                    doc_ok = (not src_pin.get('document_id') or b.get('document_id') == src_pin.get('document_id'))
                    if src_pin.get('mode') == 'accepted_document' and b.get('revision') == src_pin.get('document_revision') and doc_ok:
                        row['input_revision'] = b['alias']
                    elif src_pin.get('mode') == 'published_disk' and doc_ok:
                        pin_sha = src_pin.get('content_sha256') or src_pin.get('disk_sha256') or ''
                        if len(pin_sha) == 64 and b.get('sha256') == pin_sha and (not src_pin.get('document_revision') or b.get('revision') == src_pin.get('document_revision')):
                            row['input_revision'] = b['alias']
        if op == 'write' or ex.get('accepted_revision') or ex.get('published_revision'):
            pub = pubs_by_prog.get(ex['program_id'])
            pub_committed = bool(pub and pub.get('state') == 'committed' and pub.get('materialized') == 1)
            published = (bool(ex.get('published_revision')) and pub_committed) or (ledger_write is not None)
            accepted = bool(ex.get('accepted_revision')) or (published and ex.get('effect_certainty') == 'completed') or (ledger_write is not None)
            pin = next((p for p in audit['invocation_program_revision_pins'] if p['execution_id'] == ex['id'] and p['role'] == 'destination' and p.get('path')), None)
            if pin is None and published:
                pin = next((p for p in audit['invocation_program_revision_pins'] if p['execution_id'] == ex['id'] and p['role'] == 'source' and p.get('path')), None)
            if ledger_write is not None and ledger_write.get('path'):
                row['path'] = effect['path'] = str(ledger_write['path']).lstrip('./')
                row['source_ledger_before_sha256'] = ledger_write.get('before_sha256') or ''
                row['source_ledger_after_sha256'] = ledger_write.get('after_sha256') or ''
            elif pin:
                row['path'] = effect['path'] = str(pin['path']).lstrip('./')
            row['accepted'] = effect['accepted'] = accepted
            row['published'] = effect['published'] = published
        receipts.append(row)
        if ex.get('effect_certainty') in possible_effects or (op_id == 'write' and not write_pre_refused) or ledger_write is not None:
            effects.append(effect)
    return receipts, effects, wrappers
