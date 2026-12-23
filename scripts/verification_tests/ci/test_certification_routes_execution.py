"""Evaluate certification wakeups and the two independent required contexts."""
from itertools import product
import unittest
from unittest.mock import patch

from ci_policy import admission_metadata, queue_certification, queue_dispatch
from ci_policy.queue_batching import github
from verification_tests.ci.workflows import evaluate, render, truthy, workflow


HEAD, OLD = 'a' * 40, 'b' * 40
REF = 'refs/heads/gh-readonly-queue/main/pr-1'
BOT = 'dependabot[bot]'
CONCLUSIONS = (None, 'success', 'failure', 'cancelled', 'skipped', 'timed_out',
               'action_required', 'neutral', 'stale', 'startup_failure')


def context(name, action, *, actor='contributor', run=1, inputs=None, **payload):
    return {'github': {'event_name': name, 'actor': actor, 'run_id': run,
                       'event': {'action': action, **payload}}, 'inputs': inputs or {}}


def pull(number=1, sha=HEAD, base='main', draft=False):
    return {'number': number, 'head': {'sha': sha}, 'base': {'ref': base}, 'draft': draft}


def completion(pr, conclusion='success', *, actor='contributor', run=2, associations=None, source='pull_request'):
    if associations is None:
        associations = [] if actor == 'fork' else [{'number': pr['number'], 'head': pr['head']}]
    return context('workflow_run', 'completed', actor=actor, run=run, workflow_run={
        'event': source, 'head_sha': pr['head']['sha'], 'pull_requests': associations, 'conclusion': conclusion})


def admitted(sha, checks, statuses):
    """Use the queue controller's live reads with independent evidence per commit."""
    rules = [{'type': 'required_status_checks', 'parameters': {
        'required_status_checks': [{'context': name} for name in ('check', 'DCO-owned')]}}]
    api = {'repos/o/r/rules/branches/main': rules}
    runs = {}
    for head in (HEAD, OLD):
        api[f'repos/o/r/commits/{head}/status'] = {'statuses': [
            {'context': 'DCO-owned', 'state': statuses[head]}] if head in statuses else []}
        runs[f'repos/o/r/commits/{head}/check-runs'] = [
            {'name': 'check', 'id': 1, 'status': 'completed', 'conclusion': checks[head]}] if head in checks else []
    with patch.object(github, 'api', api.__getitem__), patch.object(github, 'pages', lambda path, key: runs[path]):
        return github.checks('o/r', sha) == 'passed'


