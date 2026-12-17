"""Drive one actual installed PTY through its ordinary terminal tool lifecycle."""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import stat
import re
import shlex
import sys
import tempfile
import uuid

from .app import InstalledApp
from .approval import token
from .provider import MODEL, ProviderFixture
from .workflow import ToolTurn, accepted, wait_settled

INPUT = 'wolf-🐺'
SCRIPT = '''import json, os, pathlib, signal, sys
signal.alarm(30)
print('Installed terminal fixture ready.', flush=True)
value = sys.stdin.readline().rstrip('\\r\\n')
status = dict(line.split(':', 1) for line in pathlib.Path('/proc/self/status').read_text().splitlines() if ':' in line)
pathlib.Path('qualification-terminal.json').write_text(json.dumps({
    'input': value, 'stdin_tty': os.isatty(0), 'stdout_tty': os.isatty(1),
    'no_new_privs': int(status['NoNewPrivs']), 'seccomp': int(status['Seccomp']),
    'effective_capabilities': int(status['CapEff'], 16)}))
print('Installed terminal fixture finished.', flush=True)
raise SystemExit(0 if value == 'wolf-🐺' else 73)
'''
TOOLS = ('terminal_open', 'terminal_send', 'terminal_read', 'terminal_close')
READS = tuple(f'terminal-fixture-read-{index}' for index in range(3))
SAVED = 'terminal-fixture-saved'
SAVED_NAME = 'installed-terminal-settled.json'
CALL_TOOLS = {'terminal-fixture-open': 'terminal_open', 'terminal-fixture-send': 'terminal_send',
              **{read: 'terminal_read' for read in READS}, SAVED: 'terminal_read',
              'terminal-fixture-close': 'terminal_close'}
PHASE_ORDER = tuple(CALL_TOOLS)
REQUIRED_PREV = {'terminal-fixture-open': None, 'terminal-fixture-send': 'terminal-fixture-open',
                 READS[0]: 'terminal-fixture-send', READS[1]: READS[0], READS[2]: READS[1],
                 SAVED: READS[0], 'terminal-fixture-close': SAVED}
FIXED_PHASES = {'terminal_open': 'terminal-fixture-open', 'terminal_send': 'terminal-fixture-send',
                'terminal_close': 'terminal-fixture-close'}
READ_LIMITS = {'idle_ms': 100, 'timeout_ms': 2000, 'max_bytes': 4096}


def _extract_tool_json(raw: str) -> str:
    text = raw.strip()
    if text.startswith('{'):
        return text
    if text.startswith('Data from tool:'):
        text = text.split('Data from tool:', 1)[1].lstrip()
    if '\nData from host' in text:
        text = text.split('\nData from host', 1)[0].strip()
    if text.startswith('[terminal_session#'):
        _, _, rest = text.partition('\n')
        text = rest.strip()
    return text


def _reconcile_messages(messages: list[dict]) -> tuple[dict[str, str], dict[str, str]]:
    last_user = max((i for i, row in enumerate(messages) if row['role'] == 'user'), default=-1)
    emitted_to_phase: dict[str, str] = {}
    emitted_phases: set[str] = set()
    last_phase_index = -1
    read_index = 0
    results: dict[str, str] = {}
    for row in messages[last_user + 1:]:
        role = row['role']
        if role == 'assistant':
            for tc in row.get('tool_calls') or ():
                tc_id = tc.get('id') if isinstance(tc, dict) else None
                fn = tc.get('function') if isinstance(tc, dict) else None
                fn_name = fn.get('name') if isinstance(fn, dict) else None
                if not isinstance(tc_id, str) or not tc_id or not isinstance(fn_name, str):
                    raise ValueError('terminal fixture received malformed assistant tool call')
                if fn_name == 'terminal_read' and 'save_as' in _arguments(fn):
                    phase_id = SAVED
                elif fn_name == 'terminal_read':
                    phase_id = f'terminal-fixture-read-{read_index}'
                    read_index += 1
                else:
                    phase_id = FIXED_PHASES.get(fn_name)
                if (phase_id not in CALL_TOOLS
                        or (tc_id.startswith('terminal-fixture-') and tc_id != phase_id)
                        or tc_id in emitted_to_phase or phase_id in emitted_phases):
                    raise ValueError('terminal fixture received foreign or duplicate assistant tool call')
                phase_index = PHASE_ORDER.index(phase_id)
                required = REQUIRED_PREV[phase_id]
                if (phase_index <= last_phase_index
                        or (required is not None and required not in emitted_phases)
                        or len(emitted_phases) != len(results)):
                    raise ValueError('terminal fixture received out-of-order assistant tool call')
                emitted_to_phase[tc_id] = phase_id
                emitted_phases.add(phase_id)
                last_phase_index = phase_index
        elif role == 'tool':
            identifier = row.get('tool_call_id')
            phase_id = emitted_to_phase.get(identifier) if isinstance(identifier, str) else None
            if phase_id is None or phase_id in results:
                raise ValueError('terminal fixture received foreign or duplicate tool results')
            results[phase_id] = row.get('content')
    if len(results) != len(emitted_to_phase):
        raise ValueError('terminal fixture omitted the last tool result')
    return results, emitted_to_phase


