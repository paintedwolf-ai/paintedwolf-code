"""The parallel index, search and scan workload runs through the desktop UI and is judged against declared ceilings."""
from pathlib import Path
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import performance
from linux_release.installed_cases.parallel import gui as parallel_gui, workload as parallel_workload
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

SETTLED = {
    'index_stores': [{'complete': True, 'files': 2000, 'faults': 0, 'frontier': 0}],
    'index_count_mounts': 1, 'search_rows': [1] * 5, 'search_row_mounts': [1] * 5,
    'scan_ledger': {'assessments': [{'target_kind': 'full', 'complete': True, 'required_scanners': ['a', 'b']}],
                    'scans': [{'scanner_id': 'a', 'status': 'complete', 'attempt': 1, 'replaced': False},
                              {'scanner_id': 'b', 'status': 'complete', 'attempt': 1, 'replaced': False}]},
}
ONE_SEARCH = {'api_requests': {'search': 1}, 'search': {'queries': 1}, 'search_queries_by_budget': {'interactive': 1}}
COUNTED = {**SETTLED, 'engine_work': {
    'root_id': 'root-1', 'searches': [ONE_SEARCH] * 5, 'search_opening': {'search_queries_by_budget': {'interactive': 1}},
    'since_start': {'startup_tasks': {'boot-recovery': 1}, 'search_queries_by_budget': {'interactive': 6}},
    'finished': {'counters': {'broker_released': {}}, 'gauges': {'broker_capacity': {'cpu': 2}, 'declared_waits': {}}},
    'workload': {'catalog_walks_started': {'root-1': 1}, 'catalog_walks_completed': {'root-1': 1},
                 'catalog_walks_full': {'root-1': 1}, 'api_requests': {'getProjectSourceIndex': 3}}}}


def snapshot(sequence, **counters):
    return {'sequence': sequence, 'goroutines': 9, 'counters': {'runtime': {}, **counters}, 'gauges': {}}


class Clock:
    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now = round(self.now + seconds, 6)


class FakeDesktop:
    """A desktop whose index, search results and scan state advance with the clock."""

    def __init__(self, clock, index_at=1.0, scan_at=20.0, search_delay=0.5, never=()):
        self.clock, self.index_at, self.scan_at, self.search_delay, self.never = clock, index_at, scan_at, search_delay, never
        self.view, self.actions, self.query, self.filled_at, self.scan_requested = None, [], None, None, None
        self.opened = None

    def press(self, name):
        self.actions.append(name)
        if name == 'Run full scan':
            self.scan_requested = self.clock()
        elif name in ('Files', 'Search', 'Security scanners'):
            self.view = name
        elif name.startswith('File ') and self.query:
            self.opened = self.query.split()[-1]

    def fill_search(self, text):
        self.actions.append(text)
        self.query, self.filled_at = text, self.clock()
        self.opened = None

    def labels(self):
        if self.view == 'Security scanners':
            finished = 'scan' not in self.never and self.clock() - self.scan_requested >= self.scan_at
            return ['Full scan finished' if finished else 'Full scan · 1 of 3 done']
        return [self.opened] if self.opened else []

    def outline(self):
        return [['AXWindow', self.view or '']]

    def identities(self, name, match):
        self.samples = getattr(self, 'samples', 0) + 1
        labels = [label for label in self.labels_within(name) if match(label)]
        # A remounting surface hands out a new accessible object on every sample.
        return {f'{name}/{label}/{self.samples if "remount" in self.never else 0}' for label in labels}

    def rows_within(self, name):
        return sum(1 for label in self.labels_within(name) if label.startswith('File '))

    def items_within(self, name):
        if name == 'Search results' and self.view == 'Search' and self.query and 'search' not in self.never:
            if self.clock() - self.filled_at >= self.search_delay:
                folder, wanted = self.query.split()[-1].split('/', 1)
                return [[f'File {wanted}x 1d ago', folder], [f'File {wanted} 2d ago', folder]]
        return []

    def labels_within(self, name):
        if name == 'Stage' and self.view == 'Security scanners' and 'scan' not in self.never:
            if self.clock() - self.scan_requested >= self.scan_at + 5:
                return ['No findings reported', 'The last full scan finished just now and reported nothing.']
        if name == 'Project root details' and self.view == 'Files':
            return ['Files', '2,000 indexed' if 'index' not in self.never and self.clock() >= self.index_at else 'Indexing…']
        if name == 'Search results' and self.view == 'Search' and not self.query and 'opening' not in self.never:
            # The view's own opening project search.
            return ['fixture', 'def function_0_0_0(value):']
        if name == 'Search results' and self.view == 'Search' and self.query and 'search' not in self.never:
            if self.clock() - self.filled_at >= self.search_delay:
                # The result row as AT-SPI names it, beside a longer name that must not match.
                wanted = self.query.split()[-1].split('/')[-1]
                return ['fixture', '1', f'File {wanted}x 1d ago', f'File {wanted} 2d ago']
        return []


