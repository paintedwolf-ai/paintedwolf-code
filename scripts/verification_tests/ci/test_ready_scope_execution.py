import copy
import shlex
from contextlib import ExitStack
import unittest
import verification_plan
from unittest.mock import patch

from ci_policy import ready_scope
from verification_tests.ci.workflows import ROOT, generator_guards, load

CONTRACTS = ['./task', 'test:contract', '--', './test/contract/...']
INTEGRATION = ['./task', 'test:integration:changes']


class ReadyScopeTests(unittest.TestCase):
    def phases(self, selected, changed=(), mutate=None):
        metadata = {'github.com/lycaon/lycaon/internal/' + name:
                    {'dir': 'lycaon/internal/' + name, 'tested': name != 'untested'}
                    for name in ('changed', 'dependent', 'exempt', 'untested')}
        data = copy.deepcopy(verification_plan.catalog())
        if mutate:
            mutate(data)
        with ExitStack() as stack:
            stack.enter_context(patch('ci_policy.impact.go_scope', return_value=selected))
            stack.enter_context(patch('coverage_changes.go_changed_files', return_value=list(changed)))
            stack.enter_context(patch('coverage_changes.go_packages', return_value=metadata))
            stack.enter_context(patch('coverage_changes.exempt_packages',
                                      return_value=frozenset({'github.com/lycaon/lycaon/internal/exempt'})))
            stack.enter_context(patch.object(ready_scope, 'catalog', return_value=data))
            return ready_scope.short_phases({'full': selected is None, 'paths': list(changed)})

    def test_contracts_always_run_before_the_affected_short_tests(self):
        selected, packages = self.phases(['./test/contract/host', './internal/foo', './test/smoke'])
        self.assertEqual(packages, ['./internal/foo'])
        self.assertEqual(selected, [CONTRACTS, ['./task', 'test:short', '--', './internal/foo']])

    def test_unknown_scope_runs_the_complete_short_recipe(self):
        self.assertEqual(self.phases(None), ([CONTRACTS, ['./task', 'test:short']], None))
        self.assertEqual(ready_scope.test_phases(None),
                         ([CONTRACTS, ['./task', 'test:short'], INTEGRATION], None))

    def test_empty_affected_go_scope_has_no_empty_invocation(self):
        selected, packages = self.phases(['./test/contract/host'])
        self.assertEqual((selected, packages), ([CONTRACTS], []))

    def test_changed_coverage_runs_a_package_once(self):
        selected, packages = self.phases(['./internal/changed', './internal/dependent'], ['lycaon/internal/changed/a.go'])
        self.assertEqual(packages, ['./internal/changed', './internal/dependent'])
        self.assertEqual(selected, [CONTRACTS, ['./task', 'test:short', '--', './internal/dependent']])

    def test_test_only_changes_do_not_remove_short_tests(self):
        selected, _ = self.phases(['./internal/changed'])
        self.assertEqual(selected, [CONTRACTS, ['./task', 'test:short', '--', './internal/changed']])

    def test_exempt_and_untested_changed_packages_remain_in_short_selection(self):
        selected, _ = self.phases(['./internal/exempt', './internal/untested'],
                                  ['lycaon/internal/exempt/a.go', 'lycaon/internal/untested/a.go'])
        self.assertEqual(selected, [CONTRACTS, ['./task', 'test:short', '--', './internal/exempt', './internal/untested']])

    def test_future_short_recipe_options_disable_coverage_partition(self):
        def mutate(data):
            data['go']['test:short']['options'] = ['--race']
        selected, _ = self.phases(['./internal/changed'], ['lycaon/internal/changed/a.go'], mutate)
        self.assertEqual(selected, [CONTRACTS, ['./task', 'test:short', '--', './internal/changed']])

    def test_full_go_scope_uses_current_metadata_and_keeps_every_uncovered_package(self):
        selected, _ = self.phases(None, ['lycaon/internal/changed/a.go'])
        self.assertEqual(selected, [CONTRACTS, ['./task', 'test:short', '--', './internal/dependent', './internal/exempt',
                                                './internal/untested']])

    def test_metadata_failure_refuses_partition_instead_of_dropping_tests(self):
        with patch('ci_policy.impact.go_scope', return_value=['./internal/changed']), \
                patch('coverage_changes.go_changed_files', return_value=['lycaon/internal/changed/a.go']), \
                patch('coverage_changes.go_packages', side_effect=ValueError('metadata')), \
                self.assertRaises(ValueError):
            ready_scope.test_phases({'full': False, 'paths': ['lycaon/internal/changed/a.go']})

    def test_edited_packages_run_their_integration_tests_after_the_short_tests(self):
        with patch('ci_policy.impact.go_scope', return_value=['./test/contract/host']):
            selected, packages = ready_scope.test_phases({'full': False, 'paths': ['lycaon-den/src/ui.ts']})
        self.assertEqual((selected, packages), ([CONTRACTS, INTEGRATION], []))

    def test_checks_run_native_admission_then_the_checks(self):
        with patch('ci_policy.native_admission.commands', return_value=[['./task', 'native']]):
            self.assertEqual(ready_scope.check_phases(['build', 'budgets', 'docs:links'], {'full': False}),
                             [['./task', 'native'], ['./task', 'build', 'budgets', 'docs:links']])

    def test_cross_platform_build_runs_only_when_go_can_compile_differently(self):
        targets = ['build', 'build:cross', 'budgets']
        with patch('ci_policy.native_admission.commands', return_value=[]), \
                patch.object(ready_scope, 'drift_runs', return_value=[]):
            for scope in (None, {'full': True, 'paths': []}, {'full': False, 'paths': ['lycaon/internal/a/a.go']},
                          {'full': True, 'paths': ['lycaon/go.sum']}):
                with self.subTest(scope=scope):
                    self.assertEqual(ready_scope.check_phases(targets, scope),
                                     [['./task', 'build', 'build:cross', 'budgets']])
            for paths in (['lycaon-den/src/ui.ts'], ['lycaon/internal/a/testdata/case.json']):
                with self.subTest(paths=paths):
                    self.assertEqual(ready_scope.check_phases(targets, {'full': False, 'paths': paths}),
                                     [['./task', 'build', 'budgets']])


