"""Source-bound budget snapshots and issue lifecycle decisions, independent of reporter intake and
stale closure."""
import html
import json
from pathlib import Path
import subprocess
import unittest
from urllib.parse import quote

from ci_policy import budget_snapshot as snapshot, budget_issues as issues
from ci_policy.budget_review import retained


def v1_body(row, observation, active, previous=None):
    """An artifact issue body as the retired v1 tracker wrote it."""
    state = {**{k: v for k, v in row.items() if k != 'spans'}, 'sources': row['sources'][:20], **observation, 'key': snapshot.key(row['category'], row['id']), 'active': active}
    state['measurement_source'] = observation['source_sha'] if active else (previous or {}).get('measurement_source', (previous or {}).get('source_sha', observation['source_sha']))
    if previous is not None and active:
        prior = previous.get('prior_observation') if previous.get('source_sha') == observation['source_sha'] else {
            'measured': previous['measured'], 'source_sha': previous.get('measurement_source', previous['source_sha'])}
        if prior:
            state['prior_observation'] = prior
    encoded = json.dumps(state, sort_keys=True, separators=(',', ':')).replace('<', '\\u003c').replace('>', '\\u003e')
    status = ('Retained by bounded architectural review' if retained(row) else 'Review required') if active else 'Within the cleanup threshold or removed'
    measurement_label = 'Latest measurement' if active else 'Last above-threshold measurement'
    lines = [issues.START, '<!-- state:' + encoded + ' -->',
             f"**{status}**: `{html.escape(row['category'])}` / `{html.escape(row['id'])}`.", '',
             f"{measurement_label}: **{row['measured']}**. Warning threshold: **{row['warn']}**. "
             f"Hard limit: **{row['limit']}**. Effective cap: **{row['effective_cap']}**.", '',
             f"[Main observation]({observation['run_url']}) at `{observation['source_sha']}`."]
    prior = state.get('prior_observation')
    if prior:
        lines += ['', f"Previous observation: **{prior['measured']}** at `{prior['source_sha']}`; delta **{row['measured'] - prior['measured']:+d}**."]
    review = row.get('review')
    if review:
        lines += ['', f"Workstream: `{review['workstream']}`. Classification: `{review['kind']}`.",
                  f"Design decision: **{review['disposition']}**; review state: **{review['state']}**.",
                  html.escape(review['reason']), f"Reviewed source: `{review['reviewed_commit']}`."]
        if review['disposition'] == 'retain':
            lines += [f"Review ceiling: **{review['ceiling']}**. Boundary changes or growth renew review; hard limits remain unchanged."]
    if row['exception_reason']:
        lines += ['', 'Exception: ' + html.escape(row['exception_reason'])]
    links = [f"[{html.escape(path)}](https://github.com/{observation['repository']}/blob/"
             f"{observation['source_sha']}/{quote(path, safe='/')})" for path in row['sources'][:20]]
    lines += ['', 'Sources: ' + ', '.join(links)]
    if len(row['sources']) > 20:
        lines += [f"The report lists {len(row['sources'])} source paths."]
    lines += ['', 'Review cohesion, dependencies, and lifecycle before choosing a refactor or a bounded design decision. '
              'Preserve operation contracts and verify through the repository task runner.', issues.END]
    return '\n'.join(lines)



def row(artifact='pkg/server.go', category='source_files', measured=350):
    source = artifact.rpartition('/')[0] + '/server.go' if category.startswith('go_') else artifact
    return dict(category=category, id=artifact, measured=measured, warn=300, limit=900,
                touched=True, spans=[], effective_cap=900, exception_reason='', sources=[source])


def report(rows=None):
    value = {'suite': 'maintainability', 'tracking': {'schema_version': 1, 'complete': True,
                                                   'artifacts': rows if rows is not None else [row()]}}
    snapshot.seal(value, 'a' * 40, 'b' * 40, 'c' * 40)
    return value


def observation(sha='a' * 40):
    return dict(source_sha=sha, source_tree='b' * 40, base_sha='c' * 40, digest='d' * 64,
                run_id=42, run_attempt=1, run_url='https://github.com/owner/repo/actions/runs/42',
                repository='owner/repo', merged_prs=[7])


def issue(number=1, state='open', state_reason=None, body=None):
    return dict(number=number, title='A human-edited title', state=state, state_reason=state_reason,
                body=body if body is not None else v1_body(row(), observation(), True),
                user={'login': 'github-actions[bot]'})