def _arguments(function: dict) -> dict:
    raw = function.get('arguments')
    value = json.loads(raw) if isinstance(raw, str) and raw else {}
    if not isinstance(value, dict):
        raise ValueError('terminal fixture received malformed tool arguments')
    return value


def _object(raw: str) -> dict:
    if not isinstance(raw, str) or len(raw.encode()) > 128 << 10:
        raise ValueError('terminal fixture omitted a bounded structured result')
    value = json.loads(_extract_tool_json(raw))
    if not isinstance(value, dict):
        raise ValueError('terminal fixture expected an object')
    return value


def document(raw: str, identifier: str | None = None) -> dict:
    return _confined(_object(raw), identifier)


def _confined(value: dict, identifier: str | None) -> dict:
    if (not isinstance(value, dict) or not token(value.get('id')) or len(value['id']) > 128
            or identifier is not None and value['id'] != identifier
            or value.get('confined') is not True or value.get('host_execution', False) is not False):
        raise ValueError('terminal fixture changed its handle or lost its applied boundary')
    return value


def _read_request(identifier: str) -> dict:
    return {'id': identifier, **READ_LIMITS}


def _page(value: dict, identifier: str, cursor: int) -> dict:
    data = _confined(value, identifier)
    if (type(data.get('running')) is not bool or data.get('truncated') is not False
            or data.get('page_continuation') is not False or data.get('evicted_bytes') != 0
            or not isinstance(data.get('text'), str)
            or any(type(data.get(k)) is not int for k in (
                'start_cursor', 'next_cursor', 'available_through_cursor', 'bytes_returned', 'evicted_bytes'))):
        raise ValueError('terminal fixture lost its complete bounded observation')
    size = len(data['text'].encode())
    if (size > READ_LIMITS['max_bytes'] or size != data['bytes_returned'] or data['start_cursor'] != cursor
            or data['next_cursor'] != cursor + size or data['available_through_cursor'] != data['next_cursor']):
        raise ValueError('terminal fixture lost output or replayed its cursor')
    if data['running'] and 'exit_code' in data:
        raise ValueError('terminal fixture received a premature exit code')
    if not data['running'] and (type(data.get('exit_code')) is not int or data['exit_code'] != 0):
        raise ValueError('terminal fixture did not exit successfully after producing output')
    return data


def settled_page(raw: bytes, identifier: str, cursor: int) -> dict:
    """Validate the saved post-exit page: nothing new, same handle and cursor."""
    if not isinstance(raw, bytes) or len(raw) > READ_LIMITS['max_bytes'] << 1:
        raise ValueError('terminal fixture saved page exceeds its bound')
    value = json.loads(raw)
    if not isinstance(value, dict):
        raise ValueError('terminal fixture saved page is not an object')
    data = _page(value, identifier, cursor)
    if data['running'] or data['text'] or data['bytes_returned']:
        raise ValueError('terminal fixture saved page observed output after exit')
    return data


def _saved(raw: str, identifier: str) -> dict:
    value = _object(raw)
    saved = value.get('saved')
    if (set(value) != {'id', 'running', 'saved'} or value['id'] != identifier or value['running'] is not False
            or not isinstance(saved, dict) or saved.get('path') != '@scratch/' + SAVED_NAME
            or saved.get('rel_path') != SAVED_NAME or saved.get('python_path') != '/workspace/@scratch/' + SAVED_NAME
            or saved.get('format') != 'json' or saved.get('complete') is not True
            or saved.get('producer_truncated', False) is not False or saved.get('export_truncated', False) is not False
            or type(saved.get('bytes')) is not int or not 0 < saved['bytes'] <= READ_LIMITS['max_bytes'] << 1):
        raise ValueError('terminal fixture did not save its settled page to the requested scratch file')
    return saved


def _check_order(results: dict) -> None:
    present = [name in results for name in PHASE_ORDER]
    reads = [read in results for read in READS]
    if any(later and not earlier for earlier, later in zip(reads, reads[1:])):
        raise ValueError('terminal fixture received out-of-order phase results')
    for index, name in enumerate(PHASE_ORDER):
        required = REQUIRED_PREV[name]
        if present[index] and required is not None and required not in results:
            if name == 'terminal-fixture-close':
                raise ValueError('terminal fixture closed before its actual PTY observation')
            raise ValueError('terminal fixture received out-of-order phase results')


