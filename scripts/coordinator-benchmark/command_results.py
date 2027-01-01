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
