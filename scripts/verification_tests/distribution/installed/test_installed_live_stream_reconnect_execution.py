"""The reconnect receipt requires a new visible delta before the provider finishes."""
from pathlib import Path
import json
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import conversation_reconnect as reconnect


class LiveStreamReconnectTests(unittest.TestCase):
    def test_stream_holds_the_completion_until_both_observations(self):
        choice = {'message': {'role': 'assistant', 'content': 'final'}, 'finish_reason': 'stop'}
        provider = reconnect.ReconnectProvider()
        self.assertTrue(provider.gui_purpose)
        stream = provider.stream_choices(choice)
        self.assertEqual(next(stream)['delta']['content'], provider.before)
        self.assertFalse(provider.first_flushed.is_set())
        provider.reconnected.set()
        self.assertEqual(next(stream)['delta']['content'], provider.after)
        self.assertTrue(provider.first_flushed.is_set())
        self.assertFalse(provider.second_flushed.is_set())
        provider.observed.set()
        self.assertEqual(next(stream)['finish_reason'], 'stop')
        self.assertTrue(provider.second_flushed.is_set())
        self.assertIsNone(next(stream, None))
        for first_gate, emitted in [(False, 1), (True, 2)]:
            provider.reconnected = MagicMock()
            provider.reconnected.wait.return_value = first_gate
            provider.observed = MagicMock()
            provider.observed.wait.return_value = False
            result = list(provider.stream_choices(choice))
            self.assertEqual(len(result), emitted)
            self.assertTrue(all(x['finish_reason'] is None for x in result))
        tool = {'message': {'role': 'assistant', 'tool_calls': [{'id': 'abc'}]}, 'finish_reason': 'tool_calls'}
        self.assertEqual(next(provider.stream_choices(tool))['delta']['tool_calls'][0]['index'], 0)

    def test_project_and_marker_are_verified_in_an_owned_visible_window(self):
        ui = MagicMock()
        api = SimpleNamespace(ROLE_FRAME=1, ROLE_PARAGRAPH=2, ROLE_STATIC=3, ROLE_LABEL=4, ROLE_TEXT=5, ROLE_PUSH_BUTTON=6,
                              STATE_SHOWING=7, STATE_DEFUNCT=8)
        ui.api = api
        window = MagicMock()
        window.getRole.return_value = api.ROLE_FRAME
        ui.windows.return_value = [('owned', window)]
        reconnect.current_project(ui, Path('project'))
        ui.find.assert_called_once_with(ui.api.ROLE_PUSH_BUTTON,
                                        'Switch project — project')
        ui.windows.return_value = [('owned', window), ('owned', window)]
        with self.assertRaises(reconnect.CaseUnavailable):
            reconnect.current_project(ui, Path('project'))
        ui.windows.return_value = [('owned', window)]
    def test_exact_body_free_stream_route_must_span_the_native_switch(self):
        record = {'method': 'GET', 'path': '/v1/sessions/example/stream', 'stream': True, 'status': 200,
                  'started_at': '1970-01-01T00:00:08Z', 'ts': '1970-01-01T00:00:12Z'}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'http-requests.jsonl'
            self.assertEqual(reconnect.closed_streams(path, 'example', 7, 10),[])
            rows = [record, {**record, 'stream': False}, {**record, 'path': '/v1/sessions/other/stream'}]
            path.write_text(''.join(json.dumps(row)+'\n' for row in rows)+'{')
            self.assertEqual(reconnect.wait_closed_stream(path, 'example', 7, 10),
                             {'started_at':8.0,'finished_at':12.0,'duration_us':4_000_000})
            self.assertEqual(reconnect.closed_streams(path, 'example', 9, 10),[])
            self.assertEqual(reconnect.closed_streams(path, 'example', 7, 13),[])
            path.write_text((json.dumps(record)+'\n')*2)
            with self.assertRaises(reconnect.CaseUnavailable):
                reconnect.wait_closed_stream(path, 'example', 7, 10)

    def test_only_a_verified_transient_invalidates_an_accessibility_sample(self):
        ui = MagicMock()
        frame = MagicMock()
        frame.getRole.return_value = ui.api.ROLE_FRAME
        stale = RuntimeError('renderer node was replaced')
        ui.windows.side_effect = [stale, [('owner', frame)]]
        with patch.object(reconnect, 'retry_inventory', return_value=True) as retry, patch.object(reconnect.time, 'sleep'):
            reconnect.current_project(ui, Path('owned'))
            retry.assert_called_once_with(ui.app, stale)
        ui.windows.side_effect = stale
        with patch.object(reconnect, 'retry_inventory', return_value=False):
            with self.assertRaises(RuntimeError):
                reconnect.current_project(ui, Path('owned'))

    def test_reconnect_refuses_a_different_session_or_a_settled_turn(self):
        for other_id, session_id, status, passes in [
                ('b', 's', 'busy', True), ('a', 's', 'busy', False),
                ('b', 'new', 'busy', False), ('b', 's', 'idle', False)]:
            with self.subTest(other=other_id, session=session_id, status=status):
                turn = MagicMock()
                turn.observations = {'project_id': 'a'}
                turn.session_id = 's'
                def restore():
                    turn.session_id = session_id
                turn.open_project.side_effect = restore
                other = SimpleNamespace(observations={'project_id': other_id})
                provider = reconnect.ReconnectProvider()
                provider.first_flushed.set()
                provider.second_flushed.set()
                with patch.object(reconnect, 'DesktopUI'), patch.object(reconnect, 'current_project'), \
                        patch.object(reconnect, 'wait_visible_markers', return_value={'first_marker_count': 1, 'second_marker_count': 1, 'ordered': True}), \
                        patch.object(reconnect, 'wait_closed_stream', return_value={'duration_us': 1000}) as span, patch.object(reconnect, 'GuiToolTurn') as adapter, \
                        patch.object(reconnect, 'sessions_for_project', return_value=[{'id': 's', 'status': status}]):
                    adapter.return_value.open_project.return_value = other
                    if passes:
                        row = reconnect.reconnect_during_turn(turn, provider, Path('other-project'), 1)
                        self.assertTrue(row['live_stream_reopened_before_completion'])
                        self.assertEqual(span.call_count, 2)
                        self.assertEqual(len(row['session_stream_requests']), 2)
                    else:
                        with self.assertRaises(reconnect.CaseFailed):
                            reconnect.reconnect_during_turn(turn, provider, Path('other-project'), 1)
                    self.assertTrue(provider.observed.is_set())


