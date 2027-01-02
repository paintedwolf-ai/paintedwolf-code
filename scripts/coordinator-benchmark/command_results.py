"""What a command returned, and how one that runs on after its call ended."""
import json
from typing import Any

import record_rows


def parse_content_json(tool_result):
    """The JSON body of a tool result, without the text around it; {} when it has none."""
    body = (tool_result or {}).get('content') if (tool_result or {}).get('content') is not None else (tool_result or {}).get('result')
    if isinstance(body, dict):
        return body
    text = body.strip() if isinstance(body, str) else ''
    while text.startswith('[') and '\n' in text:
        text = text.split('\n', 1)[1].strip()
    if not text.startswith('{'):
        return {}
    try:
        # What the command changed is told below the object.
        return json.JSONDecoder().raw_decode(text)[0]
    except ValueError:
        return {}


def statement_refusal(result) -> str:
    """The code with which the command stopped at a statement that the product refused; '' when it refused none."""
    refusal = parse_content_json(result).get('refusal')
    return str(refusal.get('code') or '') if isinstance(refusal, dict) else ''


def _rows(text):
    """The rows of the JSON arrays that sqlite3 printed one after the other."""
    rows, text = [], text.strip()
    while text:
        array, end = json.JSONDecoder().raw_decode(text)
        rows += array
        text = text[end:].strip()
    return rows


def read_job(result) -> dict[str, Any]:
    """What `record_rows.job_output` showed: whether the command is known and has ended, its exit code and its output."""
    if (result or {}).get('outcome') == 'rejected':
        return {'known': False, 'gap': 'command_output_rejected'}
    body = parse_content_json(result)
    try:
        rows = _rows(body.get('stdout') or '')
    except ValueError:
        return {'known': False, 'gap': 'command_output_truncated'}
    details = [row for row in rows if 'exit_code' in row]
    if len(details) != 1:
        return {'known': False, 'gap': 'command_output_missing'}
    return {'known': True, 'running': not details[0]['ended_at'], 'exit_code': details[0]['exit_code'],
            'stdout': ''.join(row['text'] for row in rows if 'text' in row)}


def ended_wait(messages, program_id, *, tool_call_id=None):
    """The message that gave the model the end of this wait, and the exit status in it; ('', None) without one."""
    for message in reversed(messages or []):
        text = message.get('content')
        if not isinstance(text, str) or '{' not in text:
            continue
        try:
            result = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
        except ValueError:
            continue
        if result.get('state') != 'completed':
            continue
        if program_id and result.get('program_id') == program_id:
            return text, result.get('status')
        if tool_call_id and (message.get('tool_call_id') == tool_call_id or f'"tool_call_id":"{tool_call_id}"' in text):
            return text, result.get('status')
    return '', None


def told_refusals(result) -> dict[str, Any]:
    """The refused targets that the command's refusal rows name, and how complete they say they are."""
    rows = _rows(parse_content_json(result).get('stdout') or '')
    return {'targets': [row['target'] for row in rows if 'target' in row],
            'witness': next((row['refusal_witness'] for row in rows if 'refusal_witness' in row), None)}


def await_job(call, handle, *, polls=2, seconds=120) -> dict[str, Any]:
    """Wait for the command and read its output; `call` runs one command and returns its id and its result."""
    wait_ids, output_ids, gaps, job = [], [], [], {}
    for _ in range(polls):
        wait_id, waited = call(record_rows.wait_job(handle, seconds))
        wait_ids.append(wait_id)
        if (waited or {}).get('outcome') == 'rejected':
            gaps.append('command_wait_rejected')
            break
        output_id, result = call(record_rows.job_output(handle))
        output_ids.append(output_id)
        job = read_job(result)
        if not job['known']:
            gaps.append(job['gap'])
            break
        if not job['running']:
            break
        gaps.append('command_wait_timeout')
    terminal = job.get('running') is False
    return {'handle': handle, 'terminal': terminal, 'gaps': [] if terminal else list(dict.fromkeys(gaps)),
            'wait_call_ids': wait_ids, 'output_call_ids': output_ids,
            'final_output': {'stdout': job.get('stdout', ''), 'running': job.get('running'), 'exit_code': job.get('exit_code')}}
