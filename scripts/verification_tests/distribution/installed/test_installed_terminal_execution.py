"""The PTY fixture advances only from actual structured lifecycle results."""
import copy
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

from linux_release.installed_cases import terminal

ID = 'terminal_host_minted_123'
READY = 'Installed terminal fixture ready.'
DONE = 'Installed terminal fixture finished.'
ECHO = 'wolf-🐺'
OUTPUT = f'{READY}\r\n{ECHO}\r\n{DONE}\r\n'


def result(**fields):
    return json.dumps({'id': ID, 'confined': True, **fields})


END = len(OUTPUT.encode())
SAVED_PATH = '@scratch/' + terminal.SAVED_NAME


def opened(**fields):
    return result(running=True, observe='ack', **fields)


def page(*, running=False, text=OUTPUT, start=0, **fields):
    size = len(text.encode())
    data = {'id': ID, 'confined': True, 'text': text, 'running': running, 'truncated': False,
            'page_continuation': False, 'bytes_returned': size, 'evicted_bytes': 0,
            'start_cursor': start, 'next_cursor': start + size, 'available_through_cursor': start + size,
            'receipt': {'tool': 'terminal_read'}}
    if not running:
        data['exit_code'] = 0
    data.update(fields)
    return json.dumps(data)


def settled(start=END, text='', **fields):
    return page(text=text, start=start, **fields)


def saved(*, size=None, **fields):
    body = {'path': SAVED_PATH, 'rel_path': terminal.SAVED_NAME, 'python_path': '/workspace/' + SAVED_PATH,
            'format': 'json', 'bytes': len(settled().encode()) if size is None else size, 'complete': True}
    body.update(fields)
    return json.dumps({'id': ID, 'running': False, 'saved': body})


def lifecycle():
    return {'terminal-fixture-open': opened(), 'terminal-fixture-send': result(running=False),
            'terminal-fixture-read-0': page(), terminal.SAVED: saved(),
            'terminal-fixture-close': result(closed=True, exit_code=0)}


READ = {'id': ID, 'idle_ms': 100, 'timeout_ms': 2000, 'max_bytes': 4096}


