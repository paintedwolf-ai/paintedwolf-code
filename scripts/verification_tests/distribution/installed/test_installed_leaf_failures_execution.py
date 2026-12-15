"""The leaf retains captured product failure proof and installs only before binding."""
from contextlib import ExitStack
import json
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.campaign import execution as leaf
from linux_release.installed_cases.records import CaseFailed, retain

SOURCE, TREE = 'b' * 40, 'a' * 40


class InstalledLeafFailureTests(unittest.TestCase):
    def fixture(self, stack, prepare):
        artifact = {'id': 'selected', 'installation': 'deb', 'architecture': 'amd64'}
        binding = {'source_commit': SOURCE, 'artifact': artifact}
        row = {'environment': 'guest', 'installation': 'deb', 'architecture': 'amd64',
               'capability': 'conversation', 'cases': ['chat-and-workflow'], 'id': 'row', 'tier': 'supported'}
        variant = {'id': 'baseline', 'display': {'protocol': 'x11'}, 'scales_percent': [100], 'release': {'version_precision': 'full'}}
        stack.enter_context(patch.object(leaf.evidence, 'artifacts', return_value={'selected': artifact}))
        stack.enter_context(patch.object(leaf, 'expand', return_value=[row]))
        stack.enter_context(patch.object(leaf, 'requirements', return_value=[variant]))
        stack.enter_context(patch.object(leaf, 'current_tree', return_value=TREE))
        stack.enter_context(patch.object(leaf, 'require_owned_guest', return_value={}))
        binder = stack.enter_context(patch.object(leaf, 'bind', return_value=binding))
        stack.enter_context(patch.object(leaf, 'collect', return_value=({'OS': 'fixture'}, {'session': {'Type': 'x11'}, 'os_release': {'ID': 'fixture'}})))
        stack.enter_context(patch.object(leaf, 'prepare_monitors', return_value={}))
        stack.enter_context(patch.object(leaf, 'observe', return_value={'variant': variant}))
        module = leaf.__package__.rpartition('.')[0] + '.installed_cases.native_workflows'
        stack.enter_context(patch.dict(sys.modules, {module: SimpleNamespace(prepare_install=prepare)}))
        return binder

    def invoke(self, output, **changes):
        values = {'case_inputs': None}
        values.update(changes)
        return leaf.execute({'environments': [{'id': 'guest'}], 'recorded_environment_facts': ['OS'],
                             'capabilities': []}, {'artifacts': [{'id': 'selected'}]}, SOURCE, 'selected', Path('/packages'), Path('/installed'),
                            'guest', output, TREE, execution_nonce='c' * 32, variant_id='baseline',
                            snapshot={}, **values)

    def test_captured_crash_keeps_status_observations_and_streams_even_after_partial_evidence(self):
        for partial in (False, True):
            with self.subTest(partial=partial), tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
                output = Path(directory) / 'leaf'
                def prepare(*args):
                    self.assertTrue(args[-1].is_dir())
                    return None
                self.fixture(stack, prepare)
                def crash(binding, capability, case, root):
                    if partial:
                        retain(binding, capability, case, root, 'unverified', {'partial': True})
                    error = CaseFailed('captured installed process exited')
                    error.observations = {'launcher_exit_code': -11}
                    error.streams = {'app-stderr': b'owned fixture crash'}
                    raise error
                stack.enter_context(patch.object(leaf, 'execute_case', side_effect=crash))
                result = self.invoke(output)
                case = result['results'][0]['cases'][0]
                self.assertEqual((case['id'], case['status']), ('chat-and-workflow', 'failed'))
                self.assertEqual(result['results'][0]['variants'], [{'id': 'baseline', 'status': 'failed', 'observed': {
                    'os_id': 'fixture', 'version_id': None, 'snapshot': {},
                    'display_protocol': 'x11', 'scales_percent': []}}])
                observed = [record for record in case['evidence'] if record['path'].endswith('/execution.json')][0]
                document = json.loads((output / 'evidence' / observed['path']).read_text())
                self.assertEqual(document['observations']['launcher_exit_code'], -11)
                stream = [record for record in case['evidence'] if record['path'].endswith('.bin')][0]
                self.assertEqual((output / 'evidence' / stream['path']).read_bytes(), b'owned fixture crash')

    def test_a_case_past_its_time_budget_fails_and_the_next_case_runs(self):
        with tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
            self.fixture(stack, lambda *args: None)
            row = {'environment': 'guest', 'installation': 'deb', 'architecture': 'amd64', 'capability': 'conversation',
                   'cases': ['slow', 'quick'], 'id': 'row', 'tier': 'supported'}
            stack.enter_context(patch.object(leaf, 'expand', return_value=[row]))
            stack.enter_context(patch.object(leaf, 'case_family', return_value='fixture_family'))
            def slow_or_quick(binding, capability, case, root):
                if case == 'slow':
                    import signal
                    signal.pause()
                return {'id': case, 'status': 'passed', 'evidence': [retain(binding, capability, case, root, 'passed', {})['evidence'][0]]}
            family = SimpleNamespace(execute=slow_or_quick, TIME_BUDGET_SECONDS=1)
            stack.enter_context(patch.dict(sys.modules, {leaf.__package__.rpartition('.')[0] + '.installed_cases.fixture_family': family}))
            stack.enter_context(patch.object(leaf.importlib.util, 'find_spec', return_value=object()))
            stack.enter_context(patch.object(leaf.evidence, 'retained_file', return_value=None))
            output = Path(directory) / 'leaf'
            cases = self.invoke(output)['results'][0]['cases']
            self.assertEqual([(case['id'], case['status']) for case in cases], [('slow', 'failed'), ('quick', 'passed')])
            record = json.loads((output / 'evidence' / cases[0]['evidence'][0]['path']).read_text())
            self.assertEqual(record['observations'], {'reason': 'case-time-budget-exceeded', 'budget_seconds': 1})

    def test_the_budget_timer_is_cleared_after_each_case(self):
        self.assertEqual(leaf.within_budget(1, lambda: 'done'), 'done')
        self.assertEqual(leaf.signal.getitimer(leaf.signal.ITIMER_REAL), (0.0, 0.0))

    def test_failed_installation_never_binds_a_missing_or_partially_installed_payload(self):
        with tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
            binder = self.fixture(stack, lambda *args: {'status': 'failed'})
            with self.assertRaises(ValueError):
                self.invoke(Path(directory) / 'leaf')
            binder.assert_not_called()

    def test_invalid_family_inputs_are_refused_before_creating_effect_output(self):
        with tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
            self.fixture(stack, lambda *args: self.fail('invalid inputs reached installer'))
            output = Path(directory) / 'leaf'
            with self.assertRaises(ValueError):
                self.invoke(output, case_inputs={'arbitrary_commands': {}})
            self.assertFalse(output.exists())

    def test_first_launch_runs_immediately_after_binding_before_environment_and_cases(self):
        from linux_release.installed_cases import desktop
        events = []
        with tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
            def prepare(*args):
                events.append('install')
                return {'status': 'passed'}
            binder = self.fixture(stack, prepare)
            original_binding = binder.return_value
            binder.side_effect = lambda *args: events.append('bind') or original_binding
            def first(binding, root):
                events.append('first-launch')
                self.assertEqual(binding['execution_nonce'], 'c' * 32)
                return {'status': 'passed'}
            stack.enter_context(patch.object(desktop, 'prepare_first_launch', side_effect=first))
            stack.enter_context(patch.object(leaf, 'collect', side_effect=lambda *args:
                events.append('environment') or ({'OS': 'fixture'}, {'session': {'Type': 'x11'}, 'os_release': {'ID': 'fixture'}})))
            def case(binding, capability, case, root):
                events.append('case')
                return retain(binding, capability, case, root, 'unverified', {'fixture': True})
            stack.enter_context(patch.object(leaf, 'execute_case', side_effect=case))
            self.invoke(Path(directory) / 'leaf')
        self.assertEqual(events, ['install', 'bind', 'first-launch', 'environment', 'case'])

    def test_controlled_interruption_preserves_completed_receipts_and_marks_later_cases_unverified(self):
        for kind in ('attribute', 'sigterm', 'keyboard'):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
                self.fixture(stack, lambda *args: None)
                rows = [
                    {'environment': 'guest', 'installation': 'deb', 'architecture': 'amd64', 'capability': 'conversation',
                     'cases': ['completed-case', 'interrupted-case', 'skipped-in-row'], 'id': 'row-1', 'tier': 'supported'},
                    {'environment': 'guest', 'installation': 'deb', 'architecture': 'amd64', 'capability': 'processes',
                     'cases': ['never-ran'], 'id': 'row-2', 'tier': 'supported'},
                ]
                stack.enter_context(patch.object(leaf, 'expand', return_value=rows))
                def run_case(binding, capability, case, root):
                    if case == 'completed-case':
                        return retain(binding, capability, case, root, 'passed', {'preserved': True})
                    if case == 'interrupted-case':
                        if kind == 'attribute':
                            retain(binding, capability, case, root, 'unverified', {'partial': True})
                            raise AttributeError("'NoneType' object has no attribute 'childCount'")
                        if kind == 'sigterm':
                            import os, signal
                            os.kill(os.getpid(), signal.SIGTERM)
                        raise KeyboardInterrupt('operator interrupt')
                    self.fail(f'later case {case} should not execute after interruption')
                stack.enter_context(patch.object(leaf, 'execute_case', side_effect=run_case))
                output = Path(directory) / 'leaf'
                if kind == 'keyboard':
                    with self.assertRaises(KeyboardInterrupt):
                        self.invoke(output)
                    campaign = json.loads((output / 'campaign.json').read_text())
                else:
                    campaign = self.invoke(output)
                self.assertTrue((output / 'execution.json').is_file())
                row1, row2 = campaign['results']
                self.assertEqual(row1['status'], 'failed')
                self.assertEqual([(c['id'], c['status']) for c in row1['cases']],
                                 [('completed-case', 'passed'), ('interrupted-case', 'failed'), ('skipped-in-row', 'unverified')])
                self.assertEqual(row2['status'], 'unverified')
                self.assertEqual([(c['id'], c['status']) for c in row2['cases']], [('never-ran', 'unverified')])
                completed_doc = json.loads((output / 'evidence/conversation/completed-case/execution.json').read_text())
                self.assertEqual(completed_doc['observations'], {'preserved': True})
                later_doc = json.loads((output / 'evidence/processes/never-ran/execution.json').read_text())
                self.assertEqual(later_doc['observations'], {'reason': 'campaign-interrupted-before-case',
                                                             'interrupted_by': 'conversation/interrupted-case'})
