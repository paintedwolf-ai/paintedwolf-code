"""Prove the installed source observer binds package bytes and reads the visible panel."""
from pathlib import Path
import json
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from linux_release.hosted import update_source
from linux_release.installed_cases import update_source_panel as panel
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

RECORD = {'name': 'painted-wolf-code', 'installed': '1.1-1', 'version': '1.1-1', 'architecture': 'arm64',
          'sha256': 'a' * 64, 'origins': [['Painted Wolf Code', 'preview', True]]}
BINDING = {'artifact': {'identity': {'sha256': 'a' * 64}, 'installation': 'deb', 'architecture': 'arm64'}}


class SourcePanelTests(unittest.TestCase):
    def test_signed_native_facts_refuse_wrong_bytes_channel_ownership_or_trust(self):
        for change, expected in (({}, None), ({'sha256': 'b' * 64}, CaseFailed),
                ({'name': 'other'}, CaseFailed), ({'installed': '2'}, CaseFailed),
                ({'architecture': 'amd64'}, CaseFailed),
                ({'origins': [['Painted Wolf Code', 'stable', True]]}, CaseFailed),
                ({'origins': [['Painted Wolf Code', 'preview', False]]}, CaseFailed),
                ({'origins': []}, CaseUnavailable)):
            record = {**RECORD, **change}
            result = SimpleNamespace(returncode=0, stdout=json.dumps(record).encode())
            with self.subTest(change=change), patch.object(panel.subprocess, 'run', return_value=result):
                if expected:
                    with self.assertRaises(expected):
                        panel.apt_candidate(BINDING, 'preview')
                else:
                    self.assertEqual(panel.apt_candidate(BINDING, 'preview'), record)

    def test_visible_desktop_action_and_four_independent_readbacks(self):
        ui = Mock()
        ui.app.process.poll.return_value = None
        ui.windows.return_value = [(1, object())]
        check = Mock()
        check.name = 'Check now'
        check.getRole.return_value = ui.api.ROLE_PUSH_BUTTON
        check.queryAction.return_value.nActions = 1
        check.queryAction.return_value.doAction.return_value = True
        texts = ('Package database owner of the installed executable path: painted-wolf-code.',
                 'Package database version: 1.1-1 (arm64). The running version is shown separately above.',
                 'Cached package candidate: 1.1-1 (arm64). It is not newer than the database version.',
                 'Source: Painted Wolf Code; suite: preview. Its release channel is independent of your upstream feed preference.')
        ui.descendants.side_effect = [[check], [SimpleNamespace(name=text, getRole=lambda: 23) for text in texts]]
        with patch.object(panel.time, 'sleep'):
            observed = panel.rendered_facts(ui, RECORD, 'preview')
        self.assertEqual(set(observed['visible'].values()), set(texts))
        self.assertEqual(observed['navigation'], ['Check now'])
        check.queryAction.return_value.doAction.assert_called_once_with(0)

    def test_hosted_source_is_local_key_scoped_and_uses_the_unchanged_package(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            package = root / 'native-deb-arm64.deb'
            package.write_bytes(b'selected')
            source = root / 'readiness.sources'
            def signer(place):
                place.mkdir()
                (place / 'rehearsal-public.asc').write_text('fixture public key')
                return place / 'keys.json'
            command = Mock()
            with (patch.object(update_source, 'SOURCE', source),
                  patch.object(update_source, 'ephemeral', side_effect=signer),
                  patch.object(update_source, 'apt_indexes') as indexes):
                update_source.prepare(root, package, 'arm64', command)
                repo = root / 'preview-repository'
                self.assertTrue((repo / 'pool' / package.name).samefile(package))
                self.assertIn('Signed-By: ' + str(repo / 'rehearsal-public.asc'), source.read_text())
                self.assertIn(repo.as_uri(), source.read_text())
                self.assertIn('Suites: preview', source.read_text())
                self.assertIn('Dir::Etc::sourceparts=-', command.call_args.args[0])
                self.assertFalse(list(root.glob('source-key-*')))
                self.assertEqual(indexes.call_args.args[:3], (repo, 'preview', ['arm64']))
                with self.assertRaises(ValueError):
                    update_source.prepare(root, package, 'arm64', command)