class WorkloadTests(unittest.TestCase):
    def run_workload(self, **kwargs):
        clock = Clock()
        desktop = FakeDesktop(clock, **kwargs)
        return parallel_workload.measure(desktop, clock=clock, sleep=clock.sleep), desktop

    def test_scan_runs_while_the_index_count_and_five_path_searches_are_observed(self):
        result, desktop = self.run_workload()
        self.assertEqual(result['errors'], [])
        self.assertEqual(desktop.actions[:3], ['Security scanners', 'Run full scan', 'Files'])
        self.assertEqual(desktop.actions[3:5], ['Search', 'kind:file module_17/file_23.py'])
        self.assertEqual(desktop.actions[-1], 'Security scanners')
        self.assertAlmostEqual(result['index_ready_ms'], 1000.0)
        self.assertEqual([round(value) for value in result['search_result_ms']], [500] * 5)
        self.assertAlmostEqual(result['scan_complete_ms'], 20000.0)
        self.assertEqual(parallel_workload.summary(result),
                         {'index_ready_ms': 1000.0, 'search_result_ms': 500.0, 'scan_complete_ms': 20000.0})

    def test_settled_states_are_sampled_for_remounts_and_rows(self):
        result, _ = self.run_workload()
        self.assertEqual(result['index_count_mounts'], 1)
        self.assertEqual(result['search_rows'], [2] * 5)
        self.assertEqual(result['search_row_mounts'], [1] * 5)
        remounting, _ = self.run_workload(never=('remount',))
        self.assertEqual(remounting['search_row_mounts'], [parallel_workload.SETTLE_POLLS] * 5)

    def test_each_search_keeps_the_work_snapshots_read_around_it(self):
        clock, reads = Clock(), iter(range(100))
        desktop = FakeDesktop(clock)
        result = parallel_workload.measure(desktop, clock=clock, sleep=clock.sleep, work=lambda: next(reads))
        self.assertEqual(result['search_opening_snapshots'], [0, 1])
        self.assertEqual(result['search_snapshots'], [[2, 3], [4, 5], [6, 7], [8, 9], [10, 11]])
        other = Clock()
        unopened = parallel_workload.measure(FakeDesktop(other, never=('opening',)), clock=other, sleep=other.sleep)
        self.assertEqual(unopened['errors'], ['search-view-opening-not-shown'])
        self.assertNotIn('search_snapshots', self.run_workload()[0])

    def test_a_surface_without_identities_reports_no_mount_counts(self):
        clock = Clock()
        desktop = FakeDesktop(clock)
        plain = MagicMock(wraps=desktop, spec=['press', 'fill_search', 'labels', 'labels_within', 'outline'])
        result = parallel_workload.measure(plain, clock=clock, sleep=clock.sleep)
        self.assertEqual((result['index_count_mounts'], result['search_rows'], result['search_row_mounts']),
                         (None, [None] * 5, [None] * 5))

    def test_a_pass_seen_only_after_it_settled_is_timed_when_observed(self):
        clock = Clock()
        desktop = FakeDesktop(clock)
        desktop.labels = lambda: []
        result = parallel_workload.measure(desktop, clock=clock, sleep=clock.sleep)
        self.assertEqual(result['errors'], [])
        self.assertAlmostEqual(result['scan_complete_ms'], 25000.0)
        self.assertFalse(parallel_workload.scan_finished('Full scan · 2 of 3 done'))

    def test_a_step_that_never_shows_stops_the_workload_with_its_error(self):
        for missing, error in (('index', 'index-count-not-shown'),
                               ('search', 'search-result-not-shown:module_17/file_23.py'),
                               ('scan', 'full-scan-not-finished')):
            with self.subTest(missing=missing):
                result, _ = self.run_workload(never=(missing,))
                self.assertEqual(result['errors'], [error])
                self.assertEqual(result['outline'][0][0], 'AXWindow')
                self.assertIsNone(parallel_workload.summary(result)[{'index': 'index_ready_ms', 'search': 'search_result_ms',
                                                                     'scan': 'scan_complete_ms'}[missing]])

    def test_the_index_count_accepts_locale_grouping_only(self):
        for label in ('2,000 indexed', '2000 indexed', '2 000 indexed', '2.000 indexed'):
            self.assertRegex(label, parallel_workload.INDEXED)
        for label in ('1,999 indexed', '20,000 indexed', 'Indexing…'):
            self.assertNotRegex(label, parallel_workload.INDEXED)

    def test_fixture_is_deterministic(self):
        with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
            digest = parallel_workload.write_fixture(Path(first) / 'f')
            self.assertEqual(digest, parallel_workload.write_fixture(Path(second) / 'f'))
            self.assertEqual(len(list((Path(first) / 'f').rglob('*.py'))), 2000)


