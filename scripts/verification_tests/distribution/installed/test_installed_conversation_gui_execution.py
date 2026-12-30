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
    turn.wait.return_value = [{'tool': 'command', 'outcome': outcome, 'message_id': 'm1', 'tool_call_id': 'c1'}]
    return turn


class ProtectedGuiConversationTests(unittest.TestCase):
    def test_chat_and_workflow_protected_gui_distinguishes_command_turn_from_workflow_and_negative_controls(self):
        provider = MagicMock()
        provider.__enter__.return_value = provider
        provider.observations = {'requests': 1}

        self.addCleanup(patch.stopall)
        patch.object(conversation_gui.conversation_workflow, 'snapshot', return_value={}).start()
        workflow = patch.object(conversation_gui.conversation_workflow, 'verify',
                                return_value=(True, {'finished': {'phase': 'work'}})).start()

        # Both the ordinary chat and independent multi-step workflow must succeed.
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui.profile_observer, 'sessions_for_project', side_effect=[
                    [{'id': 'sess-1', 'status': 'busy'}],
                    [{'id': 'sess-1', 'status': 'idle'}],
                ]), \
                patch.object(conversation_gui.profile_observer.time, 'sleep'), \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            conversation.execute({}, 'conversation', 'chat-and-workflow', None)
        status, obs = retained.call_args.args[4], retained.call_args.args[5]
        self.assertEqual(status, 'passed')
        self.assertEqual(obs['via'], 'protected_gui_atspi')
        self.assertEqual(obs['sub_assertions'], {
            'ordinary_command_tool_turn_observed': True,
            'session_settled_idle_observed': True,
            'multi_step_workflow_behavior_observed': True,
        })

        workflow.assert_called_once()

        # Negative control 1: broken app tool outcome='error' -> failed
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('error')), \
                patch.object(conversation_gui.profile_observer, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'idle'}]):
            st_err, obs_err, _ = conversation_gui.chat_and_workflow_protected_gui({})
        self.assertEqual(st_err, 'failed')
        self.assertFalse(obs_err['sub_assertions']['ordinary_command_tool_turn_observed'])

        # Negative control 2: session enters 'error' state -> failed
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui.profile_observer, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'error'}]):
            st_s, obs_s, _ = conversation_gui.chat_and_workflow_protected_gui({})
        self.assertEqual(st_s, 'failed')
        self.assertFalse(obs_s['sub_assertions']['session_settled_idle_observed'])

        # Negative control 3: unhealthy app -> failed
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app(health_status=500)), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(conversation_gui.chat_and_workflow_protected_gui({})[0], 'failed')

        # Negative control 4: workflow check fails -> failed
        workflow.return_value = (False, {'reason': 'workflow failed'})
        with patch.object(conversation_gui, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation_gui, 'ProviderFixture', return_value=provider), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui.profile_observer, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'idle'}]):
            st_wf, obs_wf, _ = conversation_gui.chat_and_workflow_protected_gui({})
        self.assertEqual(st_wf, 'failed')
        self.assertFalse(obs_wf['sub_assertions']['multi_step_workflow_behavior_observed'])
        workflow.return_value = (True, {'finished': {'phase': 'work'}})

        # Timeout polling idle returns (False, 'busy')
        with patch.object(conversation_gui.profile_observer, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'busy'}]), \
                patch.object(conversation_gui.profile_observer.time, 'monotonic', side_effect=[0.0, 0.5, 31.0]), \
                patch.object(conversation_gui.profile_observer.time, 'sleep'):
            self.assertEqual(conversation_gui.profile_observer.wait_session_idle(_fake_app(), 'proj-1', 'sess-1', timeout=1.0), (False, 'busy'))

    def test_restart_and_reconnect_protected_gui_positive_and_negative_controls(self):
        provider = MagicMock()
        provider.__enter__.return_value = provider
        provider.observations = {'requests': 1}

        # The active stream and the subsequent process restart have independent witnesses.
        with patch.object(conversation_gui, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=1001), _fake_app(rev=5, pid=1002)]), \
                patch.object(conversation_gui, 'ReconnectProvider', return_value=provider), \
                patch.object(conversation_gui, 'desktop_performance_capture'), \
                patch.object(conversation_gui, 'reconnect_during_turn', return_value={'live_stream_reopened_before_completion': True}), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui, 'invocations', return_value=_fake_turn().wait.return_value), \
                patch.object(conversation_gui, 'project_for_owned_root', return_value={'project_id': 'proj-1', 'root_id': 'root-1'}), \
                patch.object(conversation_gui.profile_observer, 'sessions_for_project', return_value=[{'id': 'sess-1', 'status': 'idle'}]), \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            conversation.execute({}, 'conversation', 'restart-and-reconnect', None)
        status, obs = retained.call_args.args[4], retained.call_args.args[5]
        self.assertEqual(status, 'passed')
        self.assertTrue(obs['pre_restart_session_retained'])
        self.assertEqual(obs['sub_assertions'], {
            'pre_restart_gui_turn_observed': True,
            'post_restart_session_retained_observed': True,
            'live_stream_reconnect_observed': True,
        })

        # Negative control: session lost after restart -> failed
        with patch.object(conversation_gui, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=1001), _fake_app(rev=5, pid=1002)]), \
                patch.object(conversation_gui, 'ReconnectProvider', return_value=provider), \
                patch.object(conversation_gui, 'desktop_performance_capture'), \
                patch.object(conversation_gui, 'reconnect_during_turn', return_value={'live_stream_reopened_before_completion': True}), \
                patch.object(conversation_gui, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation_gui, 'GuiToolTurn', return_value=_fake_turn('completed')), \
                patch.object(conversation_gui, 'invocations', return_value=_fake_turn().wait.return_value), \
                patch.object(conversation_gui, 'project_for_owned_root', return_value={'project_id': 'proj-1', 'root_id': 'root-1'}), \
                patch.object(conversation_gui.profile_observer, 'sessions_for_project', side_effect=[
                    [{'id': 'sess-1', 'status': 'idle'}],
                    [],
                ]):
            st_lost, obs_lost, _ = conversation_gui.restart_and_reconnect_protected_gui({})
        self.assertEqual(st_lost, 'failed')
        self.assertFalse(obs_lost['pre_restart_session_retained'])

    def test_approvals_and_mcp_routes_the_actual_installed_case(self):
        from linux_release.installed_cases import mcp_fixture
        receipt = ('unverified', {'sub_assertions': {}}, {})
        with patch.object(mcp_fixture, 'qualify', return_value=receipt) as verify, \
                patch.object(conversation, 'retain', side_effect=lambda *args: args) as retained:
            conversation.execute({}, 'conversation', 'approvals-and-mcp', None)
        verify.assert_called_once_with({})
        self.assertEqual(retained.call_args.args[4:], receipt)

    def test_select_discovered_model_via_ui_and_default_model_policy_negative_controls(self):
        from contextlib import ExitStack
        from pathlib import Path
        import tempfile
        from types import SimpleNamespace
        from linux_release.installed_cases import profile_observer, ui_adapter
        from linux_release.installed_cases.records import CaseUnavailable

        # Test default_model_policy YAML parsing + secret non-leakage on malformed input
        with ExitStack() as stack:
            home = Path(stack.enter_context(tempfile.TemporaryDirectory())).resolve()
            prof = home / '.config/paintedwolf'
            prof.mkdir(parents=True, mode=0o700)
            prof.parent.chmod(0o700)
            app = SimpleNamespace(
                binding={'install_root': '/owned', 'images': {'/owned/bin/pw': {'device': 1, 'inode': 2, 'bytes': 3}}},
                observations={'engine_identity': {'pid': 123, 'start_time_ticks': 9}},
                require_running=MagicMock(), require_engine=MagicMock(),
            )
            stack.enter_context(patch.object(Path, 'home', return_value=home))
            stack.enter_context(patch.object(profile_observer, 'require_owned_guest'))
            stack.enter_context(patch.object(profile_observer, 'engine_image', return_value=(1, 2, 3)))

            self.assertIsNone(profile_observer.default_model_policy(app))
            mp = prof / 'model-policy.yaml'
            mp.write_text('coordinator:\n  provider_id: installed-ui-qualification\n  model: installed-qualification\n')
            mp.chmod(0o600)
            self.assertEqual(profile_observer.default_model_policy(app), {
                'provider_id': 'installed-ui-qualification',
                'model': 'installed-qualification',
                'witness_source': 'profile_observer',
            })

            # Malformed YAML fails closed without leaking secret canary
            canary = 'SECRET_POLICY_CANARY_42'
            mp.write_text(f'coordinator: [unterminated {canary}\n')
            with self.assertRaises(ValueError) as ctx:
                profile_observer.default_model_policy(app)
            self.assertNotIn(canary, str(ctx.exception))

            # Non-mapping root fails closed
            mp.write_text('- bad-list-root\n')
            with self.assertRaises(ValueError):
                profile_observer.default_model_policy(app)

        # select_discovered_model_via_ui happy path
        combo, option = MagicMock(), MagicMock()
        combo.queryAction.return_value.doAction.return_value = True
        option.queryAction.return_value.doAction.return_value = True
        ui = MagicMock()
        ui.__enter__.return_value = ui
        ui.api.ROLE_COMBO_BOX, ui.api.ROLE_TOGGLE_BUTTON = 'combo', 'toggle'
        ui.find.side_effect = [combo, option]
        ui.click.side_effect = [CaseUnavailable('already on overview'), None]
        pol = {'provider_id': 'p1', 'model': 'installed-qualification', 'witness_source': 'profile_observer'}
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui), \
                patch.object(ui_adapter, 'default_model_policy', side_effect=[None, pol]), \
                patch.object(ui_adapter.time, 'sleep'):
            res = ui_adapter.select_discovered_model_via_ui(MagicMock(), 'Installed UI', 'installed-qualification', 'p1')
        self.assertTrue(res['default_selection_observed'])
        self.assertEqual(res['model_policy'], pol)

        # Negative control: broken app does not persist model-policy.yaml -> raises ValueError
        ui2 = MagicMock()
        ui2.__enter__.return_value = ui2
        ui2.api.ROLE_COMBO_BOX, ui2.api.ROLE_TOGGLE_BUTTON = 'combo', 'toggle'
        ui2.find.side_effect = [combo, option]
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui2), \
                patch.object(ui_adapter, 'default_model_policy', return_value=None), \
                patch.object(ui_adapter.time, 'monotonic', side_effect=[0.0, 20.0]):
            with self.assertRaises(ValueError):
                ui_adapter.select_discovered_model_via_ui(MagicMock(), 'Installed UI', 'installed-qualification', 'p1')

    def test_approve_redacted_send_via_grant_menu_other_choices_and_negative_control(self):
        from linux_release.installed_cases import ui_adapter
        from linux_release.installed_cases.records import CaseUnavailable

        menu_btn, menu_item = MagicMock(), MagicMock()
        menu_btn.queryAction.return_value.doAction.return_value = True
        menu_item.queryAction.return_value.doAction.return_value = True
        ui = MagicMock()
        ui.__enter__.return_value = ui
        ui.api.ROLE_COMBO_BOX, ui.api.ROLE_MENU_ITEM = 'combo', 'menuitem'
        ui.click.side_effect = CaseUnavailable('not top-level button')
        ui.find.side_effect = [menu_btn, menu_item]
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui):
            res = ui_adapter.approve_redacted_send_via_ui(MagicMock(), timeout=5.0)
        self.assertEqual(res, {
            'action': 'Send redacted', 'via': 'atspi_ui_grant_menu', 'menu': 'Other choices', 'status': 'approved',
        })

        # Negative control: menu item refuses action -> raises ValueError
        bad_item = MagicMock()
        bad_item.queryAction.return_value.doAction.return_value = False
        ui_bad = MagicMock()
        ui_bad.__enter__.return_value = ui_bad
        ui_bad.api.ROLE_COMBO_BOX, ui_bad.api.ROLE_MENU_ITEM = 'combo', 'menuitem'
        ui_bad.click.side_effect = CaseUnavailable('not top-level')
        ui_bad.find.side_effect = [menu_btn, bad_item]
        with patch.object(ui_adapter, 'DesktopUI', return_value=ui_bad):
            with self.assertRaises(ValueError):
                ui_adapter.approve_redacted_send_via_ui(MagicMock(), timeout=5.0)