class TerminalProvider(ProviderFixture):
    def __init__(self, command: str):
        super().__init__([{'name': 'terminal_open', 'arguments': {'command': command, 'observe': 'ack'}}])
        self.command = command
        self._settled_phases: dict[str, str] = {}

    def _bound(self, rows: list[dict], receipt) -> dict[str, str] | None:
        # The host mints its own call IDs, so rows bind to the provider turn
        # through the IDs the provider was shown, never through fixture names.
        with self.lock:
            phases = dict(self._settled_phases)
        if not phases:
            return None
        selected = {}
        for row in rows:
            phase = phases.get(row.get('tool_call_id'))
            if (phase is None or phase in selected or row.get('outcome') != 'completed'
                    or row.get('tool') != CALL_TOOLS[phase] or not receipt(row)):
                raise ValueError('terminal fixture received an unrelated or duplicate observation')
            selected[phase] = row.get('content')
        return selected if len(selected) == len(phases) else None

    def observed_lifecycle(self, rows: list[dict]) -> bool:
        selected = self._bound(rows, lambda row: True)
        return selected is not None and self.step(selected) is None

    def transcript_results(self, rows: list[dict]) -> dict[str, str]:
        selected = self._bound(rows, _invoked)
        if selected is None:
            raise ValueError('terminal transcript omitted actual unique completed invocations')
        return selected

    def step(self, results: dict[str, str]) -> tuple[str, str, dict] | None:
        if not isinstance(results, dict) or not set(results) <= CALL_TOOLS.keys():
            raise ValueError('terminal fixture received undeclared phase results')
        _check_order(results)
        if 'terminal-fixture-open' not in results:
            return 'terminal-fixture-open', 'terminal_open', {'command': self.command, 'observe': 'ack'}
        opened = document(results['terminal-fixture-open'])
        identifier = opened['id']
        if opened.get('running') is not True or opened.get('observe') != 'ack':
            raise ValueError('terminal fixture did not open a live confined PTY')
        if 'terminal-fixture-send' not in results:
            return 'terminal-fixture-send', 'terminal_send', {'id': identifier, 'input': INPUT + '{Enter}', 'observe': 'ack'}
        sent = document(results['terminal-fixture-send'], identifier)
        if type(sent.get('running')) is not bool:
            raise ValueError('terminal send omitted its actual running state')
        paged = self._paged(results, identifier)
        if isinstance(paged, tuple):
            return paged
        if SAVED not in results:
            return SAVED, 'terminal_read', {**_read_request(identifier), 'save_as': SAVED_NAME}
        _saved(results[SAVED], identifier)
        if 'terminal-fixture-close' not in results:
            return 'terminal-fixture-close', 'terminal_close', {'id': identifier}
        closed = document(results['terminal-fixture-close'], identifier)
        if closed.get('closed') is not True or type(closed.get('exit_code')) is not int or closed['exit_code'] != 0:
            raise ValueError('terminal fixture did not close its exact completed PTY')
        return None

    def _paged(self, results: dict[str, str], identifier: str) -> tuple[str, str, dict] | int:
        """Return the next read to issue, or the final byte cursor once the PTY exited."""
        cursor = 0
        chunks = []
        for index, call in enumerate(READS):
            if call not in results:
                if SAVED in results or 'terminal-fixture-close' in results:
                    raise ValueError('terminal fixture closed before output settled')
                return call, 'terminal_read', _read_request(identifier)
            page = _page(_object(results[call]), identifier, cursor)
            cursor = page['next_cursor']
            chunks.append(page['text'])
            if page['running']:
                continue
            # PTY reads can split lines and SGR sequences. Check markers only
            # after validating the original byte cursor of every page.
            normalized = re.sub(r'\x1b\[[0-9;:]*m', '', ''.join(chunks))
            markers = [line.strip() for line in normalized.splitlines()
                       if line.strip() in ('Installed terminal fixture ready.', 'Installed terminal fixture finished.')]
            if markers != ['Installed terminal fixture ready.', 'Installed terminal fixture finished.']:
                raise ValueError('terminal fixture did not report ready then finished on the PTY')
            if any(later in results for later in READS[index + 1:]):
                raise ValueError('terminal fixture received reads after its completed PTY')
            return cursor
        raise ValueError('terminal fixture did not finish within its bounded read sequence')

    def settled_cursor(self, results: dict[str, str]) -> int:
        identifier = document(results['terminal-fixture-open'])['id']
        cursor = self._paged(results, identifier)
        if isinstance(cursor, tuple):
            raise ValueError('terminal fixture has not finished paging')
        return cursor

    def completion(self, request: dict) -> dict:
        if not isinstance(request, dict) or request.get('model') != MODEL:
            raise ValueError('terminal fixture received a foreign provider request')
        messages, tools = request.get('messages'), request.get('tools')
        if (not isinstance(messages, list) or not messages or not isinstance(tools, list)
                or any(not isinstance(row, dict) or not isinstance(row.get('role'), str) for row in messages)):
            raise ValueError('terminal fixture requires structured messages and tools')
        results, phases = _reconcile_messages(messages)
        step = self.step(results)
        if step is None:
            message, reason = {'role': 'assistant', 'content': 'Installed terminal fixture complete.'}, 'stop'
        else:
            call, tool, arguments = step
            available = {row['function']['name'] for row in tools
                         if isinstance(row, dict) and row.get('type') == 'function'
                         and isinstance(row.get('function'), dict) and isinstance(row['function'].get('name'), str)}
            if tool not in available:
                raise ValueError('installed host did not offer the required terminal tool')
            message = {'role': 'assistant', 'content': None, 'tool_calls': [{'id': call, 'type': 'function',
                       'function': {'name': tool, 'arguments': json.dumps(arguments)}}]}
            reason = 'tool_calls'
        with self.lock:
            if len(self.observations) >= 16:
                raise ValueError('terminal fixture exceeded its bounded protocol exchanges')
            if step is None:
                self._settled_phases = phases
            self.observations.append({'phase': 'finished' if step is None else step[1],
                                      'result_ids': sorted(results), 'model': MODEL})
        return {'id': 'terminal-fixture-completion', 'object': 'chat.completion', 'created': 1,
                'model': MODEL, 'choices': [{'index': 0, 'message': message, 'finish_reason': reason}],
                'usage': {'prompt_tokens': 1, 'completion_tokens': 1, 'total_tokens': 2}}