class SnapshotTests(unittest.TestCase):
    def test_snapshot_roundtrip_and_empty_complete_inventory(self):
        for rows in [[row()], []]:
            value, artifacts = snapshot.validate(report(rows), 'a' * 40, 'b' * 40)
            self.assertEqual(len(artifacts), len(rows))
            self.assertTrue(value['complete'])

    def test_invalid_inventory_refuses_reconciliation(self):
        mutations = [lambda v: v.pop('tracking'), lambda v: v.update(suite='prompts'),
                     lambda v: v['tracking'].update(complete=False),
                     lambda v: v['tracking'].update(schema_version=2),
                     lambda v: v['tracking'].update(source_sha='f' * 40),
                     lambda v: v['tracking'].update(source_tree='f' * 40),
                     lambda v: v['tracking'].update(base_sha='invalid'),
                     lambda v: v['tracking'].update(artifacts=[row(), row()]),
                     lambda v: v['tracking'].update(artifacts=[row(category='unknown')]),
                     lambda v: v['tracking'].update(artifacts=[row(artifact='../unsafe')]),
                     lambda v: v['tracking'].update(artifacts=[{**row(), 'sources': []}]),
                     lambda v: v['tracking'].update(artifacts=[{**row(), 'warn': True}]),
                     lambda v: v['tracking'].update(artifacts=[row(measured=300)]),
                     lambda v: v['tracking'].update(artifacts=[{**row(), 'effective_cap': 1000}])]
        for mutation in mutations:
            value = report()
            mutation(value)
            if 'tracking' in value:
                value['tracking']['digest'] = snapshot.digest({k: v for k, v in value['tracking'].items() if k != 'digest'})
            with self.subTest(value=value), self.assertRaises(ValueError):
                snapshot.validate(value, 'a' * 40, 'b' * 40)
        value = report()
        value['tracking']['artifacts'][0]['measured'] += 1
        with self.assertRaises(ValueError):
            snapshot.validate(value, 'a' * 40, 'b' * 40)

    def test_a_warning_only_category_carries_no_limit_or_cap(self):
        warning_only = {**row(category='test_files', measured=5000), 'limit': None, 'effective_cap': None}
        _, artifacts = snapshot.validate(report([warning_only]), 'a' * 40, 'b' * 40)
        self.assertIsNone(next(iter(artifacts.values()))['limit'])
        for change in ({'effective_cap': 900}, {'limit': 0}, {'measured': 300}):
            value = report([{**warning_only, **change}])
            with self.subTest(change=change), self.assertRaises(ValueError):
                snapshot.validate(value, 'a' * 40, 'b' * 40)

    def test_docs_pages_track_by_their_words(self):
        pages = [{**row(artifact='docs/security.md', category='concept_docs', measured=1600), 'warn': 1500, 'limit': 2500, 'effective_cap': 2500},
                 {**row(artifact='docs/operations/release.md', category='operations_docs', measured=2600), 'warn': 2500, 'limit': 3500, 'effective_cap': 3500}]
        _, artifacts = snapshot.validate(report(pages), 'a' * 40, 'b' * 40)
        self.assertEqual(sorted(entry['category'] for entry in artifacts.values()), ['concept_docs', 'operations_docs'])

    def test_stable_identity_excludes_measurement_and_pr(self):
        self.assertEqual(snapshot.key('source_files', 'pkg/server.go'), snapshot.key(row()['category'], row()['id']))
        self.assertNotEqual(snapshot.key('source_files', 'pkg/server.go'), snapshot.key('test_files', 'pkg/server.go'))


