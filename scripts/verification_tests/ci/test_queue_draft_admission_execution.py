"""Queue admission: a draft decision withdraws actual admission, and a removed PR learns which
lanes failed."""
from copy import deepcopy
import os
import unittest
from unittest.mock import patch

from ci_policy import batch_prs as batch
from ci_policy import maintenance, queue_removal
from ci_policy.queue_batching import coordinator, github
from ci_policy.queue_batching.selection import PREFIX


SHA = 'a' * 40
OTHER = 'b' * 40
RUN = {'id': 7, 'head_branch': 'gh-readonly-queue/main/pr-12-abc', 'html_url': 'https://example.test/run', 'created_at': '2026-10-01T12:01:00Z'}


def pull(**changes):
    return {'number': 3, 'id': 'PR_3', 'headRefOid': SHA, 'isDraft': True,
            'state': 'OPEN', 'headRefName': 'fix/fixture', 'labels': [],
            'mergeQueueEntry': {'id': 'QUEUE_3'}, 'autoMergeRequest': None, **changes}


def entry(row, state='AWAITING_CHECKS'):
    return {'state': state, 'position': 1, 'pullRequest': row}


class QueuedDraftTests(unittest.TestCase):
    def test_ordinary_and_automatic_batch_drafts_withdraw_any_queue_state(self):
        for state in ('QUEUED', 'AWAITING_CHECKS'):
            for branch in ('fix/fixture', PREFIX + 'fixture'):
                with self.subTest(state=state, branch=branch):
                    recorded = pull(headRefName=branch)
                    remaining = {**recorded, 'mergeQueueEntry': None}
                    with patch.object(github, 'queue', return_value=[entry(recorded, state)]), \
                            patch.object(batch, 'source', side_effect=[recorded, remaining]), \
                            patch.object(batch, 'withdraw') as remove, patch.object(github, 'mutation') as mutation:
                        self.assertEqual(github.withdraw_drafts('o/r'), [3])
                        remove.assert_called_once_with('o/r', recorded)
                        mutation.assert_not_called()

    def test_empty_queue_and_ready_entries_have_no_effect(self):
        for rows in ([], [entry(pull(isDraft=False))]):
            with patch.object(github, 'queue', return_value=rows), \
                    patch.object(batch, 'source') as source, patch.object(batch, 'withdraw') as remove:
                self.assertEqual(github.withdraw_drafts('o/r'), [])
                source.assert_not_called()
                remove.assert_not_called()

    def test_changed_head_and_new_ready_decision_are_not_withdrawn(self):
        for change in ({'headRefOid': OTHER}, {'isDraft': False}):
            with self.subTest(change=change), patch.object(github, 'queue', return_value=[entry(pull())]), \
                    patch.object(batch, 'source', return_value=pull(**change)), \
                    patch.object(batch, 'withdraw') as remove:
                self.assertEqual(github.withdraw_drafts('o/r'), [])
                remove.assert_not_called()

    def test_missing_admission_is_idempotent_through_real_withdrawal(self):
        absent = pull(mergeQueueEntry=None)
        with patch.object(github, 'queue', return_value=[entry(pull())]), \
                patch.object(batch, 'source', return_value=absent), patch.object(batch, 'api') as api:
            self.assertEqual(github.withdraw_drafts('o/r'), [3])
            api.assert_not_called()

    def test_real_withdrawal_uses_pr_node_and_removes_residual_auto_merge(self):
        recorded = pull()
        waiting = pull(mergeQueueEntry=None, autoMergeRequest={'enabledAt': 'now'})
        absent = pull(mergeQueueEntry=None)
        with patch.object(github, 'queue', return_value=[entry(recorded)]), \
                patch.object(batch, 'source', side_effect=[recorded, recorded, waiting, absent]), \
                patch.object(batch, 'api') as api:
            self.assertEqual(github.withdraw_drafts('o/r'), [3])
        self.assertEqual(len(api.call_args_list), 2)
        dequeue, disable = (call.args[2] for call in api.call_args_list)
        self.assertIn('dequeuePullRequest(input: {id: $id})', dequeue['query'])
        self.assertEqual(dequeue['variables'], {'id': 'PR_3'})
        self.assertIn('disablePullRequestAutoMerge', disable['query'])
        self.assertEqual(disable['variables'], {'id': 'PR_3'})

    def test_change_during_final_guard_never_mutates_admission(self):
        for change in ({'headRefOid': OTHER}, {'isDraft': False}):
            with self.subTest(change=change), patch.object(github, 'queue', return_value=[entry(pull())]), \
                    patch.object(batch, 'source', side_effect=[pull(), pull(**change)]), \
                    patch.object(batch, 'api') as api, self.assertRaisesRegex(ValueError, 'changed before'):
                github.withdraw_drafts('o/r')
            api.assert_not_called()
        with patch.object(github, 'queue', return_value=[entry(pull())]), \
                patch.object(batch, 'api', return_value={'data': {'repository': {'pullRequest': pull(state='CLOSED')}}}), \
                self.assertRaisesRegex(ValueError, 'must be open'):
            github.withdraw_drafts('o/r')

    def test_post_dequeue_head_or_ready_race_does_not_disable_new_auto_merge(self):
        for change in ({'headRefOid': OTHER}, {'isDraft': False}):
            changed = pull(mergeQueueEntry=None, autoMergeRequest={'enabledAt': 'new'}, **change)
            with self.subTest(change=change), \
                    patch.object(batch, 'source', side_effect=[pull(), changed]), \
                    patch.object(batch, 'api') as api, self.assertRaisesRegex(ValueError, 'changed during'):
                batch.withdraw('o/r', pull())
            self.assertEqual(api.call_count, 1)
            self.assertIn('dequeuePullRequest', api.call_args.args[2]['query'])

    def test_queued_draft_not_removed_and_api_errors_are_not_acknowledged(self):
        with patch.object(github, 'queue', return_value=[entry(pull())]), \
                patch.object(batch, 'source', return_value=pull()), \
                patch.object(batch, 'api'), self.assertRaisesRegex(ValueError, 'remains in the merge queue'):
            github.withdraw_drafts('o/r')
        for remaining in (pull(), pull(mergeQueueEntry=None, autoMergeRequest={'enabledAt': 'now'})):
            with patch.object(github, 'queue', return_value=[entry(pull())]), \
                    patch.object(batch, 'source', side_effect=[pull(), remaining]), \
                    patch.object(batch, 'withdraw'), self.assertRaisesRegex(ValueError, 'retains merge admission'):
                github.withdraw_drafts('o/r')
        with patch.object(github, 'queue', return_value=[entry(pull())]), \
                patch.object(batch, 'source', return_value=pull()), \
                patch.object(batch, 'api', side_effect=RuntimeError('GraphQL refused')), self.assertRaises(RuntimeError):
            github.withdraw_drafts('o/r')

    def test_cleanup_precedes_recovery_and_preserves_drafted_batch_handoff(self):
        events = []
        policy = {'maximum': 4, 'preserve_front': 2}
        record = {'version': 1, 'batch_head': SHA, 'sources': [pull(), pull(number=4)]}
        drafted = {'number': 10, 'draft': True, 'state': 'open', 'merged_at': None,
                   'body': coordinator.describe(record)}
        with patch.object(github, 'withdraw_drafts', side_effect=lambda repo: events.append('withdraw')), \
                patch('ci_policy.queue_dispatch.recover', side_effect=lambda repo: events.append('recover')), \
                patch.object(github, 'build_window', return_value=2), patch.object(github, 'enforce_holds'), \
                patch.object(github, 'batches', return_value=[drafted]), \
                patch.object(github, 'restore') as restore, patch.object(coordinator, 'api') as api, \
                patch.object(coordinator, 'build') as build:
            original = deepcopy(record)
            self.assertEqual(coordinator.run('o/r', policy), {'state': 'watching'})
            self.assertEqual(record, original)
            self.assertEqual(events, ['withdraw', 'recover'])
            restore.assert_not_called()
            api.assert_not_called()
            build.assert_not_called()

    def test_cleanup_failure_stops_recovery_and_new_batch_selection(self):
        with patch.object(github, 'withdraw_drafts', side_effect=ValueError('retains admission')), \
                patch('ci_policy.queue_dispatch.recover') as recover, \
                patch.object(coordinator, 'select') as select, self.assertRaises(ValueError):
            coordinator.run('o/r', {})
        recover.assert_not_called()
        select.assert_not_called()


