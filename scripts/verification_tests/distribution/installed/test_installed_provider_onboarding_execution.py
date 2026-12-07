"""Installed turn and reconnect witnesses must come from the current project and app."""
from contextlib import ExitStack
from threading import Lock
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import provider_onboarding as driver


class InstalledProviderOnboardingTests(unittest.TestCase):
    def test_requires_fresh_provider_completion_and_installed_command_outcome(self):
        completed = {'completed': True, 'matched_tool_names': ['command']}
        for fresh, outcome, idle, selected, ok in [
            (True, 'completed', True, 'keyed', True),
            (False, 'completed', True, 'keyed', False),
            (True, 'failed', True, 'keyed', False),
            (True, 'completed', False, 'keyed', False),
            (True, 'completed', True, 'other', False),
        ]:
            with self.subTest(fresh=fresh, outcome=outcome, idle=idle, selected=selected), ExitStack() as stack:
                provider = SimpleNamespace(lock=Lock(), observations=[completed])
                turn = MagicMock(session_id='session', observations={'project_id': 'project'})
                turn.submit.side_effect = lambda: provider.observations.extend([completed] if fresh else [])
                turn.wait.return_value = [{'tool': 'command', 'outcome': outcome, 'tool_call_id': 'invocation'}]
                stack.enter_context(patch.object(driver, 'GuiToolTurn')).return_value.open_project.return_value = turn
                stack.enter_context(patch.object(driver, '_wait_session_idle', return_value=(idle, 'idle')))
                stack.enter_context(patch.object(driver, 'sessions_for_project', return_value=[
                    {'id': 'session', 'provider_id': selected, 'model': driver.MODEL}]))
                if not ok:
                    with self.assertRaises(driver.CaseFailed):
                        driver.credential_turn(object(), provider, 'keyed')
                    continue
                result = driver.credential_turn(object(), provider, 'keyed')
                self.assertEqual(result, {'project_id': 'project', 'session_id': 'session',
                                          'tool_call_id': 'invocation', 'authenticated_requests': 1})

    def test_reconnect_requires_new_process_project_session_and_persisted_default(self):
        first = {'engine_pid': 100, 'provider_id': 'keyed', 'provider_label': 'owned',
                 'turn': {'session_id': 'first-session', 'project_id': 'first-project'}}
        for pid, selected, project, session, ok in [
            (101, 'keyed', 'second-project', 'second-session', True),
            (100, 'keyed', 'second-project', 'second-session', False),
            (101, 'wrong', 'second-project', 'second-session', False),
            (101, 'keyed', 'first-project', 'second-session', False),
            (101, 'keyed', 'second-project', 'first-session', False),
        ]:
            with self.subTest(pid=pid, selected=selected, project=project, session=session), ExitStack() as stack:
                app = MagicMock(observations={'engine_identity': {'pid': pid}})
                stack.enter_context(patch.object(driver, 'InstalledApp')).return_value.__enter__.return_value = app
                stack.enter_context(patch.object(driver, 'interactive_window', return_value={'visible': True}))
                stack.enter_context(patch.object(driver, 'credential_turn', return_value={
                    'project_id': project, 'session_id': session}))
                stack.enter_context(patch.object(driver, 'default_model_policy', return_value={
                    'provider_id': selected, 'model': driver.MODEL}))
                cleanup = stack.enter_context(patch.object(driver, 'remove_provider_via_ui'))
                if ok:
                    result, _ = driver.reconnect_credential_turn({}, object(), first)
                    self.assertEqual(result['engine_pid'], 101)
                else:
                    with self.assertRaises(driver.CaseFailed):
                        driver.reconnect_credential_turn({}, object(), first)
                cleanup.assert_called_once_with(app, 'owned')
