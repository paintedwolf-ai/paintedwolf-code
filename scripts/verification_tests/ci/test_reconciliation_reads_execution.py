"""Read failures are visible and never substitute for a source state transition."""
from copy import deepcopy
from itertools import product
import subprocess
import unittest
from unittest.mock import patch

from ci_policy.queue_batching import coordinator as controller, github

HEAD = 'a' * 40


class ReconciliationReads(unittest.TestCase):
    def test_every_batch_state_distinguishes_closed_sources_from_unreadable_ones(self):
        for state, read in product(('active', 'draft', 'closed', 'merged', 'settled'),
                                   ('open', 'closed', 'malformed', 'unavailable', 'unknown')):
            with self.subTest(state=state, read=read):
                self.exercise(state, read)

    def exercise(self, state, read):
        pull = {'number': 8, 'head': {'sha': HEAD, 'ref': 'batch/8'}, 'state': 'closed' if state in ('closed', 'merged') else 'open',
                'draft': state == 'draft', 'merged_at': '2026-12-19T01:00:00Z' if state == 'merged' else None}
        record = {'sources': [{'number': n, 'headRefOid': HEAD} for n in (1, 2)], 'settled': state == 'settled',
                  'batch_head': HEAD, 'ci.yml_dispatched': True, 'dco.yml_dispatched': True}
        original = deepcopy(record)
        reads, writes = [], []

        def api(path, method='GET', body=None):
            if method != 'GET':
                writes.append((path, body))
                return {}
            reads.append(path)
            number = int(path.split('/')[-1])
            if number == 2:
                if read == 'unknown':
                    return {'number': number, 'state': 'unknown'}
                if read == 'malformed':
                    raise ValueError('malformed')
                if read == 'unavailable':
                    raise subprocess.CalledProcessError(1, ['gh'])
            return {'number': number, 'head': {'sha': HEAD}, 'labels': [], 'draft': False,
                    'state': 'closed' if number == 2 and read == 'closed' else 'open'}

        def source(repository, number):
            return {'state': 'OPEN', 'headRefOid': HEAD, 'isDraft': False}

        with patch.object(controller, 'api', api), patch.object(controller, 'source', source), \
                patch.object(controller, 'update_dependents') as update, patch.object(github, 'withdraw') as withdraw, \
                patch.object(github, 'restore') as restore, patch.object(github, 'ejected', return_value=False), \
                patch.object(github, 'checks', return_value='pending'):
            if state in ('merged', 'active', 'closed') and read in ('malformed', 'unavailable', 'unknown'):
                for _ in range(2):
                    with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                        controller.reconcile('o/r', pull, record)
                    self.assertEqual(record, original)
                    self.assertFalse(writes)
                    update.assert_not_called()
                    withdraw.assert_not_called()
                    restore.assert_not_called()
                self.assertEqual(reads.count('repos/o/r/pulls/2'), 2)
                read = 'open'
            controller.reconcile('o/r', pull, record)
            if state in ('draft', 'settled'):
                self.assertFalse(reads or writes)
            elif state == 'closed':
                self.assertEqual(restore.call_count, 2)
            elif state == 'merged':
                self.assertEqual(update.call_count, 1 if read == 'closed' else 2)
                for call in update.call_args_list:
                    self.assertEqual(call.args[1]['pull_request']['merged_at'], pull['merged_at'])
            elif read == 'closed':
                withdraw.assert_called_once()
                self.assertEqual(restore.call_count, 2)
            else:
                self.assertFalse(writes)
                withdraw.assert_not_called()

    def test_graphql_read_errors_do_not_look_like_closed_sources(self):
        record = {'sources': [{'number': 1, 'headRefOid': HEAD}], 'batch_head': HEAD}
        pull = {'state': 'open', 'draft': False, 'merged_at': None}
        with patch.object(controller, 'api', return_value={'state': 'open', 'number': 1}), \
                patch.object(controller, 'source', side_effect=ValueError('invalid response')), \
                patch.object(controller, 'dissolve') as dissolve:
            with self.assertRaises(ValueError):
                controller.reconcile('o/r', pull, record)
            dissolve.assert_not_called()

    def test_incomplete_updates_keep_the_source_open_for_reconciliation(self):
        record = {'sources': [{'number': 1, 'headRefOid': HEAD}], 'batch_head': HEAD}
        source = {'state': 'open', 'number': 1, 'draft': False, 'head': {'sha': HEAD}}
        with patch.object(controller, 'api', return_value=source) as api, \
                patch.object(controller, 'update_dependents', return_value={'state': 'incomplete'}):
            with self.assertRaises(ValueError):
                controller.reconcile('o/r', {'merged_at': '2026-12-19T01:00:00Z'}, record)
            api.assert_called_once_with('repos/o/r/pulls/1')

    def test_a_source_change_during_dependent_updates_prevents_closure(self):
        source = {'state': 'open', 'number': 1, 'draft': False, 'head': {'sha': HEAD}}
        for change in ({'head': {'sha': 'b' * 40}}, {'draft': True}, {'state': 'closed'}):
            record = {'sources': [{'number': 1, 'headRefOid': HEAD}], 'batch_head': HEAD}
            with patch.object(controller, 'api', side_effect=[source, {**source, **change}, {}]) as api, \
                    patch.object(controller, 'update_dependents', return_value={'state': 'reconciled'}):
                controller.reconcile('o/r', {'number': 3, 'merged_at': '2026-12-19T01:00:00Z'}, record)
                self.assertEqual([call.args[0] for call in api.call_args_list if len(call.args) > 1],
                                 ['repos/o/r/pulls/3'])
