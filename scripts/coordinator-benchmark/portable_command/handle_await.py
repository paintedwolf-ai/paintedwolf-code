"""Follow a command that still runs until it has ended."""
from command_results import await_job, parse_content_json


def await_running_handle(application, session_id, cmd_result, *, send_calls):
    """What became of a command that came back while it still ran; None for one that had ended."""
    payload = parse_content_json(cmd_result)
    if (payload.get('state') or (cmd_result or {}).get('outcome')) != 'running':
        return None
    handle = payload.get('handle') or ((cmd_result or {}).get('data') or {}).get('handle') or (cmd_result or {}).get('handle') or ''
    if not handle:
        return {'handle': '', 'terminal': False, 'gaps': ['running_command_without_handle'],
                'wait_call_ids': [], 'output_call_ids': [], 'final_output': {}}
    return await_job(lambda args: send_calls(application, session_id, [{'name': 'command', 'args': args}])[0], handle)
