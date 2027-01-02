"""Controls for following a command that runs on after its call."""
import json
import pathlib
import sqlite3
import tempfile
import unittest
from unittest.mock import patch

import plan_rows
from capture_storage import ledger_path
from portable_command import harness, reporting
from portable_command.contracts import load_suite
from portable_command.test_portable_command_harness import FakeApp, FakeSSE

CASES = {c['id']: c for c in load_suite()['cases']}
ENDED = {'ended_at': '2026-01-01T00:00:00Z', 'exit_code': 0}


class RunningApp(FakeApp):
    """A product whose command runs on and whose records show `rows` about it."""
    def __init__(self, directory, rows, *, handle='command-1', refuse=''):
        super().__init__(directory, mode='publish')
        self.rows, self.handle, self.refuse = rows, handle, refuse

    def _handle_tool_calls(self, calls):
        db = sqlite3.connect(ledger_path(self.directory))
        for idx, call in enumerate(calls, start=1):
            cid, text, state = call['id'], call['args']['command'], 'completed'
            reply = {'outcome': 'completed', 'content': '{}'}
            kind = 'wait' if 'timeout' in text else 'output' if 'process_details' in text else ''
            if kind == self.refuse != '':
                reply = {'outcome': 'rejected', 'codes': ['COMMAND_REFUSED'], 'content': '{}'}
            elif kind == 'output':
                if any(row.get('ended_at') for row in self.rows):
                    db.execute("UPDATE invocation_programs SET state='completed', status_code=0 WHERE id='prog-1'")
                reply['content'] = '[command#2]\n' + json.dumps({'stdout': ''.join(json.dumps([row]) + '\n' for row in self.rows)})
            elif not kind and not plan_rows.changes_plan(call['args']):
                state = 'running'
                db.execute("INSERT INTO invocation_programs VALUES ('prog-1',?,'running',NULL,'')", (f'rcpt-{cid}',))
                reply['content'] = '[command#1]\n' + json.dumps({'program_id': 'prog-1', 'state': 'running', 'handle': self.handle})
            db.execute("INSERT INTO invocation_receipts VALUES (?,?,?,'command','processes',?,1)", (f'rcpt-{cid}', self.session_id, cid, state))
            db.execute("INSERT INTO messages VALUES (?,?,?,'tool',?,?)", (f'msg-{cid}', self.session_id, self.turn * 10 + idx, cid, json.dumps(reply)))
        db.commit()
        db.close()


class PortableCommandHandleAwaitTests(unittest.TestCase):
    def run_case(self, rows, **options):
        with tempfile.TemporaryDirectory() as tmp, patch.object(harness, 'checkpoint_closed_store', return_value={}):
            return harness.run_case(CASES['literal-null-sink'], pathlib.Path(tmp) / 'case',
                                    app_factory=lambda d: RunningApp(d, rows, **options), sse_factory=FakeSSE)

    def test_the_recorded_output_of_an_ended_command_becomes_the_observation(self):
        for rows, stdout in (([ENDED, {'text': '10000\n'}, {'text': 'ok\n'}], '10000\nok\n'), ([ENDED], '')):
            with self.subTest(stdout=stdout):
                result = self.run_case(rows)
                program = result['observation']['program']
                self.assertEqual((program['stdout'], program['status'], program['complete']), (stdout, 0, True))
                self.assertTrue(result['audit']['turn_batches'][0]['handle_await']['terminal'])
                self.assertEqual((result['audit']['observation_gaps'], result['audit']['unexpected_receipt_ids'],
                                  result['observation']['forbidden_replay']), ([], [], False))

    def test_a_command_whose_end_or_output_is_unknown_is_not_measured(self):
        for gap, rows, options in (
            ('command_wait_timeout', [{'ended_at': None, 'exit_code': None}], {}),
            ('command_output_missing', [], {}),
            ('command_output_rejected', [ENDED], {'refuse': 'output'}),
            ('command_wait_rejected', [ENDED], {'refuse': 'wait'}),
            ('running_command_without_handle', [ENDED], {'handle': ''}),
        ):
            with self.subTest(gap=gap):
                audit = self.run_case(rows, **options)['audit']
                self.assertIn(gap, audit['observation_gaps'])
                self.assertFalse(audit['turn_batches'][0]['handle_await']['terminal'])
                disposition = reporting.classify_case_disposition({'attempt': 'measured', 'qualification': 'native-runtime',
                                                                   'passed': True, 'observation_gaps': audit['observation_gaps']})
                self.assertEqual((disposition['disposition'], disposition['discrepancy_category']), ('unqualified', 'missing_observation'))


if __name__ == '__main__':
    unittest.main()
