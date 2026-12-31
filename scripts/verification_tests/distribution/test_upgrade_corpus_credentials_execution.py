"""Verify retained semantic CLI credential forwarding and chronological transcript order."""
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import importlib.util
import io
import json
from pathlib import Path
import shutil
import sqlite3
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch


def _ordered_messages(cli, fixture, manifest, expected):
    order = cli.expected_chronological_message_ids(fixture, manifest)
    by_id = {item['id']: dict(item) for item in expected['messages']}
    want_tr = cli.expected_tool_result(fixture, manifest)
    if want_tr is not None and manifest['tool_result_message_id'] in by_id:
        by_id[manifest['tool_result_message_id']]['tool_result'] = want_tr
    return [by_id[msg_id] for msg_id in order]


class _FixtureHTTPServer:
    """Real local HTTP server speaking the upgrade-corpus semantic reader endpoints."""

    def __init__(self, manifest, expected, messages, token):
        self.manifest = manifest
        self.expected = expected
        self.messages = messages
        self.token = token
        self.server = None
        self.thread = None

    def __enter__(self):
        parent = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                return

            def do_GET(self):
                if self.headers.get('Authorization') != 'Bearer ' + parent.token:
                    self.send_response(401)
                    self.end_headers()
                    return
                proj_id = parent.manifest['project_id']
                sess_id = parent.manifest['session_id']
                art_id = parent.manifest['artifact_id']
                if self.path == f'/v1/projects/{proj_id}':
                    self._json({'id': proj_id})
                elif self.path == f'/v1/projects/{proj_id}/trust':
                    trust = parent.expected['trust_read']
                    surfaces = [{'id': k, 'seen': v} for k, v in trust['surfaces'].items()]
                    self._json({**trust, 'surfaces': surfaces})
                elif self.path == f'/v1/sessions/{sess_id}/messages':
                    self._json({'messages': parent.messages})
                elif self.path == '/v1/approval-grants':
                    prior = dict(parent.expected['grant'])
                    pattern = prior.pop('pattern')
                    grant = {
                        **prior,
                        'subject': {
                            'kind': 'destination_set',
                            'targets': [{'kind': 'destination', 'details': {'pattern': pattern, 'port': 0}}],
                        },
                    }
                    self._json({'grants': [grant]})
                elif self.path == f'/v1/sessions/{sess_id}/artifacts/{art_id}':
                    self.send_response(200)
                    self.send_header('Content-Type', parent.expected['artifact']['mime'])
                    self.end_headers()
                    self.wfile.write(b'artifact-body')
                else:
                    self.send_response(404)
                    self.end_headers()

            def _json(self, payload):
                body = json.dumps(payload).encode('utf-8')
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self.server = HTTPServer(('127.0.0.1', 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        host, port = self.server.server_address
        return f'http://{host}:{port}'

    def __exit__(self, exc_type, exc, tb):
        if self.server is not None:
            self.server.shutdown()
            self.server.server_close()
        if self.thread is not None:
            self.thread.join()


class CorpusCredentialTests(unittest.TestCase):
    def setUp(self):
        self.script = Path(__file__).resolve().parents[2] / 'upgrade-corpus-semantics.py'
        spec = importlib.util.spec_from_file_location('upgrade_corpus_command', self.script)
        self.cli = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.cli)
        self.corpus_root = self.script.parent.parent / 'lycaon/testdata/upgrade-corpus'
        self.fixture = self.corpus_root / '1.0.2'
        self.manifest = json.loads((self.fixture / 'MANIFEST.json').read_text())
        self.expected = json.loads((self.fixture / 'SEMANTICS.json').read_text())
        self.ordered = _ordered_messages(self.cli, self.fixture, self.manifest, self.expected)
        self.expected_tool_result = self.cli.expected_tool_result(self.fixture, self.manifest)
        self.expected_ordered = {
            **self.expected,
            'messages': [{k: m.get(k) for k in ('id', 'role', 'content')} for m in self.ordered],
            'tool_result': self.expected_tool_result,
        }
        self._config_tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._config_tmp.cleanup)
        self.config_dir = Path(self._config_tmp.name)
        shutil.copytree(self.fixture / 'app-state-v1', self.config_dir / 'app-state-v1')
        self.args = [str(self.script), 'verify', '--base', 'http://127.0.0.1:7777',
                     '--fixture', str(self.fixture), '--config-dir', str(self.config_dir)]

    def test_changed_restored_preference_fails_against_pristine_fixture(self):
        pref = self.config_dir / 'app-state-v1' / '6465627567.json'
        pref.write_text('{"tampered": true}\n')
        with patch.object(sys, 'argv', self.args + ['--token-stdin']), \
                patch.object(sys, 'stdin', io.StringIO('credential\n')), \
                patch.object(self.cli, 'facts', return_value=self.expected_ordered), \
                patch.object(self.cli.subprocess, 'run'):
            with self.assertRaisesRegex(ValueError, 'retained application preference changed'):
                self.cli.main()

    def test_memory_and_file_credentials_each_reach_both_readers(self):
        with tempfile.TemporaryDirectory() as temp:
            file = Path(temp) / 'reader'
            file.write_text('file-credential\n')
            for options, expected in [(['--token-stdin'], 'standalone-credential'), (['--token-file', str(file)], 'file-credential')]:
                with self.subTest(options=options), patch.object(sys, 'argv', self.args + options), \
                        patch.object(sys, 'stdin', io.StringIO('standalone-credential\n')), \
                        patch.object(self.cli, 'facts', return_value=self.expected_ordered) as api, \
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
                {'messages': self.ordered}, {'grants': [grant]}]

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
            captured = json.loads((fixture / 'SEMANTICS.json').read_text())
            self.assertEqual(captured['grant'], prior)
            self.assertEqual([m['id'] for m in captured['messages']], sorted(m['id'] for m in self.ordered))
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

    def test_all_released_fixtures_expose_integrity_checked_chronological_ord(self):
        fixture_dirs = sorted(d for d in self.corpus_root.iterdir() if d.is_dir())
        self.assertGreater(len(fixture_dirs), 0)
        saw_nonlexical = False
        for fdir in fixture_dirs:
            with self.subTest(fixture=fdir.name):
                manifest = json.loads((fdir / 'MANIFEST.json').read_text())
                semantics = json.loads((fdir / 'SEMANTICS.json').read_text())
                order = self.cli.expected_chronological_message_ids(fdir, manifest)
                expected_ids = {m['id'] for m in semantics['messages']}
                self.assertEqual(set(order), expected_ids)
                self.assertEqual(len(order), len(expected_ids))
                if order != sorted(order):
                    saw_nonlexical = True
        self.assertTrue(saw_nonlexical, 'expected released fixtures to contain nonlexical message ID order')

    def _run_http_verify(self, fixture_dir, config_dir, manifest, expected, messages):
        token = 'http-test-token'
        with _FixtureHTTPServer(manifest, expected, messages, token) as base:
            args = [str(self.script), 'verify', '--base', base, '--fixture', str(fixture_dir),
                    '--config-dir', str(config_dir), '--token-stdin']
            with patch.object(sys, 'argv', args), patch.object(sys, 'stdin', io.StringIO(token + '\n')), \
                    patch.object(self.cli, 'retained_artifact', return_value=expected['artifact']), \
                    patch.object(self.cli.subprocess, 'run'):
                self.cli.main()

    def test_real_http_chronology_intervening_rows_swaps_omissions_duplicates_and_db_independence(self):
        # 1. Exact chronological order with valid intervening new rows passes through real HTTP reader,
        #    even when config_dir/store.db has scrambled messages.ord (proving order comes from pristine fixture).
        with tempfile.TemporaryDirectory() as temp:
            cfg = Path(temp) / 'config'
            shutil.copytree(self.fixture / 'app-state-v1', cfg / 'app-state-v1')
            migrated_db = cfg / 'store.db'
            shutil.copy2(self.fixture / 'store.db', migrated_db)
            conn = sqlite3.connect(migrated_db)
            try:
                conn.execute('UPDATE messages SET ord = -ord WHERE session_id = ?', (self.manifest['session_id'],))
                conn.commit()
            finally:
                conn.close()

            with_new_rows = [
                {'id': 'new-prefix-row', 'role': 'system', 'content': 'prefix notice'},
                self.ordered[0],
                {'id': 'new-intervening-row', 'role': 'assistant', 'content': 'intervening turn'},
                *self.ordered[1:],
                {'id': 'new-suffix-row', 'role': 'user', 'content': 'follow-up turn'},
            ]
            self._run_http_verify(self.fixture, cfg, self.manifest, self.expected, with_new_rows)

            # 2. Swapped retained IDs with identical per-ID content fail.
            swapped = list(self.ordered)
            swapped[0], swapped[1] = swapped[1], swapped[0]
            with self.assertRaisesRegex(ValueError, 'chronological order changed'):
                self._run_http_verify(self.fixture, cfg, self.manifest, self.expected, swapped)

            # 3. Lexical UUID order (SEMANTICS.json order) fails when chronological order is nonlexical.
            self.assertNotEqual([m['id'] for m in self.expected['messages']], [m['id'] for m in self.ordered])
            with self.assertRaisesRegex(ValueError, 'chronological order changed'):
                self._run_http_verify(self.fixture, cfg, self.manifest, self.expected, self.expected['messages'])

            # 4. Omission of a retained message fails.
            omitted = list(self.ordered[:-1])
            with self.assertRaisesRegex(ValueError, 'missing message'):
                self._run_http_verify(self.fixture, cfg, self.manifest, self.expected, omitted)

            # 5. Duplicate of a retained message fails (both adjacent and separated).
            for dup in (
                [self.ordered[0], self.ordered[0], *self.ordered[1:]],
                [*self.ordered, self.ordered[0]],
            ):
                with self.subTest(dup_len=len(dup)), self.assertRaisesRegex(ValueError, 'duplicated message'):
                    self._run_http_verify(self.fixture, cfg, self.manifest, self.expected, dup)

            # 6. Tampered pristine fixture store.db fails integrity check before accepting reordered rows.
            tampered_fixture = Path(temp) / 'tampered-fixture'
            shutil.copytree(self.fixture, tampered_fixture)
            tconn = sqlite3.connect(tampered_fixture / 'store.db')
            try:
                tconn.execute('UPDATE messages SET ord = -ord WHERE session_id = ?', (self.manifest['session_id'],))
                tconn.commit()
            finally:
                tconn.close()
            with self.assertRaisesRegex(ValueError, 'integrity check failed'):
                self._run_http_verify(tampered_fixture, cfg, self.manifest, self.expected, list(reversed(self.ordered)))

    def test_synthetic_nonlexical_ord_fixture_via_real_http_reader(self):
        with tempfile.TemporaryDirectory() as temp:
            fdir = Path(temp) / 'fixture'
            (fdir / 'app-state-v1').mkdir(parents=True)
            (fdir / 'app-state-v1' / '6465627567.json').write_text('{"ok": true}\n')

            # Chronological order is m-zzz (ord=10) -> m-aaa (ord=20) -> m-mmm (ord=30), deliberately nonlexical.
            tool_result = {
                'tool_call_id': 'call_synth',
                'tool': 'read',
                'content': '[read#1] synthetic result',
                'outcome': 'ok',
            }
            chronological = [
                {'id': 'm-zzz', 'role': 'user', 'content': 'first'},
                {'id': 'm-aaa', 'role': 'tool', 'content': '', 'tool_result': tool_result},
                {'id': 'm-mmm', 'role': 'assistant', 'content': 'third'},
            ]
            store_db = fdir / 'store.db'
            conn = sqlite3.connect(store_db)
            try:
                conn.execute('CREATE TABLE messages (id TEXT PRIMARY KEY, session_id TEXT, ord INTEGER, tool_result_json TEXT)')
                # Insert rows in non-ord insertion order (ord=30, 10, 20) so rowid order differs from ord order.
                insert_rows = [
                    (chronological[2]['id'], 'sess-1', 30, None),
                    (chronological[0]['id'], 'sess-1', 10, None),
                    (chronological[1]['id'], 'sess-1', 20, json.dumps(tool_result)),
                ]
                for row in insert_rows:
                    conn.execute('INSERT INTO messages (id, session_id, ord, tool_result_json) VALUES (?, ?, ?, ?)', row)
                conn.commit()
            finally:
                conn.close()

            semantics = {
                **self.expected,
                'messages': sorted(
                    ({k: m.get(k) for k in ('id', 'role', 'content')} for m in chronological),
                    key=lambda m: m['id'],
                ),
            }
            semantics_bytes = (json.dumps(semantics, indent=2, sort_keys=True) + '\n').encode('utf-8')
            (fdir / 'SEMANTICS.json').write_bytes(semantics_bytes)
            manifest = {
                **self.manifest,
                'session_id': 'sess-1',
                'tool_result_message_id': 'm-aaa',
                'store_sha256': hashlib.sha256(store_db.read_bytes()).hexdigest(),
                'semantics_sha256': hashlib.sha256(semantics_bytes).hexdigest(),
            }
            (fdir / 'MANIFEST.json').write_text(json.dumps(manifest))

            # Nonlexical chronological order passes (including with intervening new row).
            self._run_http_verify(
                fdir, fdir, manifest, semantics,
                [chronological[0], {'id': 'm-new', 'role': 'assistant', 'content': 'inserted'}, *chronological[1:]],
            )
            # Dropping or corrupting tool_result fails even when id/role/content match.
            corrupted_tr = [
                chronological[0],
                {'id': 'm-aaa', 'role': 'tool', 'content': ''},
                chronological[2],
            ]
            with self.assertRaisesRegex(ValueError, 'tool_result'):
                self._run_http_verify(fdir, fdir, manifest, semantics, corrupted_tr)
            # Lexical ID order fails even though every message's {id, role, content} is identical.
            with self.assertRaisesRegex(ValueError, 'chronological order changed'):
                self._run_http_verify(fdir, fdir, manifest, semantics, sorted(chronological, key=lambda m: m['id']))