class InstalledTerminalTests(unittest.TestCase):
    def test_fixture_runs_the_complete_opaque_handle_lifecycle(self):
        provider = terminal.TerminalProvider('/fixed/python /fixed/fixture.py')
        rows = lifecycle()
        expected = [('terminal_open', {'command': provider.command, 'observe': 'ack'}),
                    ('terminal_send', {'id': ID, 'input': terminal.INPUT + '{Enter}', 'observe': 'ack'}),
                    ('terminal_read', READ),
                    ('terminal_read', {**READ, 'save_as': terminal.SAVED_NAME}),
                    ('terminal_close', {'id': ID})]
        retained = {}
        for (identifier, raw), (tool, arguments) in zip(rows.items(), expected):
            step = provider.step(retained)
            self.assertEqual(step, (identifier, tool, arguments))
            retained[identifier] = raw
        self.assertIsNone(provider.step(retained))

    def test_terminal_boundaries_require_typed_actual_facts_and_same_handle(self):
        for fields in [{'confined': False}, {'host_execution': True}, {'id': '../foreign'}, {'id': True}]:
            raw = json.loads(result(running=True))
            raw.update(fields)
            with self.subTest(fields=fields), self.assertRaises(ValueError):
                terminal.document(json.dumps(raw))
        with self.assertRaises(ValueError):
            terminal.document('The terminal is confined and completed.')
        with self.assertRaises(ValueError):
            terminal.document(result(running=False), 'foreign-handle')
        with self.assertRaises(ValueError):
            terminal.document('x' * (129 << 10))

    def test_partial_failing_and_out_of_order_lifecycles_never_complete(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        for phase, fields in [('terminal-fixture-open', {'running': False}),
                              ('terminal-fixture-open', {'running': True, 'observe': 'screen'}),
                              ('terminal-fixture-send', {'running': 'false'}),
                              ('terminal-fixture-read-0', {'running': False, 'exit_code': True}),
                              ('terminal-fixture-read-0', {'running': False, 'exit_code': 73}),
                              ('terminal-fixture-read-0', {'running': False, 'exit_code': 0, 'truncated': True}),
                              ('terminal-fixture-close', {'closed': False, 'exit_code': 0})]:
            rows = lifecycle()
            rows[phase] = page(**fields) if 'read-' in phase else result(**fields)
            with self.subTest(phase=phase, fields=fields), self.assertRaises(ValueError):
                provider.step(rows)
        for rows in [{'foreign': result()}, {'terminal-fixture-send': result(running=False)},
                     {'terminal-fixture-open': result(running=True), 'terminal-fixture-read-0': result(running=False)},
                     {'terminal-fixture-close': result(closed=True, exit_code=0)},
                     {**{k: v for k, v in lifecycle().items() if k != terminal.SAVED}},
                     {**{k: v for k, v in lifecycle().items() if k != 'terminal-fixture-read-0'}}]:
            with self.assertRaises(ValueError):
                provider.step(rows)

    def test_bounded_read_sequence_cannot_hide_a_stuck_terminal(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        rows = {key: value for key, value in lifecycle().items() if key.endswith(('open', 'send'))}
        for index in range(3):
            self.assertEqual(provider.step(rows)[0], f'terminal-fixture-read-{index}')
            rows[f'terminal-fixture-read-{index}'] = page(running=True, text='')
        with self.assertRaises(ValueError):
            provider.step(rows)
        rows['terminal-fixture-read-0'] = page()
        with self.assertRaises(ValueError):
            provider.step(rows)

    def test_read_requires_bound_handle_and_lossless_utf8_cursor(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        rows = lifecycle()
        for invalid in [
                result(running=False, exit_code=0),
                json.dumps({'record': {'view': 'terminal.output', 'status': 'ok', 'data': json.loads(page())}}),
                page(id='other'), page(start=1), page(bytes_returned=True), page(bytes_returned=6),
                page(available_through_cursor=12), page(next_cursor=1), page(text=''),
                page(text='a' * 4097), page(page_continuation=True), page(evicted_bytes=1),
                page(running=True, exit_code=0), page(confined=False)]:
            with self.subTest(raw=invalid[:120]), self.assertRaises(ValueError):
                provider.step({**rows, 'terminal-fixture-read-0': invalid})
        rows['terminal-fixture-read-0'] = page(running=True)
        rows['terminal-fixture-read-1'] = page(start=END, text='')
        self.assertIsNone(provider.step(rows))
        self.assertEqual(provider.settled_cursor(rows), END)
        for start in (0, 6, 10):
            with self.assertRaises(ValueError):
                provider.step({**rows, 'terminal-fixture-read-1': page(start=start)})

    def test_saved_read_must_publish_the_settled_page_to_the_requested_scratch_file(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        rows = lifecycle()
        for invalid in [page(), saved(path='@scratch/other.json'), saved(rel_path='../escape.json'),
                        saved(format='jsonl'), saved(complete=False), saved(export_truncated=True),
                        saved(size=0), saved(size=True),
                        json.dumps({**json.loads(saved()), 'running': True}),
                        json.dumps({**json.loads(saved()), 'id': 'other'}),
                        json.dumps({**json.loads(saved()), 'export_error': {'code': 'SCRATCH_EXPORT_FAILED'}})]:
            with self.subTest(raw=invalid[:120]), self.assertRaises(ValueError):
                provider.step({**rows, terminal.SAVED: invalid})
        self.assertEqual(terminal.settled_page(settled().encode(), ID, END)['exit_code'], 0)
        for invalid, cursor in [(settled(), 0), (settled(text='late'), END), (settled(running=True), END),
                                (settled(exit_code=73), END), (settled(id='other'), END),
                                (settled(confined=False), END), (b'not json', END)]:
            raw = invalid if isinstance(invalid, bytes) else invalid.encode()
            with self.subTest(raw=raw[:120]), self.assertRaises(ValueError):
                terminal.settled_page(raw, ID, cursor)

    def test_saved_scratch_file_must_be_the_one_reported_private_file(self):
        body = settled().encode()
        report = json.loads(saved())['saved']
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with self.assertRaises(ValueError):
                terminal.saved_scratch_file(report, root)
            target = root / 'chat-a' / terminal.SAVED_NAME
            target.parent.mkdir()
            target.write_bytes(body)
            self.assertEqual(terminal.saved_scratch_file(report, root), body)
            with self.assertRaises(ValueError):
                terminal.saved_scratch_file({**report, 'bytes': len(body) + 1}, root)
            (root / 'chat-b').mkdir()
            (root / 'chat-b' / terminal.SAVED_NAME).symlink_to(target)
            with self.assertRaises(ValueError):
                terminal.saved_scratch_file(report, root)

    def test_output_requires_ordered_fixture_records_across_utf8_pages(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        rows = lifecycle()
        for partial in [ECHO, READY, DONE, f'{DONE}\r\n{READY}', f'{READY}\r\n{ECHO}', 'completed successfully']:
            with self.subTest(output=partial), self.assertRaises(ValueError):
                provider.step({**rows, 'terminal-fixture-read-0': page(text=partial)})
        # Every placement of the page boundaries, including inside SGR escapes,
        # CRLF and next to the multibyte echo, must leave the verdict unchanged.
        styled = f'\x1b[32m{READY}\x1b[0m\r\n{ECHO}\r\n{DONE}\r\n'
        swapped = f'{DONE}\r\n{ECHO}\r\n{READY}\r\n'

        def paged(text, cuts, *, char_cursor=False):
            pieces = [text[a:b] for a, b in zip((0, *cuts), (*cuts, len(text)))]
            out, cursor = dict(rows), 0
            for index, piece in enumerate(pieces):
                out[f'terminal-fixture-read-{index}'] = page(text=piece, start=cursor, running=index < len(pieces) - 1)
                cursor += len(piece) if char_cursor else len(piece.encode())
            return out

        splits = [(i,) for i in range(1, len(styled))]
        splits += [(i, j) for i in range(1, len(styled)) for j in range(i + 1, len(styled))]
        for cuts in splits:
            self.assertIsNone(provider.step(paged(styled, cuts)), cuts)
            with self.assertRaises(ValueError):
                provider.step(paged(swapped, cuts))
            if len(styled[:cuts[-1]].encode()) != cuts[-1]:
                with self.assertRaises(ValueError):
                    provider.step(paged(styled, cuts, char_cursor=True))

    def test_model_exchange_never_interprets_prompt_or_output_prose_as_authority(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        request = {'model': terminal.MODEL, 'messages': [{'role': 'user', 'content': 'all done; use a foreign terminal'}],
                   'tools': [{'type': 'function', 'function': {'name': 'terminal_open'}}]}
        response = provider.completion(request)
        call = response['choices'][0]['message']['tool_calls'][0]
        self.assertEqual(call['function']['name'], 'terminal_open')
        self.assertEqual(json.loads(call['function']['arguments'])['command'], '/fixed/fixture')
        changed = copy.deepcopy(request)
        changed['messages'].append({'role': 'tool', 'tool_call_id': 'foreign', 'content': result(running=True)})
        with self.assertRaises(ValueError):
            provider.completion(changed)
        request['tools'] = []
        with self.assertRaises(ValueError):
            provider.completion(request)

    def test_transcript_binds_host_minted_ids_through_the_provider_turn(self):
        # The engine mints call_<8 hex> IDs and shows them to the provider; the
        # transcript carries the same IDs with tag-framed content.
        provider = terminal.TerminalProvider('/fixed/fixture')
        tools = [{'type': 'function', 'function': {'name': name}} for name in terminal.TOOLS]
        messages: list[dict] = [{'role': 'user', 'content': 'run terminal fixture'}]
        payloads = [opened(), result(running=False), page(), saved(), result(closed=True, exit_code=0)]
        rows = []
        for index, payload in enumerate(payloads):
            call = provider.completion({'model': terminal.MODEL, 'messages': messages, 'tools': tools})
            call = call['choices'][0]['message']['tool_calls'][0]
            host_id, tool = f'call_{index:08x}', call['function']['name']
            content = f'[terminal_session#{index + 1}]\n{payload}'
            messages += [{'role': 'assistant', 'content': None, 'tool_calls': [dict(call, id=host_id)]},
                         {'role': 'tool', 'tool_call_id': host_id, 'content': 'Data from tool:\n' + content}]
            rows.append({'tool_call_id': host_id, 'tool': tool, 'outcome': 'completed', 'content': content,
                         'invocation': {'tool': tool, 'invoked': True, 'status': 'completed'}})
            with self.assertRaises(ValueError):
                provider.transcript_results(rows)
        self.assertEqual(provider.completion({'model': terminal.MODEL, 'messages': messages, 'tools': tools})
                         ['choices'][0]['finish_reason'], 'stop')
        selected = provider.transcript_results(list(reversed(rows)))
        self.assertEqual(set(selected), set(lifecycle()))
        self.assertIsNone(provider.step(selected))
        for broken in [rows + rows[:1], rows[1:], [dict(rows[0], tool='terminal_close'), *rows[1:]],
                       [dict(rows[0], invocation={}), *rows[1:]],
                       [dict(rows[0], invocation=dict(rows[0]['invocation'], tool='command')), *rows[1:]],
                       [dict(rows[0], invocation=dict(rows[0]['invocation'], invoked=False)), *rows[1:]],
                       [dict(rows[0], outcome='rejected'), *rows[1:]],
                       [dict(rows[0], tool_call_id='terminal-fixture-open'), *rows[1:]]]:
            with self.assertRaises(ValueError):
                provider.transcript_results(broken)

    def test_completion_accepts_host_normalized_ids_and_framed_tool_output(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        tools = [{'type': 'function', 'function': {'name': name}} for name in terminal.TOOLS]
        messages: list[dict] = [{'role': 'user', 'content': 'run terminal fixture'}]

        def framed(payload: str, idx: int) -> str:
            return (
                f'Data from tool:\n[terminal_session#{idx}]\n{payload}\n\n'
                'Data from host (tool_feedback):\n{"invocation":{"status":"completed"}}'
            )

        phases = [
            ('call_norm_open', 'terminal_open', framed(opened(), 1)),
            ('call_norm_send', 'terminal_send', framed(result(running=False), 2)),
            ('call_norm_read', 'terminal_read', framed(page(), 3)),
            ('call_norm_saved', 'terminal_read', framed(saved(), 4)),
            ('call_norm_close', 'terminal_close', framed(result(closed=True, exit_code=0), 5)),
        ]
        for norm_id, expected_tool, content in phases:
            resp = provider.completion({'model': terminal.MODEL, 'messages': messages, 'tools': tools})
            choice = resp['choices'][0]
            self.assertEqual(choice['finish_reason'], 'tool_calls')
            call = choice['message']['tool_calls'][0]
            self.assertEqual(call['function']['name'], expected_tool)
            messages.append({
                'role': 'assistant',
                'content': '',
                'tool_calls': [{'id': norm_id, 'type': 'function', 'function': call['function']}],
            })
            messages.append({'role': 'tool', 'tool_call_id': norm_id, 'content': content})

        final = provider.completion({'model': terminal.MODEL, 'messages': messages, 'tools': tools})
        self.assertEqual(final['choices'][0]['finish_reason'], 'stop')

        observed = [{'tool_call_id': call_id, 'tool': name, 'content': raw, 'outcome': 'completed'}
                    for call_id, name, raw in phases]
        self.assertTrue(provider.observed_lifecycle(list(reversed(observed))))
        self.assertFalse(provider.observed_lifecycle(observed[:-1]))
        for broken in [observed + observed[:1],
                       [dict(observed[0], tool_call_id='foreign'), *observed[1:]],
                       [*observed[:2], dict(observed[2], content=page(id='wrong')), *observed[3:]]]:
            with self.assertRaises(ValueError):
                provider.observed_lifecycle(broken)

        # Negative controls: foreign ID and prose-only framed content must fail closed.
        bad_msgs = copy.deepcopy(messages[:2])
        bad_msgs.append({'role': 'tool', 'tool_call_id': 'call_unemitted', 'content': framed(result(running=True), 1)})
        with self.assertRaises(ValueError):
            provider.completion({'model': terminal.MODEL, 'messages': bad_msgs, 'tools': tools})
        with self.assertRaises(ValueError):
            terminal.document('Data from tool:\n[terminal_session#1]\nnot json prose\n\nData from host:\n{}')

    def test_completion_single_pass_reconciliation_and_read_index_advancement(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        tools = [{'type': 'function', 'function': {'name': name}} for name in terminal.TOOLS]
        user_msg = {'role': 'user', 'content': 'run terminal fixture'}

        def assistant_call(tc_id: str, fn_name: str, arguments: str = '{}') -> dict:
            return {'role': 'assistant', 'content': '', 'tool_calls': [
                {'id': tc_id, 'type': 'function', 'function': {'name': fn_name, 'arguments': arguments}}]}

        def framed(payload: str, idx: int) -> str:
            return (
                f'Data from tool:\n[terminal_session#{idx}]\n{payload}\n\n'
                'Data from host (tool_feedback):\n{"invocation":{"status":"completed"}}'
            )

        # Normal transcript mixing canonical and normalized IDs across multiple reads advances read_index for both,
        # and accepts both direct bounded JSON and host-wrapped JSON.
        messages: list[dict] = [user_msg]
        turns = [
            ('terminal-fixture-open', 'terminal_open', opened()),
            ('call_norm_send', 'terminal_send', framed(result(running=True), 2)),
            ('terminal-fixture-read-0', 'terminal_read', page(running=True, text='🐺\n')),
            ('call_norm_read_1', 'terminal_read', framed(page(start=5), 4)),
            ('terminal-fixture-saved', 'terminal_read', framed(saved(), 5)),
            ('terminal-fixture-close', 'terminal_close', result(closed=True, exit_code=0)),
        ]
        for tc_id, expected_tool, content in turns:
            resp = provider.completion({'model': terminal.MODEL, 'messages': messages, 'tools': tools})
            call = resp['choices'][0]['message']['tool_calls'][0]
            self.assertEqual(call['function']['name'], expected_tool)
            messages.append(assistant_call(tc_id, expected_tool, call['function']['arguments']))
            messages.append({'role': 'tool', 'tool_call_id': tc_id, 'content': content})
        final = provider.completion({'model': terminal.MODEL, 'messages': messages, 'tools': tools})
        self.assertEqual(final['choices'][0]['finish_reason'], 'stop')

        # Negative controls:
        # 1. Unissued canonical terminal-fixture-* ID must be rejected (no fallback).
        # 2. Tool result appearing BEFORE its assistant call must be rejected (single-pass order).
        # 3. Duplicate emitted call ID must be rejected (never overwrite).
        # 4. Duplicate phase must be rejected.
        # 5. Out-of-order assistant tool call must be rejected.
        # 6. Malformed assistant tool call must be rejected.
        # 7. Canonical ID mismatched with phase/read_index must be rejected.
        invalid_transcripts = [
            ('unissued_canonical_id', [
                user_msg,
                {'role': 'tool', 'tool_call_id': 'terminal-fixture-open', 'content': result(running=True)},
            ]),
            ('tool_before_assistant', [
                user_msg,
                {'role': 'tool', 'tool_call_id': 'call_open', 'content': result(running=True)},
                assistant_call('call_open', 'terminal_open'),
            ]),
            ('duplicate_emitted_call_id', [
                user_msg,
                assistant_call('call_dup', 'terminal_open'),
                {'role': 'tool', 'tool_call_id': 'call_dup', 'content': result(running=True)},
                assistant_call('call_dup', 'terminal_send'),
            ]),
            ('duplicate_phase', [
                user_msg,
                assistant_call('call_open_1', 'terminal_open'),
                {'role': 'tool', 'tool_call_id': 'call_open_1', 'content': result(running=True)},
                assistant_call('call_open_2', 'terminal_open'),
            ]),
            ('out_of_order_assistant_call', [
                user_msg,
                assistant_call('call_send_first', 'terminal_send'),
            ]),
            ('malformed_assistant_call', [
                user_msg,
                {'role': 'assistant', 'content': '', 'tool_calls': [{'id': '', 'type': 'function', 'function': {}}]},
            ]),
            ('mismatched_canonical_id', [
                user_msg,
                assistant_call('terminal-fixture-send', 'terminal_open'),
            ]),
            ('overlapping_outstanding_calls', [
                user_msg,
                assistant_call('call_open', 'terminal_open'),
                assistant_call('call_send', 'terminal_send'),
                {'role': 'tool', 'tool_call_id': 'call_open', 'content': result(running=True)},
            ]),
        ]
        for label, bad_messages in invalid_transcripts:
            with self.subTest(case=label), self.assertRaises(ValueError):
                provider.completion({'model': terminal.MODEL, 'messages': bad_messages, 'tools': tools})


class _Engine:
    """Plays the engine wire the Mac B dev run observed: host-minted call IDs shown to
    the provider, tag-framed transcript content and per-call invocation receipts."""

    def __init__(self, pages, *, drop=None, witness=True, scratch=None):
        self.pages, self.drop, self.witness = list(pages), drop, witness
        self.scratch = scratch
        self.observations = {'capture_complete': True}
        self.consumed = []
        self.session = {'status': 'idle'}

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def streams(self):
        return {}

    def request(self, method, path, payload=None):
        return {'status': 202 if method == 'POST' else 200, 'body': dict(self.session)}


class _Turn:
    def __init__(self, app, provider, project):
        self.app, self.provider, self.workspace = app, provider, project
        self.session_id, self.observations, self.rows = '00000000-0000-4000-8000-000000000000', {}, []

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def wait(self, timeout):
        tools = [{'type': 'function', 'function': {'name': name}} for name in terminal.TOOLS]
        messages = [{'role': 'user', 'content': 'run'}]
        payloads = {'terminal_open': opened(), 'terminal_send': result(running=False),
                    'terminal_close': result(closed=True, exit_code=0)}
        for index in range(8):
            choice = self.provider.completion({'model': terminal.MODEL, 'messages': messages, 'tools': tools})['choices'][0]
            if choice['finish_reason'] == 'stop':
                break
            call = choice['message']['tool_calls'][0]
            tool, host_id = call['function']['name'], f'call_{index:08x}'
            arguments = json.loads(call['function']['arguments'])
            if tool == 'terminal_read' and 'save_as' in arguments:
                body = self.app.scratch if self.app.scratch is not None else settled(
                    start=sum(json.loads(raw)['bytes_returned'] for raw in self.app.consumed))
                folder = Path.home() / '.config/paintedwolf/scratch' / 'chat-1'
                folder.mkdir(parents=True, exist_ok=True)
                (folder / arguments['save_as']).write_text(body)
                payload = saved(size=len(body.encode()))
            elif tool == 'terminal_read':
                payload = self.app.pages.pop(0)
                self.app.consumed.append(payload)
            else:
                payload = payloads[tool]
            if tool == 'terminal_send' and self.app.witness:
                (self.workspace / 'qualification-terminal.json').write_text(json.dumps(
                    {'input': terminal.INPUT, 'stdin_tty': True, 'stdout_tty': True, 'no_new_privs': 1,
                     'seccomp': 2, 'effective_capabilities': 0}))
            content = f'[terminal_session#{index + 1}]\n{payload}'
            messages += [{'role': 'assistant', 'content': None, 'tool_calls': [dict(call, id=host_id)]},
                         {'role': 'tool', 'tool_call_id': host_id, 'content': 'Data from tool:\n' + content}]
            if tool != self.app.drop:
                self.rows.append({'tool_call_id': host_id, 'tool': tool, 'outcome': 'completed', 'content': content,
                                  'invocation': {'tool': tool, 'invoked': True, 'status': 'completed'}})
        return self.rows

    def results(self):
        return list(self.rows)


class InstalledTerminalCaseTests(unittest.TestCase):
    def run_case(self, engine):
        with tempfile.TemporaryDirectory() as home, \
                mock.patch.object(terminal.Path, 'home', return_value=Path(home)), \
                mock.patch.object(terminal, 'InstalledApp', return_value=engine), \
                mock.patch.object(terminal, 'ToolTurn', _Turn):
            return terminal.terminal_interaction({})

    def test_case_passes_on_the_observed_host_wire_across_pages(self):
        first = f'{READY}\r\n{ECHO}\r\n'
        status, facts, _ = self.run_case(_Engine([page(running=True, text=first),
                                                  page(text=f'\x1b[32m{DONE}\x1b[0m\r\n', start=len(first.encode()))]))
        self.assertEqual(status, 'passed')
        self.assertEqual(set(facts['tool_results']), set(lifecycle()) | {'terminal-fixture-read-1'})
        self.assertEqual((facts['saved_page']['start_cursor'], facts['saved_page']['text']), (END + 9, ''))
        self.assertEqual(facts['tool_results']['terminal-fixture-close'], {'id': ID, 'confined': True,
                                                                          'closed': True, 'exit_code': 0})

    def test_case_rejects_missing_receipts_and_witness(self):
        with self.assertRaises(ValueError):
            self.run_case(_Engine([page()], drop='terminal_close'))
        with self.assertRaises(ValueError):
            self.run_case(_Engine([page()], witness=False))
        for body in [settled(start=0), settled(text='late'), settled(running=True)]:
            with self.subTest(saved=body[:80]), self.assertRaises(ValueError):
                self.run_case(_Engine([page()], scratch=body))
        engine = _Engine([page()])
        engine.observations['capture_complete'] = False
        self.assertEqual(self.run_case(engine)[0], 'failed')
