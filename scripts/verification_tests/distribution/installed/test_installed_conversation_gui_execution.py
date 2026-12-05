"""Unit tests and negative controls for protected GUI conversation/* drivers (Decision 083)."""
from __future__ import annotations

import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import conversation, conversation_gui


def _fake_app(health_status=200, rev=4, pid=1001):
    app = MagicMock()
    app.__enter__.return_value = app
    app.observations = {
        'engine_identity': {'pid': pid},
        'private_api_available': False,
        'capture_complete': True,
    }
    app.request.return_value = {'status': health_status, 'body': {'store_revision': rev}}
    app.streams.return_value = {'app-stdout': b'', 'app-stderr': b''}
    return app


def _fake_turn(outcome='completed', project_id='proj-1', session_id='sess-1'):
    turn = MagicMock()
    turn.__enter__.return_value = turn
    turn.session_id = session_id
    turn.observations = {'via': 'atspi_ui_adapter', 'project_id': project_id, 'session_id': session_id}
    turn.wait.return_value = [{'tool': 'command', 'outcome': outcome}]
    return turn


class ProtectedGuiConversationTests(unittest.TestCase):
    def test_chat_and_workflow_protected_gui_distinguishes_command_turn_from_workflow_and_negative_controls(self):
        provider = MagicMock()
        provider.__enter__.return_value = provider
        provider.observations = {'requests': 1}

        # Happy protected GUI command turn -> honest unverified with explicit sub_assertions
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui, 'sessions_for_project', side_effect=[
                    [{'id': 'sess-1', 'status': 'busy'}],
                    [{'id': 'sess-1', 'status': 'idle'}],
                ]), \
                patch.object(conversation_gui.time, 'sleep'), \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            conversation.execute({}, 'conversation', 'chat-and-workflow', None)
        status, obs = retained.call_args.args[4], retained.call_args.args[5]
        self.assertEqual(status, 'unverified')
        self.assertEqual(obs['via'], 'protected_gui_atspi')
        self.assertEqual(obs['sub_assertions'], {
            'ordinary_command_tool_turn_observed': True,
            'session_settled_idle_observed': True,
            'multi_step_workflow_behavior_observed': False,
        })

        # Negative control 1: broken app tool outcome='error' -> failed
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('error')), \
                patch.object(conversation_gui, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'idle'}]):
            st_err, obs_err, _ = conversation_gui.chat_and_workflow_protected_gui({})
        self.assertEqual(st_err, 'failed')
        self.assertFalse(obs_err['sub_assertions']['ordinary_command_tool_turn_observed'])

        # Negative control 2: session enters 'error' state -> failed
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'error'}]):
            st_s, obs_s, _ = conversation_gui.chat_and_workflow_protected_gui({})
        self.assertEqual(st_s, 'failed')
        self.assertFalse(obs_s['sub_assertions']['session_settled_idle_observed'])

        # Negative control 3: unhealthy app -> failed
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app(health_status=500)), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(conversation_gui.chat_and_workflow_protected_gui({})[0], 'failed')

        # Timeout polling idle returns (False, 'busy')
        with patch.object(conversation_gui, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'busy'}]), \
                patch.object(conversation_gui.time, 'monotonic', side_effect=[0.0, 0.5, 31.0]), \
                patch.object(conversation_gui.time, 'sleep'):
            self.assertEqual(conversation_gui._wait_session_idle(_fake_app(), 'proj-1', 'sess-1', timeout=1.0), (False, 'busy'))

    def test_restart_and_reconnect_protected_gui_positive_and_negative_controls(self):
        provider = MagicMock()
        provider.__enter__.return_value = provider
        provider.observations = {'requests': 1}

        # Happy protected GUI restart retention -> honest unverified separating live stream reconnect
        with patch.object(conversation_gui, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=1001), _fake_app(rev=5, pid=1002)]), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui, 'project_for_owned_root', return_value={'project_id': 'proj-1', 'root_id': 'root-1'}), \
                patch.object(conversation_gui, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'idle'}]), \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            conversation.execute({}, 'conversation', 'restart-and-reconnect', None)
        status, obs = retained.call_args.args[4], retained.call_args.args[5]
        self.assertEqual(status, 'unverified')
        self.assertTrue(obs['pre_restart_session_retained'])
        self.assertEqual(obs['sub_assertions'], {
            'pre_restart_gui_turn_observed': True,
            'post_restart_session_retained_observed': True,
            'live_stream_reconnect_observed': False,
        })

        # Negative control: session lost after restart -> failed
        with patch.object(conversation_gui, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=1001), _fake_app(rev=5, pid=1002)]), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui, 'project_for_owned_root', return_value={'project_id': 'proj-1', 'root_id': 'root-1'}), \
                patch.object(conversation_gui, 'sessions_for_project', side_effect=[
                    [{'id': 'sess-1', 'status': 'idle'}],
                    [],
                ]):
            st_lost, obs_lost, _ = conversation_gui.restart_and_reconnect_protected_gui({})
        self.assertEqual(st_lost, 'failed')
        self.assertFalse(obs_lost['pre_restart_session_retained'])

    def test_approvals_and_mcp_protected_gui_unverified_and_negative_control(self):
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            conversation.execute({}, 'conversation', 'approvals-and-mcp', None)
        self.assertEqual(retained.call_args.args[4], 'unverified')
        self.assertEqual(retained.call_args.args[5]['sub_assertions'], {
            'protected_gui_launch_observed': True,
            'tool_approval_prompt_observed': False,
            'disposable_mcp_server_tool_observed': False,
        })

        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app(health_status=503)), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(conversation_gui.approvals_and_mcp_protected_gui({})[0], 'failed')
