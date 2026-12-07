"""Selected desktop commands must produce exactly one new completed receipt."""
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import development_command as command


class PlannedCommandTests(unittest.TestCase):
    def test_selected_plan_uses_the_loopback_provider(self):
        provider = command.PlannedCommandFixture()
        self.assertTrue(provider.gui_purpose)
        provider.select({'command':'pwd'})
        self.assertEqual(provider.calls,[{'name':'command','arguments':{'command':'pwd'}}])
        with patch.object(command.ProviderFixture, 'completion', return_value={'ok':True}) as finish:
            self.assertEqual(provider.completion({'model':'fixture'}), {'ok':True})
            finish.assert_called_once_with({'model':'fixture'})

    def test_only_one_new_completed_receipt_can_finish_a_submission(self):
        turn = SimpleNamespace(app=MagicMock(), session_id='session', submit=MagicMock())
        before = {'message_id':'old','tool_call_id':'call-a','outcome':'completed'}
        after = {'message_id':'new','tool_call_id':'call-b','outcome':'completed'}
        for fresh in ([after], [dict(after,outcome='rejected')], [after,dict(after,message_id='extra')]):
            provider = MagicMock()
            details = [dict(row, codes=['TOOL_VALIDATION', 'private rendered text'], content='sensitive result')
                       for row in [before, *fresh]]
            with self.subTest(fresh=fresh), patch.object(command, 'invocations', side_effect=[[before],[before],[before,*fresh],details]) as read, \
                    patch.object(command.time,'sleep'):
                if fresh == [after]:
                    self.assertEqual(command.submit_command(turn,provider,{'command':'true'}), 'new')
                else:
                    with self.assertRaises(command.CaseFailed) as caught:
                        command.submit_command(turn,provider,{'command':'true'})
                    read.assert_called_with(turn.app, turn.session_id, ['command'], include_result=True)
                    evidence = caught.exception.observations
                    self.assertEqual(evidence['new_command_count'],len(fresh))
                    self.assertEqual([row['message_id'] for row in evidence['new_command_results']],
                                     [row['message_id'] for row in fresh])
                    for row in evidence['new_command_results']:
                        self.assertEqual(row['codes'], ['TOOL_VALIDATION'])
                        self.assertEqual(row['omitted_code_count'],1)
                    self.assertNotIn('sensitive',str(evidence))
                    self.assertNotIn('private rendered text',str(evidence))
            provider.select.assert_called_once_with({'command':'true'})
        with patch.object(command,'invocations',return_value=[before]), \
                patch.object(command.time,'monotonic',side_effect=[0.0, 31.0]), self.assertRaises(command.CaseFailed):
            command.submit_command(turn,provider,{'command':'true'})
