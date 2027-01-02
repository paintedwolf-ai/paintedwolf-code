"""The commands with which an agent coordinates work through its session records, for scripted turns."""
import json
import re

RECORDS = '"$db/records.db"'
# One worker that finished or asks something, and every worker at rest.
WORKER_CAME_BACK = (f'wait {RECORDS} "SELECT reason, subject FROM requirements '
                    'WHERE kind = \'workers_idle\' AND reason <> \'workers_running\'"')
WORKERS_AT_REST = (f'wait {RECORDS} "SELECT state, reason FROM requirements '
                   'WHERE kind = \'workers_idle\' AND state IN (\'met\', \'blocked\')"')


def literal(value):
    """A value as SQL; lists and objects become their JSON text."""
    if value is None:
        return 'NULL'
    if isinstance(value, bool) or not isinstance(value, (str, int, list, tuple, dict)):
        raise TypeError('no SQL literal for ' + repr(value))
    if isinstance(value, int):
        return str(value)
    if not isinstance(value, str):
        value = json.dumps(value, ensure_ascii=False)
    return "'" + value.replace("'", "''") + "'"


def command(*statements):
    """One command that runs the statements, as a single change when there are several."""
    if len(statements) > 1:
        statements = ('BEGIN', *statements, 'COMMIT')
    return {'command': f'sqlite3 {RECORDS} <<\'SQL\'\n' + ''.join(s + ';\n' for s in statements) + 'SQL'}


def insert(relation, *rows):
    """The statement that adds rows with the same columns."""
    columns = list(rows[0])
    if any(list(row) != columns for row in rows):
        raise ValueError('rows of one insert name the same columns')
    return f'INSERT INTO {relation}({", ".join(columns)}) VALUES ' + ', '.join(
        '(' + ', '.join(literal(value) for value in row.values()) + ')' for row in rows)


def worker(name, agent_type, *, goal, done_when, mode, paths, **columns):
    """One worker with a single completion criterion."""
    return {'name': name, 'agent_type': agent_type, 'scope': {'mode': mode, 'paths': list(paths)},
            'brief': {'goal': goal, 'done_when': [done_when]}, **columns}


def worker_name(label):
    """A worker name made from a task's label."""
    return re.sub(r'[^a-z0-9]+', '-', label.lower()).strip('-')


def start(*workers):
    return command(insert('workers', *workers))


def instruct(name, text, **columns):
    return command(insert('instructions', {'worker_id': name, 'text': text, **columns}))


def answer(request_id, text):
    """Answer a worker's question."""
    return command(insert('decision_answers', {'request_id': request_id, 'answer': text}))


def land(result, resolutions=()):
    return command(insert('landings', {'overlay_id': result, **({'resolutions': list(resolutions)} if resolutions else {})}))


def reject(result, reason):
    return command(insert('rejections', {'overlay_id': result, 'reason': reason}))


def shelve(result, reason):
    return command(insert('shelvings', {'overlay_id': result, 'reason': reason}))


def changes(result):
    """Show what a result changes."""
    return command(f'SELECT path, status, conflict_tier, hunk_count, resolution FROM result_changes WHERE overlay_id = {literal(result)}')


def results_to_decide():
    """Show each worker's result that can still land."""
    return command('SELECT w.name, r.overlay_id FROM worker_rounds r JOIN workers w ON w.worker_id = r.worker_id '
                   "WHERE EXISTS (SELECT 1 FROM json_each(r.decide_with) WHERE value = 'landings')")


def stop(name, reason):
    return command(f"UPDATE workers SET stop = 'requested', stop_reason = {literal(reason)} WHERE name = {literal(name)}")


def ask(question, options=()):
    """A worker's question to its coordinator, which parks the worker."""
    return command(insert('decision_requests', {'question': question, **({'options': list(options)} if options else {})}))


def note(text):
    """A worker's message to its coordinator."""
    return command(insert('notes', {'text': text}))


def deliver(summary, objectives_met, *, leg_status='complete', **columns):
    """A worker's own result, which ends its round."""
    return command(insert('deliveries', {'leg_status': leg_status, 'summary': summary, 'objectives_met': objectives_met, **columns}))


def verdict(value, cited_evidence=(), cited_urls=()):
    return command(insert('verdicts', {'verdict': value, 'cited_evidence': list(cited_evidence),
                                       **({'cited_urls': list(cited_urls)} if cited_urls else {})}))


def leave_phase(transition='next'):
    return command(insert('phase_exits', {'transition_id': transition}))


def wait(program, seconds):
    """Run a wait with a time limit."""
    return {'command': f'timeout {seconds} {program}'}


def wait_for_endpoint(target, protocol='http'):
    """The wait until an endpoint answers."""
    method = " AND method = 'GET'" if protocol == 'http' else ''
    return (f'wait {RECORDS} "SELECT target, status FROM endpoint_readiness '
            f"WHERE target = '{target}' AND protocol = '{protocol}'{method} AND ready\"")


def writes(args, *relations):
    """Whether a command's arguments change only the named relations."""
    text = str((args or {}).get('command') or '')
    if not text.startswith(f'sqlite3 {RECORDS} <<'):
        return False
    changed = re.findall(r'^(?:INSERT INTO|UPDATE|DELETE FROM) (\w+)', text, re.MULTILINE)
    return bool(changed) and set(changed) <= set(relations)


def finding(summary, ref=''):
    """A worker's finding for the workers beside it."""
    return command(insert('shared_findings', {'summary': summary, 'ref': ref}))


def recorded_lines(handle):
    """Show again what an earlier observation recorded."""
    return command(f'SELECT line_no, text FROM observation_lines WHERE handle_id = {literal(handle)} ORDER BY line_no')


def search(query):
    """Search what this chat and its workers observed."""
    return command(f'SELECT handle_id, session_id, kind, snippet FROM search WHERE query = {literal(query)}')


def ask_secret(question, name, purpose):
    """Ask the person for a secret, which ends the turn until they answer."""
    return command(insert('user_questions', {'question': question, 'response_type': 'secret',
                                             'secret': {'name': name, 'purpose': purpose}}))


def wait_job(handle, seconds):
    """Wait until a running command ends."""
    return wait(f'wait {handle}', seconds)


def sandbox_refusals(handle):
    """Show what the sandbox refused a command, and whether that list may lack some."""
    return {'command': f'sqlite3 -json -readonly {RECORDS} "SELECT refusal_witness FROM confinement WHERE task_id = '
                       f"{literal(handle)}; SELECT target FROM sandbox_refusals WHERE task_id = {literal(handle)}\""}


def job_output(handle):
    """Show how a command that ran on ended and what it printed, as JSON rows."""
    return {'command': f'sqlite3 -json -readonly {RECORDS} "SELECT ended_at, exit_code FROM process_details WHERE id = '
                       f"{literal(handle)}; SELECT text FROM output WHERE task_id = {literal(handle)} ORDER BY seq\""}