DRIFT = {
    'registry': {'run': ['codegen:registry:check'], 'generators': ['./cmd/codegen-registry'],
                 'inputs': ['lycaon/config/packs/*', 'schemas/registry.json']},
    'bindings': {'run': ['codegen:bindings:check'], 'generators': ['./cmd/codegen-bindings', './cmd/codegen-index'],
                 'inputs': ['lycaon-den/src/bindings.generated.ts']},
    'corpus': {'run': ['test:digest', '--', '--named-tests', 'test:digest/corpus'],
               'inputs': ['lycaon/internal/db/*']},
}
CORPUS = ['./task', *DRIFT['corpus']['run']]


class ReadyDriftTests(unittest.TestCase):
    def runs(self, paths, reached=(), full=False):
        with patch.object(ready_scope, 'catalog', return_value={'ready_drift': DRIFT}), \
                patch('ci_policy.impact.go_scope', return_value=reached) as graph:
            return ready_scope.drift_runs({'full': full, 'paths': paths}), graph

    def test_an_input_glob_selects_its_check_without_the_go_graph(self):
        runs, graph = self.runs(['lycaon-den/src/bindings.generated.ts'])
        self.assertEqual(runs, [['codegen:bindings:check']])
        graph.assert_not_called()

    def test_a_reached_generator_selects_its_check(self):
        producers = DRIFT['bindings']['generators']
        for reached in ([producers[0]], [producers[1]], producers):
            with self.subTest(reached=reached):
                runs, _ = self.runs(['lycaon/internal/copy/copy.go'], ['./internal/copy', *reached])
                self.assertEqual(runs, [['codegen:bindings:check']])

    def test_globs_and_the_go_graph_select_together_in_plan_order(self):
        runs, _ = self.runs(['lycaon/internal/db/schema.sql', 'lycaon/config/packs/a/policy/hint.yaml'],
                            ['./internal/db', './cmd/codegen-bindings'])
        self.assertEqual(runs, [['codegen:registry:check'], ['codegen:bindings:check'], DRIFT['corpus']['run']])

    def test_an_unresolved_go_graph_selects_every_generator(self):
        runs, _ = self.runs(['lycaon/internal/copy/copy.go'], None)
        self.assertEqual(runs, [['codegen:registry:check'], ['codegen:bindings:check']])

    def test_an_unreached_change_selects_nothing(self):
        runs, _ = self.runs(['lycaon/internal/copy/copy.go'], ['./internal/copy'])
        self.assertEqual(runs, [])
        self.assertEqual(self.runs(['lycaon-den/src/ui.ts'])[0], [])

    def test_a_scope_without_a_base_runs_every_check(self):
        for full in (True, None):
            with self.subTest(full=full), patch.object(ready_scope, 'catalog', return_value={'ready_drift': DRIFT}):
                scope = None if full is None else {'full': True, 'paths': []}
                self.assertEqual(len(ready_scope.drift_runs(scope)), len(DRIFT))

    def test_check_phases_join_single_stages_and_run_arguments_after(self):
        runs = [['codegen:registry:check'], DRIFT['corpus']['run']]
        with patch('ci_policy.native_admission.commands', return_value=[]), \
                patch.object(ready_scope, 'drift_runs', return_value=runs):
            self.assertEqual(ready_scope.check_phases(['build'], {'full': False, 'paths': ['lycaon/internal/db/a.go']}),
                             [['./task', 'build', 'codegen:registry:check'], CORPUS])

    def test_live_plan_selects_both_drift_classes_from_their_sources(self):
        corpus = ['./task', 'test:digest', '--', '--named-tests', 'test:digest/release-candidate-corpus']
        with patch('ci_policy.impact.go_scope', return_value=[]), \
                patch('ci_policy.native_admission.commands', return_value=[]):
            for path in ('lycaon/internal/db/schema.sql', 'lycaon/internal/db/migrations/v9.go'):
                with self.subTest(path=path):
                    self.assertIn(corpus, ready_scope.check_phases(['build'], {'full': False, 'paths': [path]}))
            pack = {'full': False, 'paths': ['lycaon/config/packs/painted-wolf/policy/hint.yaml']}
            self.assertIn('codegen:guidance-registry:check', ready_scope.check_phases(['build'], pack)[0])
            for path in ('schemas/agent-public-retirements.json', 'schemas/workflow_vocabulary.json',
                         'lycaon/internal/vocabulary/denied_terms.yaml', 'lycaon/internal/vocabulary/denied_terms.generated.go'):
                with self.subTest(path=path):
                    selected = ready_scope.check_phases(['build'], {'full': False, 'paths': [path]})
                    self.assertIn('codegen:vocabulary-catalog:check', selected[0])
                    self.assertNotIn('codegen:guidance-registry:check', selected[0])

    def generation_files(self, manifest, guard):
        task = manifest['tasks'][guard.removesuffix(':check')]
        base = ROOT / task.get('dir', '').replace('{{.GO_DIR}}', manifest['vars']['GO_DIR'])
        for key in ('sources', 'generates'):
            for pattern in task.get(key, []):
                pattern = pattern.replace('{{.SCRIPTS_DIR}}', 'scripts')
                if pattern.endswith('/**'):
                    pattern += '/*'
                files = [path for path in base.glob(pattern) if path.is_file()]
                self.assertTrue(files, (guard, pattern))
                for path in files:
                    if key != 'sources' or path.suffix != '.go':
                        yield key, path.resolve().relative_to(ROOT).as_posix()

    def test_task_inputs_and_outputs_select_their_full_and_ready_guards(self):
        manifest = load('Taskfile.yml')
        plan = verification_plan.catalog()
        full = ready_scope.drift_runs({'full': True})
        check = {stage['name'] for stage in verification_plan.expand(['check'])}
        inspected = set()
        with patch.object(ready_scope, 'catalog', return_value=plan), patch('ci_policy.impact.go_scope', return_value=[]):
            for guard in generator_guards():
                self.assertIn(guard, check)
                self.assertIn([guard], full)
                for key, changed in self.generation_files(manifest, guard):
                    with self.subTest(guard=guard, path=changed):
                        runs = ready_scope.drift_runs({'full': False, 'paths': [changed]})
                        self.assertIn([guard], runs)
                        inspected.add(key)
        self.assertEqual(inspected, {'sources', 'generates'})

    def test_each_direct_go_producer_selects_its_guard(self):
        manifest = load('Taskfile.yml')
        producers = set()
        for guard in generator_guards():
            for command in manifest['tasks'][guard]['cmds']:
                args = shlex.split(command if isinstance(command, str) else command['cmd'])
                if args[:2] == ['go', 'run']:
                    producers.add((guard, args[2]))
        self.assertTrue(producers)
        for guard, producer in producers:
            with self.subTest(guard=guard, producer=producer), patch('ci_policy.impact.go_scope', return_value=[producer]):
                runs = ready_scope.drift_runs({'full': False, 'paths': ['lycaon/internal/fixture/input.go']})
                self.assertEqual(runs.count([guard]), 1)

    def test_wire_guard_covers_catalog_scripts_and_projected_files(self):
        with patch('ci_policy.impact.go_scope', return_value=[]):
            for path in ('schemas/wire_vocabularies.generated.json', 'scripts/codegen-wire-enums.sh',
                         'lycaon/internal/db/queries/read.sql', 'lycaon/internal/domain/kind.generated.go'):
                with self.subTest(path=path):
                    self.assertIn(['codegen:wire-enums:check'], ready_scope.drift_runs({'full': False, 'paths': [path]}))

    def test_lockfile_only_change_selects_den_types_drift_check(self):
        with patch('ci_policy.impact.go_scope', return_value=[]):
            runs = ready_scope.drift_runs({'full': False, 'paths': ['lycaon-den/bun.lock']})
        self.assertIn(['codegen:den-types:check'], runs)

    def test_catalog_refuses_incomplete_drift_declarations(self):
        from verification_tests.ci.fixture_plan import plan

        def drop(name):
            return lambda data: data['ready_drift'].pop(name)

        def replace(**fields):
            return lambda data: data['ready_drift']['release-candidate-corpus'].update(fields)
        for mutate in (drop('codegen:guidance-registry:check'), replace(run=['unknown:stage']), replace(inputs=[]),
                       replace(generators=['cmd/x']), replace(generators=[]), replace(generators='./cmd/x'),
                       replace(generators=['./cmd/x', './cmd/x']), replace(extra=True),
                       lambda data: data['ready_drift'].update(bad=[])):
            with self.subTest(mutate=mutate), plan(mutate=mutate), self.assertRaises(ValueError):
                verification_plan.catalog()


if __name__ == '__main__':
    unittest.main()