class CertificationRoutes(unittest.TestCase):
    def setUp(self):
        self.dco = workflow('dco')
        (self.job,) = self.dco.jobs.values()
        self.policy = self.job.raw['concurrency']
        self.assertNotIn('concurrency', self.dco.raw)
        self.assertIs(self.policy['cancel-in-progress'], False)
        self.assertNotIn('queue', self.policy)

    def route(self, ctx):
        if not truthy(evaluate(self.job.condition, ctx)):
            return []
        steps = [step for step in self.job.steps if truthy(evaluate(step.condition or 'true', ctx))]
        if ctx['inputs'].get('queue_ref'):
            self.assertEqual(sum(step.invokes('ci_policy.queue_certification') for step in steps), 1)
            self.assertFalse(any(step.action() == 'paintedwolf-ai/dco-checker' for step in steps))
        else:
            self.assertEqual([step.action() for step in steps], ['paintedwolf-ai/dco-checker'])
        return [render(self.policy['group'], ctx).lower()]

    def test_only_an_automatic_first_attempt_yields_to_native_queue_certification(self):
        step = next(step for step in self.job.steps if step.invokes('ci_policy.queue_certification'))
        for actor, attempt, state in product(('contributor', 'github-actions[bot]'), ('1', '2'),
                                              (None, 'pending', 'failure', 'success')):
            with self.subTest(actor=actor, attempt=attempt, state=state):
                ctx = context('workflow_dispatch', None, actor=actor, inputs={'queue_ref': REF, 'queue_sha': HEAD})
                ctx['github']['run_attempt'] = attempt
                guard = truthy(render(step.env['AUTOMATIC_RECOVERY'], ctx))
                statuses = [{'context': 'DCO-owned', 'state': state}] if state else []
                with patch.object(queue_certification, 'context', return_value=OLD), \
                        patch.object(queue_dispatch, 'api', return_value={'statuses': statuses}) as api, \
                        patch('ci_policy.dispatch_identity.runs', return_value=[]), \
                        patch.object(queue_certification.subprocess, 'call', return_value=1) as checker:
                    status = queue_certification.run('o/r', REF, HEAD, 'checker', automatic=guard)
                suppressed = actor == 'github-actions[bot]' and attempt == '1' and state is not None
                self.assertEqual(checker.called, not suppressed)
                self.assertEqual(status, 0 if suppressed else 1)
                for call in api.call_args_list:
                    self.assertEqual(call.args, (f'repos/o/r/commits/{HEAD}/status',))

    def test_every_ready_delivery_starts_ci_before_certification(self):
        ci = workflow('ci')
        trigger = ci.trigger('pull_request')
        roots = [job for job in ci.jobs.values() if not job.needs and not job.continues]
        for action, draft, actor, base in product(trigger['types'], (True, False),
                                                   ('contributor', 'fork', BOT), trigger['branches']):
            with self.subTest(action=action, draft=draft, actor=actor, base=base):
                pr = pull(base=base, draft=draft)
                ctx = context('pull_request', action, actor=actor, pull_request=pr)
                started = [job for job in roots if truthy(evaluate(job.condition or 'true', ctx))]
                self.assertEqual(bool(started), not draft or action == 'ready_for_review')
                if not started:
                    self.assertFalse(self.route(completion(pr, 'skipped', actor=actor)))

    def test_every_subscription_routes_each_delivery_once(self):
        ci = workflow('ci').trigger('pull_request')
        target = self.dco.trigger('pull_request_target')
        self.assertEqual(set(target['types']), {*ci['types'], 'edited'})
        self.assertEqual(set(self.dco.on), {'pull_request_target', 'workflow_run', 'merge_group', 'workflow_dispatch'})
        self.assertEqual(self.dco.trigger('workflow_run')['types'], ['completed'])
        self.assertEqual(self.dco.trigger('merge_group')['types'], ['checks_requested'])
        for action, draft, actor, base, result in product(target['types'], (True, False),
                                                         ('contributor', 'fork', BOT), ('main', 'stack'), CONCLUSIONS):
            with self.subTest(action=action, draft=draft, actor=actor, base=base, result=result):
                pr = pull(base=base, draft=draft)
                ready = not draft or action == 'ready_for_review'
                observed = self.route(context('pull_request_target', action, actor=actor, pull_request=pr))
                has_ci = action in ci['types'] and base in ci['branches']
                if has_ci and result:
                    observed += self.route(completion(pr, result, actor=actor))
                # A completion doesn't carry draft state. The checker rereads it before publication.
                expected = result not in (None, 'cancelled', 'skipped') if has_ci else ready and actor != BOT
                self.assertEqual(len(observed), int(expected))
                checks = {HEAD: result} if has_ci and result and ready else {}
                for verdict in ('success', 'failure', None):
                    statuses = {HEAD: verdict} if observed and ready and verdict else {}
                    self.assertEqual(admitted(HEAD, checks, statuses),
                                     ready and has_ci and result == 'success' and verdict == 'success')
        for source in set(workflow('ci').on) - {'pull_request'}:
            self.assertFalse(self.route(completion(pull(), source=source)))

    def test_only_replaceable_wakeups_share_the_pending_slot(self):
        pending = {}
        active, = self.route(completion(pull()))
        for run in range(3, 8):
            edit = context('pull_request_target', 'edited', run=run, pull_request=pull())
            key, = self.route(edit)
            pending[key] = run
        self.assertEqual(pending, {active: 7})
        # A late cancellation cannot evict the survivor. The live rerun restores its route.
        for pr in (pull(sha=OLD), pull()):
            self.assertFalse(self.route(completion(pr, 'cancelled')))
        self.assertEqual(self.route(completion(pull(), run=8)), [active])
        distinct = [completion(pull(sha=OLD)), completion(pull(number=2)),
                    context('merge_group', 'checks_requested', merge_group={'head_ref': REF, 'head_sha': HEAD}),
                    context('workflow_dispatch', None, run=9, inputs={'pull_request': '1'}),
                    context('workflow_dispatch', None, run=10, inputs={'queue_ref': REF, 'queue_sha': HEAD})]
        for associations in ([], [pull(sha=OLD)], [pull(), pull(number=2)], [{}]):
            for run in (11 + len(distinct), 12 + len(distinct)):
                distinct.append(completion(pull(), run=run, associations=associations))
        for index, delivery in enumerate(distinct):
            key, = self.route(delivery)
            self.assertNotIn(key, pending)
            pending[key] = index

    def test_recovery_requires_both_proofs_on_the_live_commit(self):
        # A failed sign-off for any original commit blocks every context sharing the head.
        status = {'sha': HEAD, 'statuses': [{'context': 'DCO-owned', 'state': 'failure'}]}
        with patch.object(admission_metadata, 'repository', return_value='repos/o/r'), \
                patch.object(admission_metadata, 'api', return_value=status):
            for number in (1, 2):
                pr = pull(number)
                self.assertTrue(admission_metadata.rejection({'pull_request': pr}))
                self.assertTrue(self.route(completion(pr, 'failure')))
                self.assertFalse(admitted(HEAD, {HEAD: 'success'}, {HEAD: 'failure'}))
                self.assertFalse(admitted(HEAD, {HEAD: 'failure'}, {HEAD: 'success'}))
                self.assertTrue(self.route(completion(pr, 'success')))
                self.assertTrue(admitted(HEAD, {HEAD: 'success'}, {HEAD: 'success'}))
        for ci_head, dco_head in product((OLD, HEAD), repeat=2):
            self.assertEqual(admitted(HEAD, {ci_head: 'success'}, {dco_head: 'success'}),
                             ci_head == dco_head == HEAD)
        # A dispatch that outlives the queue ref cannot submit the obsolete group.
        for current in (OLD, HEAD):
            ctx = context('workflow_dispatch', None, inputs={'queue_ref': REF, 'queue_sha': OLD})
            self.assertTrue(self.route(ctx))
            with patch.object(queue_dispatch, 'api', return_value={'object': {'sha': current}}), \
                    patch.object(queue_dispatch, 'entries', return_value=[]), \
                    patch.object(queue_certification.subprocess, 'call') as checker:
                with self.assertRaises(ValueError):
                    queue_certification.run('o/r', REF, OLD, 'checker')
                checker.assert_not_called()
