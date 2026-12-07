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
        record = {'kind': 'operation','operation':'http.request','outcome':'canceled',
                  'dimensions':{'method':'GET','route':'/v1/sessions/{id}/stream','status':'200'},
                  'time':'1970-01-01T00:00:12Z','duration_us':4_000_000}
        with tempfile.TemporaryDirectory() as directory:
            path=Path(directory)/'performance.jsonl'
            self.assertEqual(reconnect.canceled_streams(path,7,10),[])
            rows = [record, {**record, 'outcome':'ok'}, {**record, 'dimensions':{**record['dimensions'], 'route':'/bootstrap'}}]
            path.write_text(''.join(json.dumps(row)+'\n' for row in rows)+'{')
            self.assertEqual(reconnect.wait_canceled_stream(path,7,10),
                             {'started_at':8.0,'finished_at':12.0,'duration_us':4_000_000})
            self.assertEqual(reconnect.canceled_streams(path,9,10),[])
            self.assertEqual(reconnect.canceled_streams(path,7,13),[])
            path.write_text((json.dumps(record)+'\n')*2)
            with self.assertRaises(reconnect.CaseUnavailable):
                reconnect.wait_canceled_stream(path,7,10)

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
                        patch.object(reconnect, 'wait_canceled_stream', return_value={'duration_us': 1000}) as span, patch.object(reconnect, 'GuiToolTurn') as adapter, \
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
