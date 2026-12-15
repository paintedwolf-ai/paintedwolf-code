"""The PTY fixture advances only from actual structured lifecycle results."""
import copy
import json
import unittest

from linux_release.installed_cases import terminal

ID = 'terminal_host_minted_123'
READY = 'Installed terminal fixture ready.'
DONE = 'Installed terminal fixture finished.'
ECHO = 'wolf-🐺'
OUTPUT = f'{READY}\r\n{ECHO}\r\n{DONE}\r\n'


def result(**fields):
    return json.dumps({'id': ID, 'confined': True, **fields})


def handoff(handle=ID):
    return {'record': {'view': 'terminal.output', 'params': {'id': handle}}}


def opened():
    return result(running=True, next_request=handoff())


def page(*, running=False, text=OUTPUT, start=0, **fields):
    size = len(text.encode())
    data = {'id': ID, 'confined': True, 'text': text, 'running': running, 'truncated': False,
            'page_continuation': False, 'bytes_returned': size, 'evicted_bytes': 0,
            'start_cursor': start, 'next_cursor': start + size, 'available_through_cursor': start + size}
    record = {'status': 'ok', 'view': 'terminal.output', 'data': data}
    if running:
        record['next_request'] = handoff()
    else:
        data['exit_code'] = 0
    data.update(fields)
    return json.dumps({'record': record})


def lifecycle():
    return {'terminal-fixture-open': opened(), 'terminal-fixture-send': result(running=False),
            'terminal-fixture-read-0': page(),
            'terminal-fixture-close': result(closed=True, exit_code=0)}


class InstalledTerminalTests(unittest.TestCase):
    def test_fixture_runs_the_complete_opaque_handle_lifecycle(self):
        provider = terminal.TerminalProvider('/fixed/python /fixed/fixture.py')
        rows = lifecycle()
        expected = [('terminal_open', {'command': provider.command, 'observe': 'ack'}),
                    ('terminal_send', {'id': ID, 'input': terminal.INPUT + '{Enter}', 'observe': 'ack'}),
                    ('recall', {'record': {'view': 'terminal.output', 'params': {
                        'id': ID, 'idle_ms': 100, 'timeout_ms': 2000, 'max_bytes': 4096}}}),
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
                     {'terminal-fixture-close': result(closed=True, exit_code=0)}]:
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

    def test_recall_requires_bound_envelope_and_lossless_utf8_cursor(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        rows = lifecycle()
        for invalid in [
                result(running=False, exit_code=0),
                json.dumps({'record': {'view': 'job.output', 'status': 'ok'}}),
                json.dumps({'record': {'view': 'terminal.output', 'status': 'unavailable'}}),
                page(id='other'), page(start=1), page(bytes_returned=True), page(bytes_returned=6),
                page(available_through_cursor=12), page(next_cursor=1), page(text=''),
                page(text='a' * 4097), page(page_continuation=True), page(evicted_bytes=1),
                page(running=True, exit_code=0), page(running=True), page(confined=False)]:
            with self.subTest(raw=invalid[:120]), self.assertRaises(ValueError):
                provider.step({**rows, 'terminal-fixture-read-0': invalid})
        for invalid in [result(running=True), result(running=True, next_request=handoff('other'))]:
            with self.assertRaises(ValueError):
                provider.step({**rows, 'terminal-fixture-open': invalid})
        rows['terminal-fixture-read-0'] = page(running=True)
        rows['terminal-fixture-read-1'] = page(start=len(OUTPUT.encode()), text='')
        self.assertIsNone(provider.step(rows))
        for start in (0, 6, 10):
            with self.assertRaises(ValueError):
                provider.step({**rows, 'terminal-fixture-read-1': page(start=start)})
        stale = json.loads(rows['terminal-fixture-read-0'])
        stale['record']['next_request'] = handoff('other')
        with self.assertRaises(ValueError):
            provider.step({**rows, 'terminal-fixture-read-0': json.dumps(stale)})

    def test_output_requires_ordered_fixture_records_across_utf8_pages(self):
        provider = terminal.TerminalProvider('/fixed/fixture')
        rows = lifecycle()
        for partial in [ECHO, READY, DONE, f'{DONE}\r\n{READY}', f'{READY}\r\n{ECHO}', 'completed successfully']:
            with self.subTest(output=partial), self.assertRaises(ValueError):
                provider.step({**rows, 'terminal-fixture-read-0': page(text=partial)})
        chunks = ['\x1b[32mInstalled terminal', f' fixture ready.\x1b[0m\r\n{ECHO}\r\nInstalled ',
                  'terminal fixture finished.\r\n']
        cursor = 0
        for index, chunk in enumerate(chunks):
            rows[f'terminal-fixture-read-{index}'] = page(text=chunk, start=cursor, running=index < 2)
            cursor += len(chunk.encode())
        self.assertIsNone(provider.step(rows))
        rows['terminal-fixture-read-2'] = page(text=chunks[-1], start=len(''.join(chunks[:2])))
        with self.assertRaises(ValueError):
            provider.step(rows)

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

    def test_transcript_requires_unique_real_receipts_with_exact_phase_tool(self):
        row = {'tool_call_id': 'terminal-fixture-open', 'tool': 'terminal_open', 'outcome': 'completed',
               'invocation': {'tool': 'terminal_open', 'invoked': True, 'status': 'completed'},
               'content': result(running=True)}
        self.assertEqual(terminal.transcript_results([row]), {'terminal-fixture-open': row['content']})
        for rows in [[row, row], [dict(row, tool='terminal_close')], [dict(row, invocation={})],
                     [dict(row, outcome='rejected')], [dict(row, tool_call_id='foreign')]]:
            with self.assertRaises(ValueError):
                terminal.transcript_results(rows)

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
            (
                'call_norm_read',
                'recall',
                framed(page(), 3),
            ),
            ('call_norm_close', 'terminal_close', framed(result(closed=True, exit_code=0), 4)),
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
                       [*observed[:2], dict(observed[2], content=page(id='wrong')), observed[3]]]:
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
            ('terminal-fixture-read-0', 'recall', page(running=True, text='🐺\n')),
            ('call_norm_read_1', 'recall', framed(page(start=5), 4)),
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