class QueueRemovalTests(unittest.TestCase):
    def notify(self, runs, jobs, *, reason='CI_FAILURE', enqueued_at='2026-10-01T12:00:00Z'):
        posted = []

        def api(path, method='GET', body=None):
            if method == 'POST':
                posted.append((path, body['body']))
                return None
            return {'workflow_runs': runs}
        with patch.object(queue_removal, 'api', api), patch.object(queue_removal, 'pages', lambda *_: jobs):
            return queue_removal.notify('o/r', 12, reason=reason, enqueued_at=enqueued_at), posted

    def test_failed_group_names_its_lanes_and_run(self):
        other = {**RUN, 'id': 8, 'head_branch': 'gh-readonly-queue/main/pr-123-def'}
        notified, posted = self.notify([other, RUN], [{'name': 'lint', 'conclusion': 'failure'},
                                                      {'name': 'build', 'conclusion': 'failure'},
                                                      {'name': 'native', 'conclusion': 'cancelled'}])
        self.assertTrue(notified)
        self.assertEqual(posted[0][0], 'repos/o/r/issues/12/comments')
        self.assertIn('`build`, `lint` failed', posted[0][1])
        self.assertIn(RUN['html_url'], posted[0][1])

    def test_removal_without_a_failed_job_posts_nothing(self):
        self.assertEqual(self.notify([RUN], [{'name': 'lint', 'conclusion': 'success'}]), (False, []))
        self.assertEqual(self.notify([], []), (False, []))

    def test_entrypoint_uses_real_github_dequeued_schema_and_timeline(self):
        import json
        import tempfile
        from pathlib import Path

        jobs = [{'name': 'lint', 'conclusion': 'failure'}, {'name': 'native', 'conclusion': 'timed_out'}]

        def run_entry(number, reason, timeline_nodes, runs, *, updated_at='2026-12-25T00:00:00Z'):
            posted = []

            def api(path, method='GET', body=None):
                if path == 'graphql':
                    return {'data': {'repository': {'pullRequest': {'timelineItems': {
                        'nodes': timeline_nodes,
                    }}}}}
                if method == 'POST':
                    posted.append((path, body['body']))
                    return None
                return {'workflow_runs': runs}

            with tempfile.TemporaryDirectory() as directory:
                event_file = Path(directory) / 'event.json'
                payload = {'action': 'dequeued', 'pull_request': {'number': number, 'updated_at': updated_at}}
                if reason is not None:
                    payload['reason'] = reason
                event_file.write_text(json.dumps(payload))
                with patch.object(queue_removal, 'api', api), patch.object(queue_removal, 'pages', lambda *_: jobs):
                    result = queue_removal.main(str(event_file), 'o/r')
            return result, posted

        # Single stay with stale pull_request.updated_at still uses timeline removal time.
        pr4392_nodes = [
            {'__typename': 'AddedToMergeQueueEvent', 'createdAt': '2026-12-25T03:47:42Z'},
            {'__typename': 'RemovedFromMergeQueueEvent', 'createdAt': '2026-12-25T04:43:22Z', 'reason': 'failed_checks'},
        ]
        pr4392_run = {'id': 439201, 'head_branch': 'gh-readonly-queue/main/pr-4392-abc',
                      'created_at': '2026-12-25T03:50:00Z', 'html_url': 'https://example.test/runs/439201'}
        ok, posted = run_entry(4392, 'CI_FAILURE', pr4392_nodes, [pr4392_run], updated_at='2026-12-25T01:00:00Z')
        self.assertTrue(ok)
        self.assertEqual(len(posted), 1)
        self.assertIn('`lint` failed', posted[0][1])

        # Timeline failed_checks alone (without event reason) also posts.
        ok_tl, posted_tl = run_entry(4392, None, pr4392_nodes, [pr4392_run])
        self.assertTrue(ok_tl)
        self.assertEqual(len(posted_tl), 1)

        # Second entry after removal still attributes the notice to the first stay.
        pr4403_requeued_nodes = [
            {'__typename': 'AddedToMergeQueueEvent', 'createdAt': '2026-12-25T12:02:10Z'},
            {'__typename': 'RemovedFromMergeQueueEvent', 'createdAt': '2026-12-25T13:26:31Z', 'reason': 'failed_checks'},
            {'__typename': 'AddedToMergeQueueEvent', 'createdAt': '2026-12-25T14:08:17Z'},
        ]
        pr4403_first_run = {'id': 440301, 'head_branch': 'gh-readonly-queue/main/pr-4403-abc',
                            'created_at': '2026-12-25T12:15:00Z', 'html_url': 'https://example.test/runs/440301'}
        pr4403_second_run = {'id': 440302, 'head_branch': 'gh-readonly-queue/main/pr-4403-def',
                             'created_at': '2026-12-25T14:15:00Z', 'html_url': 'https://example.test/runs/440302'}
        ok_4403, posted_4403 = run_entry(4403, 'CI_FAILURE', pr4403_requeued_nodes, [pr4403_second_run, pr4403_first_run])
        self.assertTrue(ok_4403)
        self.assertEqual(len(posted_4403), 1)
        self.assertIn('https://example.test/runs/440301', posted_4403[0][1])

        # Once a later stay ends in merged, no failure notice is posted.
        pr4403_merged_nodes = pr4403_requeued_nodes + [
            {'__typename': 'RemovedFromMergeQueueEvent', 'createdAt': '2026-12-25T15:23:10Z', 'reason': 'merged'},
        ]
        self.assertEqual(run_entry(4403, 'CI_FAILURE', pr4403_merged_nodes, [pr4403_first_run]), (False, []))

        # CI_TIMEOUT still names only failed jobs -> 1 comment.
        pr4392_timeout_nodes = [
            {'__typename': 'AddedToMergeQueueEvent', 'createdAt': '2026-12-25T03:47:42Z'},
            {'__typename': 'RemovedFromMergeQueueEvent', 'createdAt': '2026-12-25T04:43:22Z', 'reason': 'ci_timeout'},
        ]
        ok_to, posted_to = run_entry(4392, 'CI_TIMEOUT', pr4392_timeout_nodes, [pr4392_run])
        self.assertTrue(ok_to)
        self.assertEqual(len(posted_to), 1)
        self.assertNotIn('native', posted_to[0][1])

        # MANUAL removal -> 0 comments.
        self.assertEqual(run_entry(4392, 'MANUAL', pr4392_nodes, [pr4392_run]), (False, []))

        # Failed merge group from an earlier stay -> 0 comments.
        old_run = {'id': 439200, 'head_branch': 'gh-readonly-queue/main/pr-4392-old',
                   'created_at': '2026-12-25T03:00:00Z', 'html_url': 'https://example.test/runs/439200'}
        self.assertEqual(run_entry(4392, 'CI_FAILURE', pr4392_nodes, [old_run]), (False, []))

        # No removal or stay start time on timeline -> 0 comments.
        self.assertEqual(run_entry(4392, 'CI_FAILURE', [], [pr4392_run]), (False, []))


