"""Run the sealed desktop's remote-builder exercise against a selected native Nix installation."""
import json
import re
import shlex
import sys
import tempfile
import uuid
from pathlib import Path

from ...campaign.runtime import file_identity
from ..app import InstalledApp
from ..conversation_gui import _wait_session_idle
from ..nix_gui_approval import _approve_once
from ..nix_remote import SCRIPT, select, successful
from ..nix_workflows import witness
from ..provider import ProviderFixture
from ..records import CaseFailed
from ..ui_adapter import GuiToolTurn
from .nix_receipt import command_receipt


def native_binding(binding):
    from ..package_development import native_nix_client
    program = native_nix_client()
    identity = file_identity(program)
    return {**binding, 'payload': {**binding.get('payload', {}),
                                   'nix_client': {'path': str(program), 'sha256': identity['sha256']}}}


def command(fixture, nonce, mode):
    remote = fixture['remote_builder']
    selected = {'client': {'path': fixture['client']['path']},
                'remote_builder': {key: remote[key] for key in ('uri', 'ssh_key', 'known_hosts', 'output', 'derivation')}}
    return shlex.join([str(Path(sys.executable).resolve()), '-I', '-c', SCRIPT, nonce, mode,
                       json.dumps(selected, separators=(',', ':'), sort_keys=True)])


def approve_remote_once(turn, arguments, nonce):
    def validate(current, request):
        fixture, _ = select(native_binding(current.app.binding))
        if (re.fullmatch('[0-9a-f]{32}', nonce) is None
                or request != {'command': command(fixture, nonce, 'approved'), 'capability_request': {'host_execution': True}}):
            raise ValueError('remote Nix approval differs from the selected immutable fixture command')
    return _approve_once(turn, arguments, validate)


def scenario(binding):
    fixture, remote = select(native_binding(binding))
    namespace = Path('/proc/self/ns/pid').stat().st_ino
    observations = {'endpoint': remote['uri'], 'server': remote['server'], 'derivation': remote['derivation'], 'phases': []}
    with tempfile.TemporaryDirectory(prefix='paintedwolf-native-ssh-') as directory, InstalledApp(binding) as app:
        for mode in ('ordinary', 'approved'):
            project = Path(directory).resolve() / mode
            project.mkdir(mode=0o700)
            nonce = uuid.uuid4().hex
            arguments = {'command': command(fixture, nonce, mode)}
            if mode == 'approved':
                arguments['capability_request'] = {'host_execution': True}
            with ProviderFixture.gui([{'name': 'command', 'arguments': arguments}]) as provider:
                with GuiToolTurn(app, provider, project) as turn:
                    turn.submit()
                    if mode == 'approved':
                        approve_remote_once(turn, arguments, nonce)
                    calls = [row for row in turn.wait(timeout=240) if row.get('tool') == 'command']
                    if len(calls) != 1 or calls[0].get('outcome') != 'completed':
                        raise CaseFailed('installed remote builder command did not complete')
                    project_id = turn.observations['project_id']
                    invocation = command_receipt(app, project_id, turn.session_id, calls[0].get('tool_call_id'))
                    if not _wait_session_idle(app, project_id, turn.session_id)[0]:
                        raise CaseFailed('installed remote builder session did not settle')
                    observations['phases'].append({'native': witness(turn, nonce), 'turn': turn.observations,
                                                   'invocation': invocation, 'provider': provider.observations})
        from ..nix_fixture import load
        if load(native_binding(binding)) != fixture:
            raise ValueError('remote Nix fixture identity changed during the installed run')
        ordinary, approved = [phase['native'] for phase in observations['phases']]
        observations['app'] = app.observations
        return 'passed' if successful(ordinary, approved, remote, namespace) else 'failed', observations, app.streams()