class Node:
    def __init__(self, name='', text='', showing=True, children=()):
        self.name, self.text, self.showing, self.children = name, text, showing, list(children)

    def getRoleName(self):
        return 'panel'

    def getState(self):
        state = MagicMock()
        state.contains.side_effect = lambda value: self.showing
        return state

    @property
    def childCount(self):
        return len(self.children)

    def __getitem__(self, index):
        return self.children[index]

    def queryText(self):
        if not self.text:
            raise NotImplementedError
        text = MagicMock(characterCount=len(self.text))
        text.getText.side_effect = lambda start, end: self.text[start:end]
        return text


class AtspiSurfaceTests(unittest.TestCase):
    def surface(self, window):
        ui = MagicMock()
        ui.windows.return_value = [({'pid': 1}, window)]
        return parallel_gui.AtspiSurface(ui)

    def test_labels_come_from_showing_nodes_even_under_a_hidden_wrapper(self):
        results = Node('Search results', children=[Node(text='file_23.py'), Node(text='module_17', showing=False)])
        wrapper = Node(showing=False, children=[Node('Full scan finished'), results])
        window = Node('Painted Wolf Code', children=[wrapper, Node(text='2,000 indexed')])
        surface = self.surface(window)
        self.assertEqual(surface.labels(), ['Painted Wolf Code', 'Full scan finished', 'Search results'])
        self.assertEqual(surface.labels_within('Search results'), ['file_23.py'])
        self.assertEqual(surface.labels_within('Project root details'), [])
        self.assertEqual(surface.outline()[:4], [['panel', 'Painted Wolf Code', 'Painted Wolf Code', 'showing'],
                                                 ['panel', '', '', 'hidden'],
                                                 ['panel', 'Full scan finished', 'Full scan finished', 'showing'],
                                                 ['panel', 'Search results', 'Search results', 'showing']])
        self.assertEqual(surface.outline()[5], ['panel', '', 'module_17', 'hidden'])

    def test_a_child_removed_during_a_read_is_skipped(self):
        class Shrinking(Node):
            def __getitem__(self, index):
                if index:
                    raise IndexError
                return self.children[index]
        window = Shrinking('Painted Wolf Code', children=[Node('Search results'), Node('Gone')])
        surface = self.surface(window)
        self.assertEqual(surface.labels(), ['Painted Wolf Code', 'Search results'])
        self.assertEqual([row[1] for row in surface.outline()], ['Painted Wolf Code', 'Search results'])

    def test_search_types_into_the_query_combo_box(self):
        surface = self.surface(Node('w'))
        surface.fill_search('kind:file module_1/file_2.py')
        surface.ui.fill.assert_called_once_with(surface.ui.api.ROLE_COMBO_BOX, 'Search query',
                                                'kind:file module_1/file_2.py', prefer_keyboard=True, paste=True)

    def test_an_editable_combo_box_accepts_keyboard_entry_and_a_read_only_one_does_not(self):
        from types import SimpleNamespace
        from linux_release.installed_cases import desktop_ui
        api = SimpleNamespace(ROLE_ENTRY=79, ROLE_COMBO_BOX=11, ROLE_PASSWORD_TEXT=40, STATE_EDITABLE=7, STATE_READ_ONLY=8)
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.api = api
        for editable, outcome in ((True, None), (False, CaseUnavailable)):
            node = MagicMock()
            node.getState.return_value.contains.side_effect = lambda state, editable=editable: (
                editable if state == api.STATE_EDITABLE else False)
            with self.subTest(editable=editable), \
                    patch.object(ui, '_find_owned', return_value=({'pid': 1}, node)), \
                    patch.object(ui, '_fill_via_keyboard_fallback', return_value=None) as typed:
                if outcome is None:
                    ui.fill(11, 'Search query', 'kind:file a', prefer_keyboard=True)
                    self.assertEqual(typed.call_args.args[:2], (node, 'kind:file a'))
                else:
                    with self.assertRaises(outcome):
                        ui.fill(11, 'Search query', 'kind:file a', prefer_keyboard=True)
                    typed.assert_not_called()

    def test_a_refused_search_entry_records_the_focused_nodes(self):
        window = Node('Painted Wolf Code', children=[Node('Field suggestions', children=[Node('kind:')])])
        surface = self.surface(window)
        surface.ui.fill.side_effect = CaseUnavailable('normal-native-editable-action-unavailable')
        with self.assertRaises(CaseUnavailable) as raised:
            surface.fill_search('kind:file module_1/file_2.py')
        self.assertEqual(raised.exception.observations['focused'][-1], ['panel', 'kind:'])

    def test_keyboard_entry_waits_for_focus_to_return_between_keys(self):
        from types import SimpleNamespace
        from linux_release.installed_cases import desktop_ui
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.api, ui.app = SimpleNamespace(STATE_FOCUSED=12), MagicMock()
        node = MagicMock()
        for samples, outcome in (([True, True, False, False, True, True], None),
                                 ([True, True, False, False, False, False], 'focus-lost-before-key')):
            clock = iter(range(1000))
            sent = []
            with self.subTest(samples=samples), \
                    patch.object(desktop_ui.shutil, 'which', return_value='/usr/bin/xdotool'), \
                    patch.object(desktop_ui.time, 'monotonic', side_effect=lambda: next(clock) * 0.5), \
                    patch.object(desktop_ui.time, 'sleep'), \
                    patch.object(ui, '_x11_session_env', return_value={'DISPLAY': ':0'}), \
                    patch.object(ui, '_activate_x11_window_with_reason', return_value=('0x1', None)), \
                    patch.object(ui, '_x11_window_is_owned_active', return_value=True), \
                    patch.object(ui, '_entry_has_focus', side_effect=samples + [True] * 8), \
                    patch.object(desktop_ui.subprocess, 'run',
                                 side_effect=lambda cmd, **_: sent.append(cmd[1:3]) or MagicMock(returncode=0)):
                error = ui._fill_via_keyboard_fallback(node, 'kind:file a', role=11, name='Search query',
                                                       identity={'pid': 5}, require_showing=True, dialog_name=None)
                self.assertEqual(error, outcome)
                self.assertEqual(sent, [['key', '--clearmodifiers'], ['key', '--clearmodifiers'],
                                        ['type', '--clearmodifiers']] if outcome is None
                                 else [['key', '--clearmodifiers']])

    def test_a_pasted_query_replaces_the_selection_in_one_input(self):
        from types import SimpleNamespace
        from linux_release.installed_cases import desktop_clipboard, desktop_ui
        ui = desktop_ui.DesktopUI.__new__(desktop_ui.DesktopUI)
        ui.api, ui.app = SimpleNamespace(STATE_FOCUSED=12), MagicMock()
        sent, staged = [], []
        with patch.object(desktop_ui.shutil, 'which', side_effect=lambda tool: f'/usr/bin/{tool}'), \
                patch.object(ui, '_x11_session_env', return_value={'DISPLAY': ':0'}), \
                patch.object(ui, '_activate_x11_window_with_reason', return_value=('0x1', None)), \
                patch.object(ui, '_x11_window_is_owned_active', return_value=True), \
                patch.object(ui, '_entry_has_focus', return_value=True), \
                patch.object(desktop_clipboard, '_set_x11_clipboard', side_effect=lambda text, *_: staged.append(text)), \
                patch.object(desktop_ui.subprocess, 'run',
                             side_effect=lambda cmd, **_: sent.append(cmd[1:]) or MagicMock(returncode=0)):
            error = ui._fill_via_keyboard_fallback(MagicMock(), 'kind:file a', role=11, name='Search query',
                                                   identity={'pid': 5}, require_showing=True, dialog_name=None,
                                                   paste=True)
        self.assertIsNone(error)
        self.assertEqual(staged, ['kind:file a'])
        self.assertEqual(sent, [['key', '--clearmodifiers', 'ctrl+a'], ['key', '--clearmodifiers', 'ctrl+v']])
        with patch.object(desktop_ui.shutil, 'which', side_effect=lambda tool: None if tool == 'xclip' else tool):
            self.assertEqual(ui._fill_via_keyboard_fallback(MagicMock(), 'x', role=11, name='Search query',
                                                            identity={'pid': 5}, require_showing=True,
                                                            dialog_name=None, paste=True), 'xclip-unavailable')