class WorkstreamTests(unittest.TestCase):
    def setUp(self):
        from ci_policy import budget_workstreams
        self.groups = budget_workstreams

    def artifacts(self, *rows):
        return {snapshot.key(r['category'], r['id']): r for r in rows}

    def test_a_warning_only_artifact_counts_as_no_hard_limit_breach(self):
        bounded = row(measured=950)
        warning_only = {**row(artifact='pkg/long_test.go', category='test_files', measured=5000),
                        'limit': None, 'effective_cap': None}
        self.assertTrue(self.groups.past_hard_limit(bounded, 'limit'))
        self.assertFalse(self.groups.past_hard_limit(warning_only, 'limit'))
        self.assertFalse(self.groups.past_hard_limit(warning_only, 'effective_cap'))
        body = self.groups.block('pkg', [warning_only], observation())
        self.assertIn('| 5000 | 300 | none | none |', body)

    def test_structural_grouping_grows_without_a_module_catalog(self):
        for path, expected in [('lycaon/internal/newmodule/nested/service.go', 'lycaon/internal'),
                               ('new-client/src/newarea/file.ts', 'new-client/src'),
                               ('new-client/src/newarea/internal/file.ts', 'new-client/src'),
                               ('lycaon/test/contract/internal/check/test.go', 'lycaon/test'),
                               ('lycaon/test/contract/new/test.go', 'lycaon/test'),
                               ('scripts/new/path.py', 'scripts'), ('client/src/App.tsx', 'client/src')]:
            self.assertEqual(self.groups.workstream(row(path)), expected)

    def test_migration_adopts_oldest_and_preserves_human_notes_and_evidence(self):
        first = row('app/internal/module/a.go')
        second = row('app/internal/module/module.Service', 'go_receiver_lines')
        old = issue(number=2, body='Human notes\n' + v1_body(first, observation(), True) + '\nAfterword')
        other = issue(number=3, body=v1_body(second, observation(), True))
        operations, _ = self.groups.plan([other, old], self.artifacts(first, second), observation())
        self.assertEqual([o['action'] for o in operations], ['update', 'consolidate'])
        self.assertEqual(operations[0]['number'], 2)
        body = operations[0]['body']['body']
        self.assertTrue(body.startswith('Human notes\n'))
        self.assertTrue(body.endswith('\nAfterword'))
        self.assertEqual(len(self.groups.group_state(issue(body=body))['artifacts']), 2)
        self.assertIn('Consolidated into #2', operations[1]['body']['body'])
        current = {**old, **operations[0]['body']}
        duplicate = {**other, **operations[1]['body']}
        self.assertEqual(self.groups.plan([current, duplicate], self.artifacts(first, second), observation('f' * 40)), ([], 0))
        preamble = ('Measured 1041; limit 600. [Evidence](https://github.com/owner/repo/actions/runs/1). '
                    'Reduce this artifact along cohesive domain boundaries.\n\n')
        footer = ('\n\nInitial consolidation preserves historical observations from the individual issues. '
                  'Source links identify their recorded revisions; this migration does not claim a fresh measurement '
                  'or completed refactor. Subsequent qualification snapshots reconcile current debt.\n')
        stale = {**current, 'body': preamble + current['body'][len('Human notes\n'):-len('\nAfterword')] + footer}
        cleaned, _ = self.groups.plan([stale, duplicate], self.artifacts(first, second), observation('f' * 40))
        self.assertEqual([o['action'] for o in cleaned], ['update'])
        self.assertTrue(cleaned[0]['body']['body'].startswith(self.groups.START))
        self.assertTrue(cleaned[0]['body']['body'].endswith(issues.END))

    def test_partial_migration_replay_does_not_recreate_artifact_issues(self):
        first, second = row('pkg/a.go'), row('pkg/b.go')
        old = issue(body=v1_body(first, observation(), True))
        other = issue(number=2, body=v1_body(second, observation(), True))
        ops, _ = self.groups.plan([old, other], self.artifacts(first, second), observation())
        current = {**old, **ops[0]['body']}
        repeated, _ = self.groups.plan([current, other], self.artifacts(first, second), observation())
        self.assertEqual([o['action'] for o in repeated], ['consolidate'])

    def test_resolve_recur_retention_and_new_untouched_debt(self):
        entry = row('pkg/a.go')
        ops, _ = self.groups.plan([], self.artifacts(entry), observation())
        current = issue(body=ops[0]['body']['body'])
        from verification_tests.ci.test_budget_review_execution import reviewed
        retained = {**entry, 'review': reviewed()['review']}
        ops, suppressed = self.groups.plan([current], self.artifacts(retained), observation())
        self.assertEqual(ops[0]['action'], 'resolve')
        self.assertEqual(suppressed, 1)
        closed = {**current, **ops[0]['body']}
        self.assertEqual(self.groups.plan([closed], {}, observation()), ([], 0))
        renewed = {**retained, 'review': {**retained['review'], 'state': 'boundary_changed'}}
        ops, _ = self.groups.plan([closed], self.artifacts(renewed), observation(), intake_keys=set())
        self.assertEqual(ops[0]['action'], 'reopen')
        untouched = {**entry, 'id': 'pkg/b.go', 'touched': False}
        ops, _ = self.groups.plan([current], self.artifacts(entry, untouched), observation())
        self.assertEqual(ops, [])

    def test_human_copies_and_malformed_state_cannot_mutate_issues(self):
        ops, _ = self.groups.plan([], self.artifacts(row()), observation())
        body = ops[0]['body']['body']
        human = issue(body=body)
        human['user']['login'] = 'someone'
        self.assertEqual(self.groups.plan([human], self.artifacts(row()), observation())[0][0]['action'], 'create')
        for broken in [body * 2, self.groups.START, body.replace('"workstream":"pkg"', '"workstream":"../unsafe"')]:
            with self.assertRaises(ValueError):
                self.groups.plan([issue(body=broken)], self.artifacts(row()), observation())

    def test_resolved_oldest_issue_does_not_leave_open_legacy_siblings(self):
        closed = issue(state='closed', state_reason='completed')
        open_issue = issue(number=2)
        ops, _ = self.groups.plan([closed, open_issue], {}, observation())
        self.assertEqual(ops[0]['action'], 'resolve')
        self.assertEqual(ops[0]['number'], 2)

    def test_fingerprint_covers_sources_shape_policy_and_review(self):
        entry = row()
        ops, _ = self.groups.plan([], self.artifacts(entry), observation())
        current = issue(body=ops[0]['body']['body'])
        for change in [{'sources': ['pkg/new.go']}, {'shape': '1' * 64}, {'warn': 250},
                       {'exception_reason': 'bounded decision'}, {'measured': 360}]:
            with self.subTest(change=change):
                ops, _ = self.groups.plan([current], self.artifacts({**entry, **change}), observation())
                self.assertEqual(ops[0]['action'], 'update')

    def test_large_area_rolls_up_without_issue_or_body_sprawl(self):
        entries = [row(f'app/internal/module{i}/long_named_file{i}.go') for i in range(500)]
        ops, _ = self.groups.plan([], self.artifacts(*entries), observation())
        self.assertEqual(len(ops), 1)
        self.assertLess(len(ops[0]['body']['body'].encode()), 60000)
        self.assertIn('linked complete nightly report', ops[0]['body']['body'])
        self.assertEqual(len(self.groups.group_state(issue(body=ops[0]['body']['body']))['artifacts']), 500)

    def test_not_planned_dismissal_is_bounded_by_intake_and_facts(self):
        entry = row()
        closed = issue(state='closed', state_reason='not_planned')
        self.assertEqual(self.groups.plan([closed], self.artifacts(entry), observation(), intake_keys=set()), ([], 1))
        ops, _ = self.groups.plan([closed], self.artifacts({**entry, 'measured': 360}), observation(), intake_keys=set())
        self.assertEqual(ops[0]['action'], 'reopen')

    def test_backfill_and_invalidated_retention_admit_untouched_findings(self):
        entry = {**row(), 'touched': False}
        self.assertEqual(self.groups.plan([], self.artifacts(entry), observation()), ([], 0))
        self.assertEqual(self.groups.plan([], self.artifacts(entry), observation(), backfill=True)[0][0]['action'], 'create')
        from verification_tests.ci.test_budget_review_execution import reviewed
        entry['review'] = reviewed('boundary_changed')['review']
        self.assertEqual(self.groups.plan([], self.artifacts(entry), observation())[0][0]['action'], 'create')

    def test_area_dismissal_retains_fingerprints_until_facts_change(self):
        entry = row()
        ops, _ = self.groups.plan([], self.artifacts(entry), observation())
        closed = issue(state='closed', state_reason='not_planned', body=ops[0]['body']['body'])
        self.assertEqual(self.groups.plan([closed], self.artifacts(entry), observation(), intake_keys=set()), ([], 1))
        for changed in [{**entry, 'measured': 360}, {**entry, 'warn': 250}]:
            ops, _ = self.groups.plan([closed], self.artifacts(changed), observation(), intake_keys=set())
            self.assertEqual(ops[0]['action'], 'reopen')

    def test_full_application_scale_uses_compact_identities_and_bounded_summaries(self):
        entries = [row(f'app/internal/module{i}/service{i}.go') for i in range(2000)]
        entries[-1]['measured'] = 901
        ops, _ = self.groups.plan([], self.artifacts(*entries), observation(), backfill=True)
        self.assertEqual(len(ops), 1)
        body = ops[0]['body']['body']
        self.assertLess(len(body.encode()), 60000)
        state = self.groups.group_state(issue(body=body))
        self.assertEqual(len(state['artifacts']), 2000)
        self.assertEqual(len(state['evidence_digest']), 64)
        self.assertTrue(all(set(r) == {'category', 'id'} for r in state['artifacts']))
        self.assertIn('module1999', body)
        self.assertIn('additional modules are listed in the complete nightly report', body)

    def test_area_evidence_change_renews_the_shared_review(self):
        first, second = row('pkg/a.go'), row('pkg/b.go')
        ops, _ = self.groups.plan([], self.artifacts(first, second), observation())
        closed = issue(state='closed', state_reason='not_planned', body=ops[0]['body']['body'])
        self.assertEqual(self.groups.plan([closed], self.artifacts(first, second), observation(), intake_keys=set()), ([], 2))
        changed = {**second, 'warn': 250}
        ops, _ = self.groups.plan([closed], self.artifacts(first, changed), observation(), intake_keys=set())
        self.assertEqual(ops[0]['action'], 'reopen')
        self.assertEqual(len(self.groups.group_state(issue(body=ops[0]['body']['body']))['artifacts']), 2)

    def test_held_artifacts_keep_their_recorded_membership(self):
        first, second = row('pkg/a.go'), row('pkg/b.go')
        held = lambda entry: entry['id'] == 'pkg/b.go'
        ops, _ = self.groups.plan([], self.artifacts(first, second), observation(), held=held)
        self.assertEqual([o['action'] for o in ops], ['create', 'hold'])
        self.assertEqual(ops[1]['artifacts'], [{'category': 'source_files', 'id': 'pkg/b.go'}])
        listed = self.groups.group_state(issue(body=ops[0]['body']['body']))['artifacts']
        self.assertEqual([entry['id'] for entry in listed], ['pkg/a.go'])
        self.assertEqual(ops[0]['artifacts'], [{'category': 'source_files', 'id': 'pkg/a.go'},
                                               {'category': 'source_files', 'id': 'pkg/b.go'}])
        current = issue(body=self.groups.plan([], self.artifacts(first, second), observation())[0][0]['body']['body'])
        self.assertEqual(self.groups.plan([current], self.artifacts(first, second), observation(), held=held), ([], 0))
        # A held member stays listed even when the report would retain it, and its area is
        # not written when the report would drop it.
        from verification_tests.ci.test_budget_review_execution import reviewed
        retained = {**second, 'review': reviewed()['review']}
        ops, _ = self.groups.plan([current], self.artifacts(first, retained), observation(), held=held)
        self.assertEqual(len(self.groups.group_state(issue(body=ops[0]['body']['body']))['artifacts']), 2)
        ops, _ = self.groups.plan([current], self.artifacts(first, retained), observation())
        self.assertEqual(len(self.groups.group_state(issue(body=ops[0]['body']['body']))['artifacts']), 1)
        self.assertEqual(self.groups.plan([current], self.artifacts(first), observation(), held=held), ([], 0))
        self.assertEqual(self.groups.plan([current], self.artifacts(first), observation())[0][0]['action'], 'update')

    def test_held_artifact_cannot_reopen_or_renew_a_closed_area(self):
        entry = row()
        ops, _ = self.groups.plan([], self.artifacts(entry), observation())
        dismissed = issue(state='closed', state_reason='not_planned', body=ops[0]['body']['body'])
        changed = {**entry, 'measured': 360}
        self.assertEqual(self.groups.plan([dismissed], self.artifacts(changed), observation(), intake_keys=set())[0][0]['action'], 'reopen')
        self.assertEqual(self.groups.plan([dismissed], self.artifacts(changed), observation(), intake_keys=set(),
                                          held=lambda _: True), ([], 0))
        # A touch the frozen area cannot record waits for a later report.
        ops, _ = self.groups.plan([dismissed], self.artifacts(changed), observation(), held=lambda _: True)
        self.assertEqual(ops, [{'action': 'hold', 'key': 'pkg', 'artifacts': [{'category': 'source_files', 'id': 'pkg/server.go'}]}])


