"""The installed offline Nix approval stays bound to the visible single-use decision."""
from contextlib import nullcontext
import copy
import json
from pathlib import Path
import shlex
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import gui_host_approval as shared
from linux_release.installed_cases.nix import gui_approval as gui
from verification_tests.distribution.installed.test_installed_approval_execution import ARGS, CALL, CHECKPOINT, PLAN, SESSION


class NixGuiApprovalTests(unittest.TestCase):
    def setUp(self):
        self.project = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.turn = SimpleNamespace(project=self.project, session_id=SESSION, observations={}, app=SimpleNamespace(binding={}))
        self.db = sqlite3.connect(':memory:')
        self.addCleanup(self.db.close)
        self.db.executescript("""
            CREATE TABLE checkpoints(id,session_id,kind,status,payload_json,resolved_by,resolved_by_person_id,result_json);
            CREATE TABLE messages(session_id,role,tool_calls_json);
            CREATE TABLE people(id);
            INSERT INTO people VALUES('person-local');
        """)
        self.enterContext(patch.object(shared, '_database', side_effect=lambda _: nullcontext(self.db)))
        self.payload = copy.deepcopy(PLAN['tool_approval'])
        self.payload['approval_plan'] = self.payload.pop('plan')
        self.payload['approval_plan']['options'][0]['title'] = 'Allow once'
        self.payload['approval_plan']['recommended_option_id'] = 'opaque_once'
        self.db.execute("INSERT INTO messages VALUES(?,'assistant',?)", (SESSION, json.dumps([CALL])))
        self.db.execute("INSERT INTO checkpoints VALUES(?,?,'tool_approval','pending',?,NULL,NULL,NULL)",
                        (CHECKPOINT, SESSION, json.dumps(self.payload)))

    def finish(self, option='opaque_once', person='person-local', grants=None):
        decision = {'Approved': True, 'OptionID': option, 'GrantIDs': grants}
        self.db.execute("UPDATE checkpoints SET status='approved',resolved_by='human',resolved_by_person_id=?,result_json=?",
                        (person, json.dumps({'tool': decision})))

    def test_visible_one_shot_and_persisted_person_decision_must_match(self):
        ui = MagicMock()
        button = ui.find.return_value
        action = button.queryAction.return_value
        action.nActions = 1
        def click(_):
            self.finish()
            return True
        action.doAction.side_effect = click
        with patch.object(gui, 'fixed_nix_command'), patch.object(shared, 'DesktopUI', return_value=nullcontext(ui)):
            result = gui.approve_nix_host_once(self.turn, ARGS)
        ui.find.assert_called_once_with(ui.api.ROLE_PUSH_BUTTON, 'Allow once')
        self.assertEqual(result['checkpoint_id'], CHECKPOINT)
        self.assertEqual(result['option_id'], 'opaque_once')
        self.assertEqual(result, self.turn.observations['host_execution_approval'])

    def test_one_shot_alternative_uses_the_visible_menu_without_choosing_the_wider_primary(self):
        self.payload['approval_plan']['recommended_option_id'] = 'chat'
        self.payload['approval_plan']['options'].append({'id':'chat','title':'Allow for this chat','rung':'chat'})
        self.db.execute('UPDATE checkpoints SET payload_json=?', (json.dumps(self.payload),))
        ui = MagicMock()
        menu, item = MagicMock(), MagicMock()
        def find(role, label):
            if role == ui.api.ROLE_COMBO_BOX and label == 'Other choices':
                return menu
            if role == ui.api.ROLE_MENU_ITEM and label == '1: Allow once':
                return item
            self.fail('unexpected GUI control')
        ui.find.side_effect = find
        for action in (menu.queryAction.return_value, item.queryAction.return_value):
            action.nActions = 1
        menu.queryAction.return_value.doAction.return_value = True
        def select(_):
            self.finish()
            return True
        item.queryAction.return_value.doAction.side_effect = select
        with patch.object(gui, 'fixed_nix_command'), patch.object(shared, 'DesktopUI', return_value=nullcontext(ui)):
            self.assertEqual(gui.approve_nix_host_once(self.turn, ARGS)['option_id'], 'opaque_once')
        menu.queryAction.return_value.doAction.assert_called_once_with(0)
        item.queryAction.return_value.doAction.assert_called_once_with(0)

    def test_pending_rejects_other_session_ambiguous_call_and_changed_arguments(self):
        with self.assertRaisesRegex(ValueError, 'exact fixed command'):
            shared.pending(self.turn, {**ARGS, 'command': 'other'})
        self.db.execute("INSERT INTO messages SELECT * FROM messages")
        with self.assertRaisesRegex(ValueError, 'exact fixed command'):
            shared.pending(self.turn, ARGS)
        self.db.execute("UPDATE checkpoints SET session_id='other'")
        with self.assertRaisesRegex(ValueError, 'one pending desktop checkpoint'):
            shared.pending(self.turn, ARGS)
        self.db.execute('DELETE FROM checkpoints')
        self.assertIsNone(shared.pending(self.turn, ARGS))

    def test_unresolved_wider_or_unattributed_decision_is_not_a_receipt(self):
        self.assertFalse(shared.resolved(self.turn, CHECKPOINT, 'opaque_once'))
        for args in ({'option': 'other'}, {'person': 'unknown'}, {'grants': ['persistent']}):
            self.finish(**args)
            with self.assertRaises(ValueError):
                shared.resolved(self.turn, CHECKPOINT, 'opaque_once')
        self.db.execute('DELETE FROM checkpoints')
        with self.assertRaisesRegex(ValueError, 'vanished'):
            shared.resolved(self.turn, CHECKPOINT, 'opaque_once')

    def test_fixed_command_checks_pinned_offline_probe_and_inputs(self):
        command = shlex.split(gui.offline_nix_command(Path('/usr/bin/nix'), 'a'*32, 'daemon', '', ''))
        def packaged():
            return {'command': shlex.join(command), 'capability_request': {'host_execution': True}}
        prefix = 'linux_release.installed_cases.native_package.development.'
        with patch(prefix+'native_nix_client', return_value=Path('/usr/bin/nix')), \
                patch(prefix+'native_source_target', return_value=('pinned', 'store-path')):
            gui.fixed_nix_command(self.turn, packaged())
            command[7:] = ['develop', 'pinned', 'store-path']
            gui.fixed_nix_command(self.turn, packaged())
            command[-1] = 'other'
            with self.assertRaisesRegex(ValueError, 'native inputs'):
                gui.fixed_nix_command(self.turn, packaged())
            command[3] = 'unknown probe'
            with self.assertRaisesRegex(ValueError, 'fixed offline'):
                gui.fixed_nix_command(self.turn, packaged())
            with self.assertRaisesRegex(ValueError, 'single host-execution'):
                gui.fixed_nix_command(self.turn, {**packaged(), 'extra': 'option'})
