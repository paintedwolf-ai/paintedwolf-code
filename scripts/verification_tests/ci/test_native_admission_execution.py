"""Native admission compiles affected targets without executing their tests, and the real supervisor
variant fails before expensive ordinary readiness checks."""
import copy
import unittest
from unittest.mock import patch

from ci_policy import hosted_plan, native_admission, native_verify, ready_scope
import verification_plan
from verification_tests.ci.fixture_plan import live

DEN = live(runs="den:typecheck")
ADMISSION = live(phase="admission")
COVERAGE = live(runs="coverage:changes", profiles=["fast"])
LINT_ADMISSION = live(runs="arch-lint:changes", area="always")
ADMISSION_TESTS = live(phase="admission-tests")


class NativeAdmissionTests(unittest.TestCase):
    def test_admission_runs_supervisor_with_script_coverage_in_its_own_lane(self):
        go = {ADMISSION: 'verification', COVERAGE: 'verification', LINT_ADMISSION: 'analysis',
              ADMISSION_TESTS: 'verification'}
        broad_expected = [['./task', *check['run']] for check in hosted_plan.lanes()[ADMISSION]['admission_checks']]
        for scope, frontend, expected in (
                (None, True, broad_expected),
                ({'full': True, 'paths': []}, True, broad_expected),
                ({'full': False, 'paths': ['lycaon-den/src-tauri/src/main.rs']}, True, []),
                ({'full': False, 'paths': ['lycaon/internal/decide/native/src/main.rs']}, False, [])):
            broad = scope is None or scope['full']
            self.assertEqual(native_admission.commands(scope), expected)
            rows = hosted_plan.matrix('fast', scope=scope)['include']
            setups = go.copy()
            if broad:
                setups[live(area='scripts')] = 'verification'
            if frontend:
                setups[DEN] = 'frontend'
            self.assertEqual({row['lane']: row['setup'] for row in rows}, setups)
        # The native unit tests compile in the merge queue, without the engines a host check needs.
        native = [lane for lane in hosted_plan.lanes().values() if 'den:test:rust' in lane['targets']]
        self.assertTrue(native)
        for lane in native:
            self.assertIn('integration', lane['profiles'])
            self.assertFalse(hosted_plan.provisioned(lane)['runtime_engines'])

    def test_package_metadata_lint_runs_for_exactly_its_inputs(self):
        lint = [['./task', 'release:rehearse:deb-metadata'], ['./task', 'release:rehearse:rpm-metadata']]
        for path in ('packaging/linux/deb/postinst', 'packaging/linux/rpm/rpmlint.toml', 'scripts/linux_release/payload.py',
                     'scripts/linux-package-assemble.py', 'scripts/linux-package-config.py'):
            with self.subTest(path=path):
                scope = {'full': False, 'paths': [path]}
                commands = native_admission.commands(scope)
                self.assertEqual([command for command in commands if command in lint], lint)
                ready = next(row for row in hosted_plan.matrix('fast', scope=scope)['include'] if row['lane'] == ADMISSION)
                self.assertTrue(ready['repository_tools'])
        for path in ('lycaon-den/src/ui.ts', 'lycaon/internal/settings/settings.go', 'scripts/linux-package-manifest.py',
                     'docs/packaging.md'):
            with self.subTest(path=path), patch('ci_policy.impact.go_scope', return_value=[]):
                self.assertFalse(any(command in lint for command in native_admission.commands({'full': False, 'paths': [path]})))

    def test_package_checks_run_when_the_change_reaches_their_package(self):
        checks = [check for check in hosted_plan.lanes()[ADMISSION]['admission_checks'] if 'package' in check]
        self.assertTrue(checks)
        scope = {'full': False, 'paths': ['lycaon/internal/example/example.go']}
        for check in checks:
            run = ['./task', *check['run']]
            with self.subTest(package=check['package']):
                for reached, selected in (([check['package'], './internal/example'], True),
                                          (['./internal/example'], False), (None, True)):
                    with patch('ci_policy.impact.go_scope', return_value=reached):
                        self.assertEqual(run in native_admission.commands(scope), selected)
                # The planner provisions for every package a Go change might reach without resolving the graph.
                with patch('ci_policy.impact.go_scope', side_effect=AssertionError('resolved while planning')):
                    lane = hosted_plan.lanes()[ADMISSION]
                    self.assertIn(check['run'], native_admission.admission_runs(lane, scope, resolve=False))
                with patch('ci_policy.impact.go_scope', side_effect=AssertionError('resolved without Go source')):
                    self.assertNotIn(run, native_admission.commands({'full': False, 'paths': ['docs/README.md']}))

    def test_native_selection_is_checked_before_admission_and_cannot_reuse_full_tests(self):
        for target in ('den:test:rust', 'decide:test'):
            verification_plan.validate_selection([target], ['--compile-only'])
            self.assertIsNone(verification_plan.request([target, '--', '--compile-only'], {}))
            for arguments in (['--compile-only', '--ignored'], ['--manifest-path', '/other'], ['-p', 'other']):
                with self.assertRaisesRegex(ValueError, 'No verification was queued'):
                    verification_plan.validate_selection([target], arguments)

    def test_compile_mode_preserves_workspace_and_test_targets(self):
        den = native_verify.commands('den', ['--compile-only'])
        self.assertEqual(den[-1], ['cargo', 'test', '--locked', '--workspace', '--all-targets', '--quiet', '--no-run'])
        self.assertNotIn('--no-run', native_verify.commands('den', [])[-1])
        self.assertEqual(native_verify.commands('decide', ['--compile-only'])[-1][-2:], ['--quiet', '--no-run'])
        for component, arguments in [('other', []), ('den', ['--skip']), ('den', ['--compile-only', 'extra'])]:
            with self.assertRaises(ValueError):
                native_verify.commands(component, arguments)

    def test_preparation_failure_prevents_compilation_and_exit_is_preserved(self):
        with patch.object(native_verify.subprocess, 'call', return_value=7) as execute:
            self.assertEqual(native_verify.run('den', ['--compile-only']), 7)
            execute.assert_called_once()
        with patch.object(native_verify.subprocess, 'call', side_effect=[0, 0]) as execute:
            self.assertEqual(native_verify.run('den', []), 0)
            self.assertEqual(execute.call_count, 2)