class ReconnectDiagnosticsTests(unittest.TestCase):
    def test_restores_an_originally_disabled_preference_on_failure(self):
        from contextlib import contextmanager
        from linux_release.installed_cases import stream_diagnostics as diagnostics
        ui, node = MagicMock(), MagicMock()
        @contextmanager
        def control(_binding):
            yield ui, node
        for initial, expected in [(True, [True]), (False, [True, False])]:
            node.getState.return_value.contains.return_value = initial
            with patch.object(diagnostics, 'preference_control', control), patch.object(diagnostics, 'set_diagnostics') as set_pref:
                with self.assertRaises(RuntimeError):
                    with diagnostics.desktop_performance_capture({}):
                        raise RuntimeError('test interruption')
                self.assertEqual([call.args[2] for call in set_pref.call_args_list], expected)

    def test_persisted_capture_state_uses_only_the_debug_slice(self):
        from linux_release.installed_cases import stream_diagnostics as diagnostics
        with tempfile.TemporaryDirectory() as directory, patch.object(diagnostics.Path, 'home', return_value=Path(directory)):
            self.assertFalse(diagnostics.saved_diagnostics())
            parent = Path(directory) / '.config/paintedwolf/app-state-v1'
            parent.mkdir(parents=True)
            path = parent / '6465627567.json'
            path.write_text(json.dumps({'key':'debug', 'value':{'fullDebugLogging':True}}))
            self.assertTrue(diagnostics.saved_diagnostics())
            path.write_text(json.dumps({'key':'another-slice', 'value':{}}))
            with self.assertRaises(diagnostics.CaseUnavailable):
                diagnostics.saved_diagnostics()


