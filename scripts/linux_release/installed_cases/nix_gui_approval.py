"""Observe and approve the fixed offline native Nix rehearsal's one-shot GUI action."""
import json
from pathlib import Path
import re
import shlex
import sys
import time

from .approval import selection
from .desktop_ui import DesktopUI
from .nix_workflows import SCRIPT, SOCKET
from .profile_observer import _database
from .records import CaseUnavailable


def offline_nix_command(program, nonce, mode, target, store_path):
    # Bind the program bytes in the reviewed command instead of reopening a mutable project script after approval.
    return shlex.join([str(Path(sys.executable).resolve()), '-I', '-c', SCRIPT, str(program), SOCKET,
                       nonce, mode, target, store_path])


def fixed_nix_command(turn, arguments):
    # Import the native inputs lazily because the caller also imports this adapter.
    from .package_development import native_nix_client, native_source_target
    if set(arguments) != {'command', 'capability_request'} or arguments['capability_request'] != {'host_execution': True}:
        raise ValueError('offline Nix rehearsal requires its single host-execution request')
    argv = shlex.split(arguments['command'])
    if (len(argv) != 10 or not re.fullmatch('[0-9a-f]{32}', argv[6])
            or argv[7] not in ('daemon', 'develop')):
        raise ValueError('Nix approval is outside the fixed offline rehearsal')
    program = native_nix_client()
    target, store_path = native_source_target(turn.app.binding, program) if argv[7] == 'develop' else ('', '')
    if arguments['command'] != offline_nix_command(program, argv[6], argv[7], target, store_path):
        raise ValueError('Nix approval differs from the fixed offline program or validated native inputs')


def pending(turn, arguments):
    with _database(turn.app) as db:
        records = db.execute(
            "SELECT id,session_id,kind,CASE WHEN length(CAST(payload_json AS BLOB))<=131072 "
            "THEN payload_json END FROM checkpoints WHERE status='pending' LIMIT 2").fetchall()
        if not records:
            return None
        if len(records) != 1 or records[0][1:3] != (turn.session_id, 'tool_approval'):
            raise ValueError('expected one pending desktop checkpoint for the owned Nix session')
        checkpoint, session, kind, raw = records[0]
        payload = json.loads(raw)
        call_id = payload['tool_call_id']
        calls = db.execute(
            "SELECT call.value FROM messages AS m, json_each(CASE WHEN length(CAST(m.tool_calls_json AS BLOB))"
            "<=131072 THEN m.tool_calls_json END) AS call WHERE m.session_id=? AND m.role='assistant' "
            "AND json_extract(call.value,'$.id')=? LIMIT 2", (session, call_id)).fetchall()
        approval = {'tool_call_id': call_id, 'plan': payload['approval_plan'],
                    'joined_count': payload.get('joined_count', 1),
                    'joined_tool_call_ids': payload.get('joined_tool_call_ids')}
        item = {'id': checkpoint, 'session_id': session, 'kind': kind, 'status': 'pending', 'tool_approval': approval}
        messages = [json.loads(row[0]) for row in calls]
        try:
            _, option = selection(item, session, messages, arguments)
        except ValueError as error:
            call = messages[0] if len(messages) == 1 else {}
            args = call.get('args')
            command = args.get('command') if isinstance(args, dict) else None
            plan = approval['plan']
            facts = {
                'matching_calls': len(messages), 'command_tool': call.get('name') == 'command',
                'command_matches': command == arguments['command'],
                'command_bytes': len(command.encode()) if isinstance(command, str) else None,
                'expected_command_bytes': len(arguments['command'].encode()),
                'capabilities_match': isinstance(args, dict) and args.get('capability_request') == arguments['capability_request'],
                'argument_keys_match': isinstance(args, dict) and set(args) == set(arguments),
                'arguments_referenced': bool(call.get('args_ref')), 'args_truncated': bool(call.get('args_truncated')),
                'args_malformed': bool(call.get('args_malformed')), 'single': approval['joined_count'] == 1,
                'joined_ids': bool(approval['joined_tool_call_ids']), 'pre_spawn': plan.get('stage') == 'pre_spawn',
                'host_execution': plan.get('subject', {}).get('kind') == 'host_execution',
                'held_release': plan.get('held_release') is not None,
            }
            raise ValueError(f'{error}; offline Nix observation {json.dumps(facts, sort_keys=True)}') from error
        choice = next(row for row in approval['plan']['options'] if row['id'] == option)
        label = choice['title']
        if not isinstance(label, str) or not label.strip() or len(label) > 128:
            raise ValueError('offline Nix one-shot option has no bounded visible title')
        choices = approval['plan']['options']
        if sum(row.get('title') == label for row in choices) != 1:
            raise ValueError('offline Nix one-shot option title is ambiguous')
        primary = approval['plan'].get('recommended_option_id') == option
        # GrantMenu includes the keyboard slot in an ungrouped once option's accessible name.
        if not primary and not choice.get('group', '').strip():
            label = f'1: {label}'
        return checkpoint, option, label, primary


def resolved(turn, checkpoint, option):
    with _database(turn.app) as db:
        row = db.execute(
            "SELECT status,resolved_by,EXISTS (SELECT 1 FROM people WHERE id=resolved_by_person_id),CASE WHEN length(CAST(result_json AS BLOB))"
            "<=65536 THEN result_json END FROM checkpoints WHERE id=? AND session_id=? AND kind='tool_approval'",
            (checkpoint, turn.session_id)).fetchone()
    if row is None:
        raise ValueError('owned Nix checkpoint vanished')
    if row[0] == 'pending':
        return False
    if row[:2] != ('approved', 'human') or not row[2]:
        raise ValueError('owned Nix checkpoint was not approved by a person')
    result = json.loads(row[3])
    decision = result.get('tool', result)
    if decision.get('Approved') is not True or decision.get('OptionID') != option or decision.get('GrantIDs'):
        raise ValueError('Nix GUI decision differs from the one-shot option')
    return True


def approve_nix_host_once(turn, arguments):
    return _approve_once(turn, arguments, fixed_nix_command)


def _approve_once(turn, arguments, validate):
    validate(turn, arguments)
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        candidate = pending(turn, arguments)
        if candidate:
            break
        time.sleep(0.1)
    else:
        raise CaseUnavailable('the fixed offline Nix GUI turn has no pending checkpoint')
    checkpoint, option, label, primary = candidate
    with DesktopUI(turn.app) as ui:
        if primary:
            button = ui.find(ui.api.ROLE_PUSH_BUTTON, label)
        else:
            menu = ui.find(ui.api.ROLE_COMBO_BOX, 'Other choices')
            action = menu.queryAction()
            if action.nActions != 1 or action.doAction(0) is not True:
                raise ValueError('offline Nix additional choices menu refused to open')
            button = ui.find(ui.api.ROLE_MENU_ITEM, label)
        if pending(turn, arguments) != candidate:
            raise ValueError('offline Nix approval changed before its visible one-shot decision')
        validate(turn, arguments)
        action = button.queryAction()
        if action.nActions != 1 or action.doAction(0) is not True:
            raise ValueError('offline Nix one-shot button refused its action')
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        if resolved(turn, checkpoint, option):
            receipt = {'checkpoint_id': checkpoint, 'option_id': option, 'status': 'approved', 'via': 'atspi_ui',
                       'actor': 'automated_fixture', 'recorded_resolution_route': 'human'}
            turn.observations['host_execution_approval'] = receipt
            return receipt
        time.sleep(0.1)
    raise CaseUnavailable('visible Nix one-shot decision did not resolve its checkpoint')
