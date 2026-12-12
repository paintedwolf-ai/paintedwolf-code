"""The retained semantic CLI forwards its selected credential to both independent readers."""
import importlib.util
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch


class CorpusCredentialTests(unittest.TestCase):
    def setUp(self):
        script = Path(__file__).resolve().parents[2] / 'upgrade-corpus-semantics.py'
        spec = importlib.util.spec_from_file_location('upgrade_corpus_command', script)
        self.cli = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.cli)
        self.fixture = script.parent.parent / 'lycaon/testdata/upgrade-corpus/1.0.2'
        self.manifest = json.loads((self.fixture / 'MANIFEST.json').read_text())
        self.expected = json.loads((self.fixture / 'SEMANTICS.json').read_text())
        self.args = [str(script), 'verify', '--base', 'http://127.0.0.1:7777',
                     '--fixture', str(self.fixture), '--config-dir', str(self.fixture)]

    def test_memory_and_file_credentials_each_reach_both_readers(self):
        with tempfile.TemporaryDirectory() as temp:
            file = Path(temp) / 'reader'
            file.write_text('file-credential\n')
            for options, expected in [(['--token-stdin'], 'standalone-credential'), (['--token-file', str(file)], 'file-credential')]:
                with self.subTest(options=options), patch.object(sys, 'argv', self.args + options), \
                        patch.object(sys, 'stdin', io.StringIO('standalone-credential\n')), \
                        patch.object(self.cli, 'facts', return_value=self.expected) as api, \
                        patch.object(self.cli.subprocess, 'run') as editor:
                    self.cli.main()
                    api.assert_called_once_with('http://127.0.0.1:7777', expected, self.manifest, False)
                    self.assertEqual(editor.call_args.kwargs['input'], expected)
                    self.assertEqual(editor.call_args.args[0][-1], '--token-stdin')
                    self.assertNotIn(expected, editor.call_args.args[0])

    def test_an_empty_supplied_credential_fails_before_access(self):
        with patch.object(sys, 'argv', self.args + ['--token-stdin']), patch.object(sys, 'stdin', io.StringIO(' \n')), \
                patch.object(self.cli, 'facts') as api:
            with self.assertRaisesRegex(ValueError, 'credential is empty'):
                self.cli.main()
            api.assert_not_called()

    def responses(self, grant):
        trust = self.expected['trust_read']
        surfaces = [{'id': key, 'seen': seen} for key, seen in trust['surfaces'].items()]
        return [{'id': self.expected['project_id']}, {**trust, 'surfaces': surfaces},
                {'messages': self.expected['messages']}, {'grants': [grant]}]

    def verify_grant(self, grant, mode='verify'):
        args = [self.args[0], mode, *self.args[2:], '--token-stdin']
        with patch.object(sys, 'argv', args), patch.object(sys, 'stdin', io.StringIO('credential')), \
                patch.object(self.cli, 'request', side_effect=self.responses(grant)), \
                patch.object(self.cli, 'retained_artifact', return_value=self.expected['artifact']), \
                patch.object(self.cli.subprocess, 'run'):
            self.cli.main()

    def test_preserve_exact_destination_across_reader_generations(self):
        prior = self.expected['grant']
        self.verify_grant(prior, 'verify-published')
        current = dict(prior)
        details = {'pattern': current.pop('pattern'), 'port': 0}
        target = {'kind': 'destination', 'details': details, 'label': 'display only'}
        subject = {'kind': 'destination_set', 'targets': [target]}
        current['subject'] = subject
        with tempfile.TemporaryDirectory() as temp:
            fixture = Path(temp)
            (fixture / 'MANIFEST.json').write_text(json.dumps(self.manifest))
            args = [self.args[0], 'capture', '--base', self.args[3], '--fixture', temp, '--config-dir', temp, '--token-stdin']
            with patch.object(sys, 'argv', args), patch.object(sys, 'stdin', io.StringIO('credential')), \
                    patch.object(self.cli, 'request', side_effect=self.responses(current)), patch.object(self.cli, 'urlopen') as fetch:
                response = fetch.return_value.__enter__.return_value
                response.headers.get_content_type.return_value = 'image/png'
                response.read.return_value = b'artifact'
                self.cli.main()
            self.assertEqual(json.loads((fixture / 'SEMANTICS.json').read_text())['grant'], prior)
        self.verify_grant(current)
        self.verify_grant(current, 'verify-published')
        invalid = [prior, {**prior, 'subject': subject}, {**current, 'subject': None}]
        for key, value in [('id', 'other'), ('scope', 'project'), ('category', 'action'),
                           ('granted_at', prior['expires_at']), ('expires_at', None)]:
            invalid.append({**current, key: value})
        invalid.append({**current, 'subject': {**subject, 'kind': 'action_set'}})
        for targets in ([], [target, target], [{**target, 'kind': 'action'}],
                        [{'kind': 'destination', 'label': prior['pattern']}]):
            invalid.append({**current, 'subject': {**subject, 'targets': targets}})
        for change in ({'port': False}, {'port': 443}, {'pattern': None}, {'pattern': 'example.com'}):
            changed = {**target, 'details': {**details, **change}, 'label': prior['pattern']}
            invalid.append({**current, 'subject': {**subject, 'targets': [changed]}})
        for grant in invalid:
            with self.subTest(grant=grant), self.assertRaises(ValueError):
                self.verify_grant(grant)