class FakeNode:
    def __init__(self, name, role, states=(), visible=True):
        self.name, self.role, self.states, self.shown = name, role, set(states), visible

    def getRole(self):
        return self.role

    def getState(self):
        return SimpleNamespace(contains=lambda state: state in self.states)


class FakeUI:
    api = SimpleNamespace(ROLE_CHECK_BOX='check', ROLE_PUSH_BUTTON='push', ROLE_PAGE_TAB='tab',
                          STATE_EXPANDED='expanded', STATE_CHECKED='checked')

    def __init__(self, nodes):
        self.nodes, self.app = list(nodes), object()

    def windows(self, _deadline):
        return [(None, 'window')]

    def descendants(self, _window, _deadline):
        return list(self.nodes)

    def visible(self, node, require_showing=True):
        return node.shown or not require_showing


def clock(*readings):
    values = iter(readings)
    return SimpleNamespace(monotonic=lambda: next(values), sleep=lambda _seconds: None)


class DiagnosticControlTests(unittest.TestCase):
    def setUp(self):
        from linux_release.installed_cases import stream_diagnostics
        self.diagnostics = stream_diagnostics

    def test_checkbox_is_found_by_opening_settings_then_diagnostics(self):
        checkbox = FakeNode('Full debug logging', 'check', visible=False)
        ui = FakeUI([FakeNode('Settings', 'push'), FakeNode('Other', 'push')])
        opened = []

        def activate(node):
            opened.append(node.name)
            ui.nodes.append(FakeNode('Diagnostics', 'tab') if node.name == 'Settings' else checkbox)
            return True
        with patch.object(self.diagnostics, 'time', clock(0, 1, 2, 3)), \
                patch.object(self.diagnostics, '_activate_control', side_effect=activate):
            self.assertIs(self.diagnostics.diagnostic_checkbox(ui), checkbox)
        self.assertEqual(opened, ['Settings', 'Diagnostics'])

    def test_an_expanded_settings_menu_is_not_toggled_closed(self):
        ui = FakeUI([FakeNode('Settings', 'push', states={'expanded'})])
        with patch.object(self.diagnostics, 'time', clock(0, 1, 2, 99)), \
                patch.object(self.diagnostics, '_activate_control') as activate:
            with self.assertRaisesRegex(self.diagnostics.CaseUnavailable, r"\['Settings'\]"):
                self.diagnostics.diagnostic_checkbox(ui)
        activate.assert_not_called()

    def test_refused_or_ambiguous_controls_are_reported(self):
        ui = FakeUI([FakeNode('Advanced', 'push')])
        with patch.object(self.diagnostics, 'time', clock(0, 1)), \
                patch.object(self.diagnostics, '_activate_control', return_value=False):
            with self.assertRaisesRegex(self.diagnostics.CaseUnavailable, 'refused the Advanced'):
                self.diagnostics.diagnostic_checkbox(ui)
        ambiguous = FakeUI([FakeNode('Advanced', 'push'), FakeNode('Advanced', 'push')])
        with patch.object(self.diagnostics, 'time', clock(0, 1, 99)), \
                patch.object(self.diagnostics, '_activate_control') as activate:
            with self.assertRaisesRegex(self.diagnostics.CaseUnavailable, r'after \[\]'):
                self.diagnostics.diagnostic_checkbox(ambiguous)
        activate.assert_not_called()

    def test_inventory_errors_retry_only_when_the_inventory_allows_it(self):
        ui = FakeUI([])
        ui.descendants = MagicMock(side_effect=[RuntimeError('stale'), [FakeNode('Full debug logging', 'check')]])
        with patch.object(self.diagnostics, 'time', clock(0, 1, 2)), \
                patch.object(self.diagnostics, 'retry_inventory', return_value=True):
            self.assertEqual(self.diagnostics.diagnostic_checkbox(ui).name, 'Full debug logging')
        ui.descendants = MagicMock(side_effect=RuntimeError('gone'))
        with patch.object(self.diagnostics, 'time', clock(0, 1)), \
                patch.object(self.diagnostics, 'retry_inventory', return_value=False):
            with self.assertRaisesRegex(RuntimeError, 'gone'):
                self.diagnostics.diagnostic_checkbox(ui)

    def test_saved_preference_must_be_a_small_owned_file(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(self.diagnostics.Path, 'home', return_value=Path(directory)):
            (Path(directory) / '.config/paintedwolf/app-state-v1/6465627567.json').mkdir(parents=True)
            with self.assertRaisesRegex(self.diagnostics.CaseUnavailable, 'file identity'):
                self.diagnostics.saved_diagnostics()

    def test_preference_control_opens_the_app_and_finds_the_checkbox(self):
        ui, checkbox = MagicMock(), object()
        app = MagicMock()
        desktop = MagicMock()
        desktop.return_value.__enter__.return_value = ui
        with patch.object(self.diagnostics, 'InstalledApp', return_value=app) as installed, \
                patch.object(self.diagnostics, 'DesktopUI', desktop), \
                patch.object(self.diagnostics, 'dismiss_first_run_gate') as dismiss, \
                patch.object(self.diagnostics, 'diagnostic_checkbox', return_value=checkbox):
            with self.diagnostics.preference_control({'binding': 1}) as (got_ui, got_node):
                self.assertEqual((got_ui, got_node), (ui, checkbox))
        installed.assert_called_once_with({'binding': 1})
        dismiss.assert_called_once_with(ui)
        app.__exit__.assert_called_once()

    def test_set_diagnostics_waits_for_the_checkbox_and_saved_state(self):
        ui = FakeUI([])
        node = FakeNode('Full debug logging', 'check')

        def activate_on(target):
            target.states.add('checked')
            return True
        with patch.object(self.diagnostics, 'time', clock(0, 1, 2)), \
                patch.object(self.diagnostics, '_activate_control', side_effect=activate_on), \
                patch.object(self.diagnostics, 'saved_diagnostics', side_effect=[False, True]):
            self.diagnostics.set_diagnostics(ui, node, True)
        self.assertIn('checked', node.states)

        def activate_off(target):
            target.states.discard('checked')
            return True
        with patch.object(self.diagnostics, 'time', clock(0, 1, 2)), \
                patch.object(self.diagnostics, '_activate_control', side_effect=activate_off), \
                patch.object(self.diagnostics, 'saved_diagnostics', side_effect=[True, False]):
            self.diagnostics.set_diagnostics(ui, node, False)
        self.assertNotIn('checked', node.states)

    def test_set_diagnostics_reports_a_refusal_or_an_unsaved_state(self):
        ui = FakeUI([])
        with patch.object(self.diagnostics, '_activate_control', return_value=False):
            with self.assertRaisesRegex(self.diagnostics.CaseUnavailable, 'refused its diagnostics'):
                self.diagnostics.set_diagnostics(ui, FakeNode('Full debug logging', 'check'), True)
        # Checkbox reaches target state immediately, but saved preference stays stale through deadline.
        def activate_on(target):
            target.states.add('checked')
            return True
        with patch.object(self.diagnostics, 'time', clock(0, 1, 99)), \
                patch.object(self.diagnostics, '_activate_control', side_effect=activate_on), \
                patch.object(self.diagnostics, 'saved_diagnostics', return_value=False):
            with self.assertRaisesRegex(self.diagnostics.CaseUnavailable, 'did not persist'):
                self.diagnostics.set_diagnostics(ui, FakeNode('Full debug logging', 'check'), True)
        def activate_off(target):
            target.states.discard('checked')
            return True
        with patch.object(self.diagnostics, 'time', clock(0, 1, 99)), \
                patch.object(self.diagnostics, '_activate_control', side_effect=activate_off), \
                patch.object(self.diagnostics, 'saved_diagnostics', return_value=True):
            with self.assertRaisesRegex(self.diagnostics.CaseUnavailable, 'did not persist'):
                self.diagnostics.set_diagnostics(ui, FakeNode('Full debug logging', 'check', states={'checked'}), False)
