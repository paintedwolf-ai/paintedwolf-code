"""The reconnect receipt requires a new visible delta before the provider finishes."""
from pathlib import Path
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
        marker = MagicMock()
        marker.getRole.return_value = api.ROLE_PARAGRAPH
        marker.name = 'marker'
        marker.getState.return_value.contains.side_effect = lambda flag: flag == api.STATE_SHOWING
        ui.descendants.return_value = [window, marker]
        reconnect.displayed_marker(ui, 'marker')
        marker.getState.return_value.contains.side_effect = lambda flag: flag in (api.STATE_SHOWING, api.STATE_DEFUNCT)
        self.assertFalse(reconnect.marker_in_frame(ui, window, 'marker', 1, {'visited': 0, 'containing': 0, 'exact': 0}))
        marker.getState.return_value.contains.side_effect = lambda flag: flag == api.STATE_SHOWING
        marker.name = ''
        marker.queryText.return_value.characterCount = 6
        marker.queryText.return_value.getText.return_value = 'marker'
        reconnect.displayed_marker(ui, 'marker')
        marker.queryText.side_effect = NotImplementedError()
        with patch.object(reconnect.time, 'monotonic', side_effect=[0, 1, 31]), patch.object(reconnect.time, 'sleep'):
            with self.assertRaises(reconnect.CaseUnavailable):
                reconnect.displayed_marker(ui, 'marker')

    def test_only_a_verified_transient_invalidates_an_accessibility_sample(self):
        ui = MagicMock()
        frame = MagicMock()
        frame.getRole.return_value = ui.api.ROLE_FRAME
        stale = RuntimeError('renderer node was replaced')
        ui.windows.side_effect = [stale, [('owner', frame)]]
        with patch.object(reconnect, 'retry_inventory', return_value=True) as retry, patch.object(reconnect.time, 'sleep'):
            reconnect.current_project(ui, Path('owned'))
            retry.assert_called_once_with(ui.app, stale)
        ui.windows.side_effect = [stale, [('owner', frame)]]
        with patch.object(reconnect, 'retry_inventory', return_value=True), patch.object(reconnect.time, 'sleep'), \
                patch.object(reconnect, 'marker_in_frame', return_value=True):
            reconnect.displayed_marker(ui, 'from this fixture')
        ui.windows.side_effect = stale
        with patch.object(reconnect, 'retry_inventory', return_value=False):
            with self.assertRaises(RuntimeError):
                reconnect.displayed_marker(ui, 'unchanged')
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
                with patch.object(reconnect, 'DesktopUI'), patch.object(reconnect, 'current_project'), \
                        patch.object(reconnect, 'displayed_marker') as marker, patch.object(reconnect, 'GuiToolTurn') as adapter, \
                        patch.object(reconnect, 'sessions_for_project', return_value=[{'id': 's', 'status': status}]):
                    adapter.return_value.open_project.return_value = other
                    if passes:
                        row = reconnect.reconnect_during_turn(turn, provider, Path('other-project'))
                        self.assertTrue(row['displayed_new_delta_before_completion'])
                        self.assertEqual(marker.call_args.args[1], provider.before + provider.after)
                    else:
                        with self.assertRaises(reconnect.CaseFailed):
                            reconnect.reconnect_during_turn(turn, provider, Path('other-project'))
                    self.assertTrue(provider.observed.is_set())