def _invoked(row: dict) -> bool:
    invocation = row.get('invocation')
    return (token(row.get('tool_call_id')) and isinstance(invocation, dict)
            and invocation.get('tool') == row.get('tool') and invocation.get('invoked') is True
            and invocation.get('status') == 'completed')


def saved_scratch_file(saved: dict, root: Path | None = None) -> bytes:
    """Read the one saved page from the disposable profile's session scratch."""
    root = Path.home() / '.config/paintedwolf/scratch' if root is None else root
    matches = sorted(root.glob('*/' + SAVED_NAME))
    if len(matches) != 1:
        raise ValueError('terminal fixture saved page is not uniquely present in session scratch')
    info = matches[0].lstat()
    if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_size != saved['bytes']
            or matches[0].resolve(strict=True) != matches[0]):
        raise ValueError('terminal fixture saved page is not the reported private regular file')
    return matches[0].read_bytes()


def terminal_interaction(binding: dict) -> tuple[str, dict, dict]:
    with tempfile.TemporaryDirectory(prefix='paintedwolf-installed-terminal-') as directory:
        project = Path(directory)
        fixture = project / 'terminal.py'
        fixture.write_text(SCRIPT)
        command = shlex.join([str(Path(sys.executable).resolve()), str(fixture)])
        with TerminalProvider(command) as provider:
            with InstalledApp(binding) as app, ToolTurn(app, provider, project) as turn:
                accepted(app, 'POST', f'/v1/sessions/{turn.session_id}/prompts', {
                    'operation_id': str(uuid.uuid4()), 'text': 'Use terminal_open, terminal_send, terminal_read and terminal_close to run the installed terminal fixture.'}, {202})
                turn.wait(timeout=90)
                wait_settled(app, turn.session_id)
                results = provider.transcript_results(turn.results())
                if provider.step(results) is not None:
                    raise ValueError('terminal fixture settled before its full actual lifecycle')
                witness = turn.workspace / 'qualification-terminal.json'
                if not witness.is_file() or witness.is_symlink() or witness.stat().st_size > 4096:
                    raise ValueError('terminal fixture omitted its bounded actual PTY observation')
                observation = json.loads(witness.read_bytes())
                identifier = document(results['terminal-fixture-open'])['id']
                saved_page = settled_page(saved_scratch_file(_saved(results[SAVED], identifier)), identifier,
                                          provider.settled_cursor(results))
                expected = {'input': INPUT, 'stdin_tty': True, 'stdout_tty': True, 'no_new_privs': 1,
                            'seccomp': 2, 'effective_capabilities': 0}
                passed = observation == expected and all(type(observation[key]) is type(value) for key, value in expected.items())
                facts = {'pty_observation': observation, 'saved_page': saved_page,
                         'tool_results': {key: _object(raw) for key, raw in results.items()},
                         'provider': provider.observations, 'turn': turn.observations, 'app': app.observations,
                         'fixture_sha256': hashlib.sha256(SCRIPT.encode()).hexdigest()}
            passed = passed and app.observations.get('capture_complete') is True and not app.observations.get('output_limit')
            return 'passed' if passed else 'failed', facts, app.streams()