class IssuePolicyTests(unittest.TestCase):
    def test_only_bot_authored_budget_markers_bypass_reporter_lifecycle(self):
        source = r'''
const assert = require("node:assert/strict");
const { isExempt, markStale } = require("./.github/scripts/issue-policy.cjs");
const tracked = { number: 1, user: { login: "github-actions[bot]" },
  body: "<!-- paintedwolf-maintainability:v1 -->", labels: [],
  updated_at: "2000-01-01T00:00:00Z" };
assert.equal(isExempt(tracked), true);
assert.equal(isExempt({ ...tracked, body: "<!-- paintedwolf-maintainability:v2 -->" }), true);
assert.equal(isExempt({ ...tracked, user: { login: "someone" } }), false);
assert.equal(isExempt({ ...tracked, body: "ordinary automated report" }), false);
const writes = [];
const github = { paginate: async () => [tracked], rest: { issues: {
  listForRepo: {}, addLabels: async (...args) => writes.push(args),
  createComment: async (...args) => writes.push(args),
} } };
markStale({ github, context: { repo: { owner: "owner", repo: "repo" } },
  core: { info: () => {} } }).then(() => assert.deepEqual(writes, []));
'''
        result = subprocess.run(['node', '-e', source], cwd=Path(__file__).resolve().parents[3],
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