class GoCompileAdmissionTests(unittest.TestCase):
    def test_native_privilege_variant_runs_first_in_ephemeral_ci(self):
        for paths in (['lycaon/internal/exec/prepared.go'], ['scripts/ci_policy/native_admission.py']):
            with patch('ci_policy.impact.go_scope', return_value=[]):
                commands = native_admission.commands({'full': False, 'paths': paths})
            self.assertEqual(commands[0], ['./task', 'test:confine:linux', '--', 'supervisor'])
            self.assertEqual(commands[1:], [])
            with patch.object(ready_scope, 'drift_runs', return_value=[]), \
                    patch('ci_policy.impact.go_scope', return_value=[]):
                self.assertEqual(ready_scope.check_phases(['build'], {'full': False, 'paths': paths}),
                                 [*commands, ['./task', 'build']])
        self.assertEqual(native_admission.commands({'full': False, 'paths': ['lycaon-den/src/ui.ts']}), [])

    def test_catalog_refuses_unknown_or_partial_early_native_checks(self):
        for declaration in (None, {}, [['unknown:task']], [['test:confine:linux', '--', 'browser']]):
            data = copy.deepcopy(verification_plan.catalog())
            data['ci'][ADMISSION]['admission_checks'] = declaration
            with self.subTest(declaration=declaration), patch.object(hosted_plan, 'catalog', return_value=data):
                with self.assertRaises(ValueError):
                    hosted_plan.matrix('fast')
