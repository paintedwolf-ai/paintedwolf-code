"""Native SSH delegation pins the exact executable, remote store and one-shot decision."""
from contextlib import nullcontext
import json
from pathlib import Path
import shlex
import sys
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.development import native_remote as native
from linux_release.installed_cases.nix import fixture as nix_fixture

NONCE = 'b' * 32
PROGRAM = Path('/nix/store/test/bin/nix')
REMOTE = dict(uri='ssh-ng://pw-nix-builder@10.0.2.2:5517', ssh_key='/home/test/id_ed25519',
              known_hosts='/etc/paintedwolf-nix-builder-known-hosts', output='/nix/store/out',
              derivation='/nix/store/test.drv', server={'machine_id_sha256': 'a'*64})
FIXTURE = {'client': {'path':str(PROGRAM), 'sha256':'b'*64}, 'remote_builder':REMOTE}


class NativeBuilderTests(unittest.TestCase):
    def test_binding_preserves_installed_package_and_observes_native_client(self):
        original = {'artifact': {'installation':'deb'}, 'payload':{'package':'bound'}}
        with patch('linux_release.installed_cases.native_package.development.native_nix_client', return_value=PROGRAM), \
                patch.object(native, 'file_identity', return_value={'sha256':'digest'}) as identity:
            result = native.native_binding(original)
        identity.assert_called_once_with(PROGRAM)
        self.assertEqual(result['artifact'], original['artifact'])
        self.assertEqual(result['payload'], {'package':'bound','nix_client':{'path':str(PROGRAM),'sha256':'digest'}})
        self.assertEqual(original['payload'], {'package':'bound'})

    def test_visible_approval_revalidates_the_fixed_authority_and_code(self):
        args = {'command': native.command(FIXTURE, NONCE, 'approved'), 'capability_request': {'host_execution':True}}
        argv = shlex.split(args['command'])
        self.assertEqual(argv[1:6], ['-I','-c',native.SCRIPT,NONCE,'approved'])
        self.assertEqual(json.loads(argv[-1])['remote_builder']['uri'], REMOTE['uri'])
        turn = SimpleNamespace(app=SimpleNamespace(binding={}))
        def approve(owned, request, validate):
            validate(owned, request)
            return 'clicked'
        with patch.object(native, 'native_binding'), patch.object(native, 'select', return_value=(FIXTURE, REMOTE)), \
                patch.object(native, 'approve_gui_host_once', side_effect=approve):
            self.assertEqual(native.approve_remote_once(turn,args,NONCE), 'clicked')
            for wrong in ({**args,'command':args['command']+' changed'}, {**args,'extra':True},
                          {**args,'capability_request':{}}, {**args,'command':native.command(FIXTURE,NONCE,'ordinary')}):
                with self.assertRaises(ValueError):
                    native.approve_remote_once(turn,wrong,NONCE)
            with self.assertRaises(ValueError):
                native.approve_remote_once(turn,args,'no')

    def test_sealed_ordinary_and_approved_turns_require_invocation_and_remote_outcome(self):
        app = SimpleNamespace(observations={'sealed':True},streams=lambda:{'stdout':b''})
        provider = MagicMock()
        provider.observations = []
        turns = [MagicMock(),MagicMock()]
        for index, turn in enumerate(turns):
            turn.app = app
            turn.observations = {'project_id':f'project-{index}'}
            turn.wait.return_value = [{'tool':'command','outcome':'completed','tool_call_id':'call'}]
            turn.session_id = f'session-{index}'
            turn.__enter__.return_value = turn
            turn.open_project.return_value = turn
        def manager(*_):
            return turns.pop(0)
        if sys.platform == 'darwin':
            real_path = native.Path
            class NamespacePath:
                def stat(self):
                    return SimpleNamespace(st_ino=11)
            namespace_patch = patch.object(
                native, 'Path',
                side_effect=lambda value='.': NamespacePath() if value == '/proc/self/ns/pid' else real_path(value),
            )
        else:
            namespace_patch = nullcontext()
        with namespace_patch, patch.object(native,'native_binding'), patch.object(native,'select',return_value=(FIXTURE,REMOTE)), \
                patch.object(native,'InstalledApp',return_value=nullcontext(app)), \
                patch.object(native, 'PlannedCommandFixture',return_value=nullcontext(provider)), \
                patch.object(native,'GuiToolTurn',side_effect=manager), patch.object(native,'approve_remote_once') as approve, \
                patch.object(native,'command_receipt',return_value={'invoked':True}) as receipt, \
                patch.object(native,'_wait_session_idle',return_value=(True,{})), \
                patch.object(native,'witness',side_effect=[{'phase':'ordinary'},{'phase':'approved'}]), \
                patch.object(nix_fixture,'load',return_value=FIXTURE), patch.object(native,'successful',return_value=True):
            status, facts, streams = native.scenario({})
        self.assertEqual((status,streams),('passed',{'stdout':b''}))
        self.assertEqual([row['native']['phase'] for row in facts['phases']], ['ordinary','approved'])
        self.assertEqual(receipt.call_count,2)
        self.assertEqual(approve.call_count,1)
