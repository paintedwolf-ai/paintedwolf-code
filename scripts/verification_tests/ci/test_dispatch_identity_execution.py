"""Workflow dispatches advertise their purpose independently of user supplied text."""
from itertools import product
import unittest
from unittest.mock import patch

from ci_policy import dispatch_identity as identity, hosted_plan, queue_dispatch
from verification_tests.ci.workflows import render, workflow


HEAD = 'a' * 40
OLD = 'b' * 40
DCO = {'event': 'workflow_dispatch', 'head_branch': 'main', 'conclusion': None,
       'repository': {'full_name': 'o/r'}, 'head_repository': {'full_name': 'o/r'}, 'path': '.github/workflows/dco.yml'}
REF = 'refs/heads/gh-readonly-queue/main/pr-3-base'


def title(name, **inputs):
    spec = workflow(name)
    values = {key: field.get('default', '') for key, field in spec.dispatch_inputs().items()}
    values.update(inputs)
    ctx = {'github': {'event_name': 'workflow_dispatch', 'sha': HEAD}, 'inputs': values}
    return render(spec.raw['run-name'], ctx)


class DispatchIdentity(unittest.TestCase):
    def missing(self, ci=None, dco=None):
        inventories = {'dco.yml': [{**DCO, 'display_title': dco}] if dco else [],
                       'ci.yml': [{'head_sha': HEAD, 'head_branch': REF.removeprefix('refs/heads/'),
                                   'event': 'workflow_dispatch', 'conclusion': None, 'display_title': ci}] if ci else []}
        with patch.object(queue_dispatch, 'api', return_value={'statuses': []}), \
                patch.object(identity, 'runs', side_effect=lambda repo, name, **filters: inventories[name]):
            return queue_dispatch.missing('o/r', REF, HEAD)

    def test_ci_profiles_and_diagnostic_lanes_do_not_replace_a_fast_dispatch(self):
        spec = workflow('ci')
        self.assertEqual(set(spec.dispatch_inputs()), {'profile', 'lane', 'pull_request'})
        pull = {'number': 3, 'created_at': '2026-12-20T00:00:00Z', 'head': {'ref': 'topic', 'sha': HEAD}}
        for profile, lane, number in product(spec.dispatch_inputs()['profile']['options'],
                                              ['', *hosted_plan.lanes(), 'invalid'], ('', '3', '4')):
            marker = title('ci', profile=profile, lane=lane, pull_request=number)
            self.assertEqual(marker, identity.CI.format(profile, lane, '' if profile == 'integration' else number, HEAD))
            self.assertEqual(self.missing(ci=marker), (True, profile != 'integration' or bool(lane)), marker)
            run = {'conclusion': None, 'head_sha': HEAD, 'head_branch': 'topic', 'event': 'workflow_dispatch', 'display_title': marker}
            with patch.object(identity, 'runs', return_value=[run]), patch.object(identity, 'dispatched', return_value=False):
                needed = identity.pending_checks('o/r', pull)
                self.assertEqual(needed, (profile != 'fast' or bool(lane) or number == '4', True), marker)

    def test_dco_dispatches_require_an_exact_target_marker(self):
        spec = workflow('dco')
        self.assertEqual(set(spec.dispatch_inputs()), {'pull_request', 'pull_request_sha', 'queue_ref', 'queue_sha', 'automatic_recovery'})
        for number, head, ref, queue in product(('', '3', '4'), ('', HEAD, OLD), ('', REF), ('', HEAD, OLD)):
            marker = title('dco', pull_request=number, pull_request_sha=head, queue_ref=ref, queue_sha=queue)
            self.assertEqual(marker, identity.DCO.format(ref, queue, number, (number and head) or '-'))
            self.assertEqual(self.missing(dco=marker), (bool(number) or ref != REF or queue != HEAD, True), marker)
            for actual in (marker, 'x' + marker, marker + 'x', marker.swapcase()):
                with patch.object(identity, 'runs', return_value=[{**DCO, 'display_title': actual}]):
                    self.assertEqual(identity.dispatched('o/r', marker), actual == marker)

    def test_manual_inventory_reaches_a_marker_on_a_later_page(self):
        marker = title('dco', queue_ref=REF, queue_sha=HEAD)
        pages = [{'workflow_runs': [{**DCO, 'display_title': title('dco', queue_ref=REF, queue_sha=OLD)}] * 100},
                 {'workflow_runs': [{**DCO, 'display_title': marker}]}]
        with patch('ci_policy.github.api', side_effect=pages) as api:
            self.assertTrue(identity.dispatched('o/r', marker))
            self.assertEqual(api.call_count, 2)

    def test_forged_or_abandoned_manual_dispatch_is_not_evidence(self):
        marker = title('dco', queue_ref=REF, queue_sha=HEAD)
        for change in ({'event': 'pull_request'}, {'head_branch': 'topic'}, {'path': '.github/workflows/ci.yml'},
                       {'repository': {'full_name': 'other/r'}}, {'head_repository': {'full_name': 'other/r'}},
                       *({'conclusion': outcome} for outcome in identity.NO_CHECK)):
            with patch.object(identity, 'pages', return_value=[{**DCO, 'display_title': marker, **change}]):
                self.assertFalse(identity.dispatched('o/r', marker))

    def test_ambiguous_moved_or_unrelated_pr_evidence_cannot_displace_a_live_check(self):
        pull = {'number': 3, 'created_at': '2026-12-20T00:00:00Z', 'head': {'ref': 'topic', 'sha': HEAD}}
        pr = {'number': 3, 'base': {'ref': 'main'}, 'head': {'sha': HEAD}}
        run = {'event': 'pull_request', 'head_sha': HEAD, 'head_branch': 'topic', 'conclusion': None,
               'pull_requests': [pr]}
        for change in ({'pull_requests': []}, {'pull_requests': [pr, pr]}, {'head_sha': OLD},
                       {'head_branch': 'another'}, {'pull_requests': [{**pr, 'number': 4}]},
                       {'pull_requests': [{**pr, 'head': {'sha': OLD}}]},
                       {'pull_requests': [{**pr, 'base': {'ref': 'other'}}]},
                       *({'conclusion': outcome} for outcome in identity.NO_CHECK)):
            with patch.object(identity, 'runs', side_effect=[[{**run, **change}], []]):
                self.assertEqual(identity.pending_checks('o/r', pull), (True, True), change)