class InstalledParallelTests(unittest.TestCase):
    def drive(self, opened=None, registered=True, result=None, snapshots=None):
        app = MagicMock()
        app.__enter__.return_value = app
        app.binding = {'artifact': {}}
        app.observations = {'session': {}}
        opened = opened or {'exit_code': 0, 'timed_out': False, 'output_limit': False}
        result = result or {'index_ready_ms': 900.0, 'search_result_ms': [400.0] * 5, 'scan_complete_ms': 21000.0,
                            'errors': []}
        with patch.object(parallel_gui, 'InstalledApp', return_value=app), \
                patch.object(parallel_gui, 'interactive_window', return_value={'window': 'main'}), \
                patch.object(parallel_gui, 'DesktopUI'), \
                patch.object(parallel_gui, 'dismiss_first_run_gate', return_value=['Continue']), \
                patch.object(parallel_gui, 'run', return_value=opened) as cli, \
                patch.object(parallel_gui, 'project_for_owned_root',
                             return_value={'project_id': 'p', 'root_id': 'root-1'} if registered else None), \
                patch.object(parallel_gui.engine_work, 'enable_snapshot', return_value=Path('/profile/settings.yaml')), \
                patch.object(parallel_gui.engine_work, 'disable_snapshot') as disable, \
                patch.object(parallel_gui.engine_work, 'read',
                             side_effect=snapshots or CaseUnavailable('installed engine does not keep its work snapshot')), \
                patch.object(parallel_gui.time, 'monotonic', side_effect=[0.0] + [100.0] * 10), \
                patch.object(parallel_gui.time, 'sleep'), \
                patch.object(parallel_workload, 'measure', return_value=result), \
                patch.object(parallel_gui, 'scan_ledger', return_value={'assessments': [], 'scans': []}) as ledger, \
                patch.object(parallel_gui.analogs, 'index_stores', return_value=[]):
            facts = parallel_gui.parallel_samples_gui({'artifact': {}})
        self.ledger, self.disable = ledger, disable
        return facts, app, cli

    def test_the_installed_cli_opens_the_fixture_and_the_app_is_stopped(self):
        facts, app, cli = self.drive()
        self.assertEqual(cli.call_args.args[1:3], ('pw', ['open', cli.call_args.args[2][1]]))
        self.assertTrue(cli.call_args.args[2][1].endswith('/fixture'))
        self.assertEqual(facts['summary'], {'index_ready_ms': 900.0, 'search_result_ms': 400.0, 'scan_complete_ms': 21000.0})
        self.assertEqual(facts['onboarding'], ['Continue'])
        self.assertEqual((facts['scan_ledger'], facts['index_stores']), ({'assessments': [], 'scans': []}, []))
        self.assertTrue(str(self.ledger.call_args.args[1]).endswith('/fixture'))
        app.stop.assert_called_once_with()
        self.disable.assert_called_once_with(Path('/profile/settings.yaml'))
        self.assertEqual(facts['engine_work_unread'], 'installed engine does not keep its work snapshot')
        self.assertNotIn('engine_work', facts)

    def test_engine_work_is_counted_from_project_open_to_scan_finished(self):
        searched = [[snapshot(3), snapshot(4, api_requests={'search': 1})]] * 5
        result = {'index_ready_ms': 900.0, 'search_result_ms': [400.0] * 5, 'scan_complete_ms': 21000.0,
                  'errors': [], 'search_snapshots': searched,
                  'search_opening_snapshots': [snapshot(2), snapshot(3, api_requests={'search': 2})]}
        opened = snapshot(2, startup_tasks={'boot-recovery': 1})
        finished = snapshot(9, startup_tasks={'boot-recovery': 1}, catalog_walks_started={'root-1': 1})
        facts, _, _ = self.drive(result=result, snapshots=[opened, finished])
        work = facts['engine_work']
        self.assertEqual((work['root_id'], work['workload']['catalog_walks_started']), ('root-1', {'root-1': 1}))
        self.assertEqual([searched['api_requests'] for searched in work['searches']], [{'search': 1}] * 5)
        self.assertEqual(work['since_start']['startup_tasks'], {'boot-recovery': 1})
        self.assertNotIn('search_snapshots', facts)
        self.assertEqual(work['search_opening']['api_requests'], {'search': 2})

    def test_a_refused_open_fails_and_an_unregistered_project_is_unavailable(self):
        with self.assertRaises(CaseFailed):
            self.drive(opened={'exit_code': 1, 'timed_out': False, 'output_limit': False})
        with self.assertRaises(CaseUnavailable):
            self.drive(registered=False)


