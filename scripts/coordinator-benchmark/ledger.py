"""Benchmark projections and exact protocol timestamps over typed application evidence."""
from datetime import datetime
from decimal import Decimal
import json
import pathlib
import sys

_SCRIPTS_DIR = str(pathlib.Path(__file__).resolve().parent.parent)
if _SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, _SCRIPTS_DIR)
import vocab_catalog

WORKER_STATUS_CANCELED = vocab_catalog.worker_canceled_status()
# A coordinator can decide to land or reject an overlay. Aborting also
# discharges the obligation, but losing an orphaned overlay does not.
OVERLAY_DECISIONS = vocab_catalog.require_declared_members("WorkerMergeStatus", ("merged", "rejected"))
DISCHARGED_OVERLAYS = OVERLAY_DECISIONS | vocab_catalog.require_declared_members("WorkerMergeStatus", ("aborted",))
import re
from capture_storage import outcomes_directory
from episode_evidence import read, member


def instant(value):
    match = re.fullmatch(r'(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})', value)
    if not match:
        raise ValueError('invalid application timestamp')
    whole = datetime.fromisoformat(match[1] + match[3].replace('Z', '+00:00'))
    return Decimal(int(whole.timestamp())) + Decimal('0.' + (match[2] or '0'))


def session_ids(facts):
    return [s['id'] for s in facts['sessions']]


def jobs(facts, session_id):
    return [{**job, 'merge_status': job.get('merge_status', ''), 'error': job.get('error', ''),
             'mode': job['scope']['mode'], 'paths': sorted(job['scope'].get('paths') or [])}
            for job in facts['workers'] if job.get('parent_session_id') == session_id]


def scripted_outcome(capture, job_id):
    """Read the latest private receipt for a scripted worker."""
    path = outcomes_directory(capture) / (job_id + '.json')
    history = json.loads(path.read_text()) if path.is_file() else []
    return history[-1] if history else None


def scripted_execution_errors(capture, case, spec):
    if (spec.get('setup') or {}).get('policy') != 'scripted':
        return []
    seeds = {entry['job_id'] for entry in (case.get('prepared_overlays') or {}).get('overlays', [])}
    executed = jobs(read(capture, case['session_id']), case['session_id'])
    errors = []
    for job in executed:
        if job['id'] in seeds:
            continue
        path = outcomes_directory(capture) / (job['id'] + '.json')
        history = json.loads(path.read_text()) if path.is_file() else []
        if (not history and job['status'] != WORKER_STATUS_CANCELED) or any(event.get('kind') == 'error' for event in history):
            errors.append(job['id'])
    return errors


def assistant_calls(facts, session_id):
    return [{'id': m['id'], 'ord': m['ord'], 'calls': m['tool_calls']}
            for m in member(facts, session_id)['messages']
            if m['role'] == 'assistant' and m['origin'] == 'model' and m.get('tool_calls')]


def tool_results(facts, session_ids):
    results = []
    for session in facts['sessions']:
        if session['id'] not in session_ids:
            continue
        for message in session['messages']:
            result = message.get('tool_result')
            if message['role'] != 'tool' or not result:
                continue
            invocation = result.get('invocation') or {}
            results.append({'session_id': session['id'], 'ord': message['ord'],
                            'tool': invocation.get('tool') or result.get('tool'),
                            'tool_call_id': result.get('tool_call_id') or invocation.get('tool_call_id'),
                            'args': result.get('tool_args') or {}, 'outcome': result.get('outcome'),
                            'codes': result.get('codes') or [], 'content': result.get('content') or '',
                            'invoked': invocation.get('invoked')})
    return results


def checkpoints(facts, session_ids):
    return [{'id': card['id'], 'session_id': session['id'], 'status': card['status'],
             'created_at': card['issued_at'], 'tool_call_id': card['tool_approval']['tool_call_id'],
             'subject': card['tool_approval']['plan']['subject']['kind'],
             **({'targets': card['tool_approval']['plan']['subject']['targets']}
                if card['tool_approval']['plan']['subject'].get('targets') else {})}
            for session in facts['sessions'] if session['id'] in session_ids
            for card in session['checkpoints'] if card['kind'] == 'tool_approval']


def invocations(facts, session_id):
    return member(facts, session_id)['invocations'] or []


def written_rows(facts, session_id, relation):
    """The rows of one relation that the session's own statements wrote."""
    return [row for row in member(facts, session_id)['records']
            if row['relation'] == relation and row['status'] != 'refused']


def file_writes(facts, session_id, path):
    write_ops = vocab_catalog.source_write_change_ops()
    return [effect for effect in facts['effects'] if effect['session_id'] == session_id
            and effect['path'] == path and effect['op'] in write_ops]
