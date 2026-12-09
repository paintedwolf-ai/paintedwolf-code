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
        self.fixture = script.parent.parent / 'lycaon/testdata/upgrade-corpus/1.0.3-rc1'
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
                    api.assert_called_once_with('http://127.0.0.1:7777', expected, self.manifest)
                    self.assertEqual(editor.call_args.kwargs['input'], expected)
                    self.assertEqual(editor.call_args.args[0][-1], '--token-stdin')
                    self.assertNotIn(expected, editor.call_args.args[0])

    def test_an_empty_supplied_credential_fails_before_access(self):
        with patch.object(sys, 'argv', self.args + ['--token-stdin']), patch.object(sys, 'stdin', io.StringIO(' \n')), \
                patch.object(self.cli, 'facts') as api:
            with self.assertRaisesRegex(ValueError, 'credential is empty'):
                self.cli.main()
            api.assert_not_called()