class WorkflowCaseTests(unittest.TestCase):
    def compose(self, parallel):
        gui = {'failures': [], 'remaining_requirements': ['Bialy-quality-parity', 'parallel-index-search-scan']}
        with patch.object(performance, 'workflow_samples_gui', return_value=(gui, {'s': b''})), \
                patch.object(performance, 'parallel_samples_gui', side_effect=[parallel]):
            return performance.workflow_and_parallel_samples({})

    def test_times_are_evidence_and_unread_analogs_leave_the_run_unverified(self):
        summary = {'index_ready_ms': 2500.0, 'search_result_ms': 700.0, 'scan_complete_ms': None}
        facts, streams = self.compose({'summary': summary, 'errors': ['full-scan-not-finished']})
        self.assertEqual(streams, {'s': b''})
        self.assertEqual([item['metric'] for item in facts['failures']], ['parallel.completion'])
        self.assertEqual(facts['remaining_requirements'][0], 'Bialy-quality-parity')
        self.assertNotIn('parallel-index-search-scan', facts['remaining_requirements'])
        self.assertIn('parallel-analog-unread:scan_ledger', facts['remaining_requirements'])
        self.assertEqual(facts['parallel_index_search_scan']['summary'], summary)

    def test_counted_analogs_alone_judge_the_run_however_long_it_took(self):
        summary = {'index_ready_ms': 9000.0, 'search_result_ms': 9000.0, 'scan_complete_ms': 90000.0}
        facts, _ = self.compose({'summary': summary, 'errors': [], **COUNTED})
        self.assertEqual(facts['failures'], [])
        self.assertEqual(facts['remaining_requirements'], ['Bialy-quality-parity'])

    def test_an_analog_fails_the_case(self):
        summary = {'index_ready_ms': 1500.0, 'search_result_ms': 900.0, 'scan_complete_ms': 23000.0}
        facts, _ = self.compose({'summary': summary, 'errors': [], **SETTLED, 'search_row_mounts': [1, 2, 1, 1, 1]})
        self.assertEqual(facts['failures'], [{'analog': 'search.result-remounted', 'query': 1, 'mounts': 2}])

    def test_an_unavailable_desktop_keeps_the_workflow_results_and_the_requirement(self):
        facts, _ = self.compose(CaseUnavailable('normal-native-control-is-missing-or-ambiguous'))
        self.assertEqual(facts['parallel_index_search_scan']['unavailable'], 'normal-native-control-is-missing-or-ambiguous')
        self.assertIn('parallel-index-search-scan', facts['remaining_requirements'])
        self.assertEqual(facts['failures'], [])