class MaintenancePublishTests(unittest.TestCase):
    def _run_publish(self, existing_prs, existing_runs):
        dispatched = []

        def api(path, method='GET', body=None):
            if method == 'POST':
                dispatched.append((path, body))
                return {'number': 55, 'html_url': 'https://example.test/pr/55'}
            for workflow, runs in existing_runs.items():
                if f'/workflows/{workflow}/runs' in path:
                    return {'workflow_runs': runs}
            return {'workflow_runs': []}

        with patch.dict(os.environ, {'GITHUB_REPOSITORY': 'o/r'}), \
                patch.object(maintenance.subprocess, 'run'), \
                patch.object(maintenance.subprocess, 'check_output', return_value=b'diff-bytes'), \
                patch.object(maintenance, 'pages', return_value=existing_prs), \
                patch.object(maintenance, 'api', api):
            maintenance.publish()
        return dispatched

    def test_open_pr_without_all_checks_starts_only_missing_ones(self):
        existing = [{'number': 42, 'state': 'open', 'head': {'sha': 'head42'}, 'html_url': 'https://example.test/pr/42'}]
        dispatched = self._run_publish(existing, {'ci.yml': [{'id': 1, 'head_sha': 'head42'}], 'dco.yml': []})
        self.assertEqual(len(dispatched), 1)
        self.assertIn('/workflows/dco.yml/dispatches', dispatched[0][0])
        self.assertEqual(dispatched[0][1]['inputs']['pull_request'], '42')

    def test_human_closed_pr_is_left_alone(self):
        existing = [{'number': 42, 'state': 'closed', 'head': {'sha': 'head42'}, 'html_url': 'https://example.test/pr/42'}]
        dispatched = self._run_publish(existing, {'ci.yml': [], 'dco.yml': []})
        self.assertEqual(dispatched, [])

    def test_open_pr_with_only_stale_head_run_dispatches_missing_checks(self):
        existing = [{'number': 42, 'state': 'open', 'head': {'sha': 'newsha'},
                     'html_url': 'https://example.test/pr/42'}]
        dispatched = []

        def api(path, method='GET', body=None):
            if method == 'POST':
                dispatched.append((path, body))
                return {'number': 42, 'html_url': 'https://example.test/pr/42'}
            if '/workflows/ci.yml/runs' in path:
                runs = [{'id': 1, 'head_sha': 'oldsha'}]
                if 'head_sha=' in path:
                    want = path.split('head_sha=', 1)[1].split('&', 1)[0]
                    runs = [r for r in runs if r['head_sha'] == want]
                return {'workflow_runs': runs}
            return {'workflow_runs': []}

        with patch.dict(os.environ, {'GITHUB_REPOSITORY': 'o/r'}), \
                patch.object(maintenance.subprocess, 'run'), \
                patch.object(maintenance.subprocess, 'check_output', return_value=b'diff-bytes'), \
                patch.object(maintenance, 'pages', return_value=existing), \
                patch.object(maintenance, 'api', api):
            maintenance.publish()
        self.assertEqual([path.split('/workflows/')[1].split('/')[0] for path, _ in dispatched], ['ci.yml', 'dco.yml'])