class MacReferenceTests(unittest.TestCase):
    def test_helper_commands_target_the_owned_process(self):
        surface = parallel_workload.MacSurface(Path('/h/macos_ax'), 42)
        outputs = {'snapshot': '[["AXButton", "Files"], ["AXStaticText", "2,000 indexed"]]', 'within': '["file_23.py"]'}
        calls = []

        def helper(argv, **kwargs):
            calls.append(argv)
            if argv[1] == 'press' and len(calls) == 1:
                raise parallel_workload.subprocess.CalledProcessError(2, argv)
            return MagicMock(stdout=outputs.get(argv[1], ''))
        with patch.object(parallel_workload.subprocess, 'run', side_effect=helper), \
                patch.object(parallel_workload.time, 'sleep'):
            surface.press('Files')
            surface.fill_search('kind:file module_1/file_2.py')
            self.assertEqual(surface.labels(), ['Files', '2,000 indexed'])
            self.assertEqual(surface.labels_within('Search results'), ['file_23.py'])
            self.assertEqual(surface.outline(), [['AXButton', 'Files'], ['AXStaticText', '2,000 indexed']])
        self.assertEqual(calls[:3], [['/h/macos_ax', 'press', '42', 'AXButton', 'Files']] * 2
                         + [['/h/macos_ax', 'fill', '42', 'AXComboBox', 'Search query', 'kind:file module_1/file_2.py']])

    def test_reference_run_uses_a_scratch_profile_and_stops_the_app(self):
        record, launched, commands, press, app = self.reference()
        home = Path(launched[0]['HOME'])
        self.assertEqual(launched[0]['LYCAON_CONFIG_DIR'], str(home / '.config/paintedwolf'))
        self.assertNotEqual(home, Path.home())
        self.assertFalse(home.exists())
        self.assertEqual([call.args[0] for call in press.call_args_list], ['Files and chat', 'Continue', 'Get started'])
        self.assertEqual(commands[0][1:], ['open', str(home.parent / 'fixture')])
        app.terminate.assert_called_once_with()
        self.assertEqual(record['summary']['search_result_ms'], 1.0)

    def test_an_unsettled_shell_or_refused_open_stops_the_reference_run(self):
        for settled, code in ((None, 0), (1.0, 1)):
            with self.subTest(settled=settled, code=code), self.assertRaises(SystemExit):
                self.reference(settled=settled, open_code=code)

    def reference(self, settled=1.0, open_code=0):
        launched, commands = [], []
        app = MagicMock(pid=7)

        def popen(argv, env, **kwargs):
            launched.append(env)
            return app

        def helper(argv, env=None, **kwargs):
            commands.append(argv)
            return MagicMock(returncode=open_code, stdout='', stderr='')
        result = {'index_ready_ms': 1.0, 'search_result_ms': [1.0] * 5, 'scan_complete_ms': 2.0, 'errors': []}
        with tempfile.TemporaryDirectory() as directory, \
                patch('sys.argv', ['parallel_workload', '--app', '/a/P.app', '--helper', '/h/ax', '--output', f'{directory}/out.json']), \
                patch.object(parallel_workload.subprocess, 'Popen', side_effect=popen), \
                patch.object(parallel_workload.subprocess, 'run', side_effect=helper), \
                patch.object(parallel_workload.MacSurface, 'press') as press, \
                patch.object(parallel_workload, 'until_shown', return_value=settled), \
                patch.object(parallel_workload, 'measure', return_value=result):
            parallel_workload.main()
            record = parallel_workload.json.loads(Path(directory, 'out.json').read_text())
        return record, launched, commands, press, app

    def test_until_shown_polls_for_a_label(self):
        surface = MagicMock()
        surface.labels.side_effect = [[], ['Open a folder…']]
        with patch.object(parallel_workload.time, 'sleep'):
            self.assertIsNotNone(parallel_workload.until_shown(surface, 'Open a folder…'))
        surface.labels.side_effect = None
        surface.labels.return_value = []
        with patch.object(parallel_workload.time, 'monotonic', side_effect=[0.0, 0.0, 200.0]), \
                patch.object(parallel_workload.time, 'sleep'):
            self.assertIsNone(parallel_workload.until_shown(surface, 'Open a folder…'))

    def test_atspi_surface_items_within_groups_labels_per_list_item(self):
        class Node:
            def __init__(self, role, name, children=(), showing=True):
                self._role = role
                self.name = name
                self._children = list(children)
                self._showing = showing
                self.childCount = len(self._children)

            def getRoleName(self):
                return self._role

            def getState(self):
                return MagicMock(contains=lambda _state: self._showing)

            def __getitem__(self, idx):
                return self._children[idx]

        row1 = Node('list item', 'File file_23.py 2d ago', [Node('static', 'module_17')])
        header = Node('heading', 'fixture')
        empty_item = Node('list item', '')
        container = Node('list', 'Search results', [header, row1, empty_item])
        window = Node('frame', 'Den', [container])
        ui = MagicMock()
        ui.api.STATE_SHOWING = 1
        ui.windows.return_value = [(0, window)]
        surface = parallel_gui.AtspiSurface(ui)
        self.assertEqual(surface.items_within('Missing container'), [])
        self.assertEqual(surface.items_within('Search results'), [['File file_23.py 2d ago', 'module_17']])


if __name__ == '__main__':
    unittest.main()
