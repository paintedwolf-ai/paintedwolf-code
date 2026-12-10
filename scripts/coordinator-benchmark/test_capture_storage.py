import ast
import contextlib
import io
import json
import os
import pathlib
import re
import secrets
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch
import capture_storage
from capture_storage import (PRIVATE_INPUTS, RETAINED_CONFIG_PATHS, checkpoint_closed_store, cleanup_private_config,
                             clone_file, closed_ledger, config_directory, ledger_path, outcomes_directory,
                             preparation_directory, projects_directory, scrub_config, share_file, stage_private_config, stage_runtime,
                             verify_retained_config, write_ahead_log)


def tree(root):
    entries = set()
    for directory, names, files in os.walk(root):
        entries.update(str(pathlib.Path(directory, name).relative_to(root)) for name in (*names, *files))
    return entries


def ancestors(path):
    return [str(parent) for parent in pathlib.PurePath(path).parents if str(parent) != '.']


class CaptureStorageTests(unittest.TestCase):
    def populate(self, root, config, retained_files=False):
        """Fill a configuration directory with every staged input, every retained path and unlisted entries.

        Returns the paths a scrub must keep."""
        outside = root / 'outside'
        outside.mkdir(exist_ok=True)
        (outside / 'secret').write_text('outside value')
        config.mkdir(parents=True)
        expected = set()
        for path in RETAINED_CONFIG_PATHS:
            for parent in ancestors(path):
                (config / parent).mkdir(exist_ok=True)
                (config / parent / secrets.token_hex(8)).write_text('unlisted value')
                expected.add(parent)
            if retained_files:
                (config / path).write_text('evidence')
            else:
                (config / path).mkdir()
                (config / path / 'evidence').write_text('evidence')
                expected.add(path + '/evidence')
            expected.add(path)
        for name in (*PRIVATE_INPUTS, secrets.token_hex(8), '.' + secrets.token_hex(8)):
            (config / name).write_text('copied value')
        nested = config / secrets.token_hex(8)
        nested.mkdir()
        (nested / secrets.token_hex(8)).write_text('nested value')
        (config / secrets.token_hex(8)).symlink_to(outside / 'secret')
        (config / secrets.token_hex(8)).symlink_to(outside, target_is_directory=True)
        (config / secrets.token_hex(8)).symlink_to(root / 'missing')
        return expected

    def test_confirmed_exit_keeps_only_retained_paths(self):
        for kind in ['exited', 'interrupted', 'worker_failed']:
            for retained_files in [False, True]:
                with self.subTest(kind=kind, retained_files=retained_files), tempfile.TemporaryDirectory() as tmp:
                    root = pathlib.Path(tmp)
                    capture = root / 'capture'
                    config = config_directory(capture)
                    expected = self.populate(root, config, retained_files)
                    cleanup_private_config(capture, {'kind': kind})
                    cleanup_private_config(capture, {'kind': kind})
                    self.assertEqual(tree(config), expected)
                    verify_retained_config(capture)
                    self.assertEqual((root / 'outside/secret').read_text(), 'outside value')

    def test_linked_or_missing_retained_paths_are_refused_and_removed(self):
        for path in RETAINED_CONFIG_PATHS:
            for link in [path, *ancestors(path)]:
                with self.subTest(path=path, link=link), tempfile.TemporaryDirectory() as tmp:
                    root = pathlib.Path(tmp)
                    config = config_directory(root)
                    self.populate(root, config)
                    shutil.rmtree(config / link)
                    (config / link).symlink_to(root / 'outside', target_is_directory=True)
                    required = RETAINED_CONFIG_PATHS[path]
                    if required:
                        with self.assertRaisesRegex(ValueError, 'lacks retained configuration paths') as refused:
                            verify_retained_config(root)
                        self.assertIn(path, str(refused.exception))
                    else:
                        verify_retained_config(root)
                    scrub_config(root)
                    self.assertFalse((config / link).exists() or (config / link).is_symlink())
                    self.assertEqual((root / 'outside/secret').read_text(), 'outside value')
                    if required:
                        with self.assertRaisesRegex(ValueError, 'lacks retained configuration paths'):
                            verify_retained_config(root)

    def test_unconfirmed_execution_preserves_configuration(self):
        for kind in ['execution_unknown', 'running', None]:
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as tmp:
                root = pathlib.Path(tmp)
                config = config_directory(root)
                self.populate(root, config)
                before = sorted(entry.name for entry in config.iterdir())
                cleanup_private_config(root, {'kind': kind})
                self.assertEqual(sorted(entry.name for entry in config.iterdir()), before)

    def test_scrub_refuses_linked_or_irregular_configuration_and_accepts_absence(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            source = root / 'source'
            self.populate(root, source)
            linked, irregular = root / 'linked', root / 'irregular'
            linked.mkdir()
            config_directory(linked).symlink_to(source, target_is_directory=True)
            with self.assertRaisesRegex(ValueError, 'directory is a symlink'):
                cleanup_private_config(linked, {'kind': 'exited'})
            irregular.mkdir()
            config_directory(irregular).write_text('not a directory')
            with self.assertRaisesRegex(ValueError, 'not a directory'):
                scrub_config(irregular)
            scrub_config(root / 'absent')
            self.assertTrue(all((source / name).exists() for name in PRIVATE_INPUTS))

    def test_staged_inputs_are_private_and_never_survive_a_scrub(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            source, capture = root / 'source', root / 'capture'
            config = config_directory(capture)
            source.mkdir()
            capture.mkdir()
            present = PRIVATE_INPUTS[::2]
            for name in (*present, secrets.token_hex(8)):
                (source / name).write_text('source value')
            stage_private_config(source, config)
            self.assertEqual(sorted(entry.name for entry in config.iterdir()), sorted(present))
            self.assertEqual(config.stat().st_mode & 0o777, 0o700)
            self.assertTrue(all((config / name).stat().st_mode & 0o777 == 0o600 for name in present))
            scrub_config(capture)
            self.assertFalse(any((config / name).exists() for name in PRIVATE_INPUTS))
            self.assertTrue(all((source / name).read_text() == 'source value' for name in present))

    def test_command_line_stages_scrubs_and_verifies(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            for name in ('pw-logs', 'pw-document-core', 'bialy'):
                (root / name).write_bytes(name.encode())
                (root / name).chmod(0o755)
            engine, catalog, source, capture = root / 'binary', root / 'catalog', root / 'source', root / 'capture'
            engine.write_bytes(b'engine')
            engine.chmod(0o755)
            catalog.mkdir()
            source.mkdir()
            for name in PRIVATE_INPUTS:
                (source / name).write_text('source value')
            (capture / 'module').mkdir(parents=True)
            capture_storage.main(['stage', '--engine', str(engine), '--catalog', str(catalog),
                                  '--source-config', str(source), '--capture', str(capture)])
            self.assertTrue((capture / 'engine').is_file())
            required = [path for path, needed in RETAINED_CONFIG_PATHS.items() if needed]
            for path in required:
                (config_directory(capture) / path).parent.mkdir(parents=True, exist_ok=True)
                (config_directory(capture) / path).write_text('evidence')
            capture_storage.main(['scrub', '--capture', str(capture)])
            capture_storage.main(['verify', '--capture', str(capture)])
            self.assertEqual(tree(config_directory(capture)), {*required, *(parent for path in required for parent in ancestors(path))})
            for part, resolve in capture_storage.LAYOUT.items():
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    capture_storage.main(['path', part, '--capture', str(capture)])
                self.assertEqual(printed.getvalue(), str(resolve(capture)) + '\n')

    def test_active_runtime_copies_cannot_mutate_the_frozen_source(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            for name in ('pw-logs', 'pw-document-core', 'bialy'):
                (root / name).write_bytes(name.encode())
                (root / name).chmod(0o755)
            engine, catalog, capture = root / 'binary', root / 'catalog', root / 'capture'
            engine.write_bytes(b'engine')
            engine.chmod(0o755)
            catalog.mkdir()
            (catalog / 'policy').write_text('original')
            (capture / 'module').mkdir(parents=True)
            stage_runtime(engine, catalog, capture)
            for name in ('pw-logs', 'pw-document-core', 'bialy'):
                self.assertFalse((root / name).samefile(capture / name))
                self.assertEqual((capture / name).stat().st_mode & 0o777, 0o755)
                (capture / name).write_bytes(b'changed')
                self.assertEqual((root / name).read_bytes(), name.encode())
            self.assertFalse(engine.samefile(capture / 'engine'))
            self.assertEqual((capture / 'engine').stat().st_mode & 0o755, 0o755)
            (capture / 'engine').write_bytes(b'changed')
            (capture / 'module/config/policy').write_text('changed')
            self.assertEqual(engine.read_bytes(), b'engine')
            self.assertEqual((catalog / 'policy').read_text(), 'original')
            with self.assertRaises(FileExistsError):
                clone_file(engine, capture / 'engine')

    def test_incomplete_runtime_is_rejected_before_capture(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            engine = root / 'engine'
            engine.write_bytes(b'engine')
            engine.chmod(0o755)
            with self.assertRaisesRegex(ValueError, 'runtime executable is unavailable'):
                stage_runtime(engine, root / 'catalog', root / 'capture')
            self.assertFalse((root / 'capture').exists())

    def test_only_identical_completed_files_share_storage(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            for name in ('pw-logs', 'pw-document-core', 'bialy'):
                (root / name).write_bytes(name.encode())
                (root / name).chmod(0o755)
            original, captured = root / 'original', root / 'captured'
            original.write_bytes(b'frozen runtime')
            captured.write_bytes(b'frozen runtime')
            share_file(original, captured)
            self.assertTrue(original.samefile(captured))
            share_file(original, captured)
            self.assertEqual(captured.read_bytes(), b'frozen runtime')
            changed = root / 'changed'
            changed.write_bytes(b'changed source')
            share_file(original, changed)
            self.assertEqual(changed.read_bytes(), b'changed source')
            self.assertFalse(original.samefile(changed))
            link = root / 'link'
            link.symlink_to(changed)
            share_file(original, link)
            self.assertTrue(link.is_symlink())


class ApplicationLedgerTests(unittest.TestCase):
    def test_exit_with_committed_wal_preserves_rows_for_immutable_grading(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            database = ledger_path(root)
            database.parent.mkdir()
            process = subprocess.Popen([sys.executable, '-c', '''
import os,sqlite3,sys
connection=sqlite3.connect(sys.argv[1])
connection.execute('PRAGMA journal_mode=WAL')
connection.execute('PRAGMA wal_autocheckpoint=0')
connection.execute('CREATE TABLE outcomes (value TEXT)')
connection.execute("INSERT INTO outcomes VALUES ('committed')")
connection.commit()
connection.execute("INSERT INTO outcomes VALUES ('uncommitted')")
os._exit(0)
''', str(database)])
            self.assertEqual(process.wait(), 0)
            self.assertGreater(write_ahead_log(database).stat().st_size, 0)
            with self.assertRaisesRegex(ValueError, 'uncheckpointed'):
                with closed_ledger(root):
                    self.fail('unprepared ledger was accepted')
            receipt = checkpoint_closed_store(database, process)
            self.assertEqual(receipt['busy'], 0)
            with closed_ledger(root) as db:
                self.assertEqual([r['value'] for r in db.execute('SELECT value FROM outcomes')], ['committed'])
            checkpoint_closed_store(database, process)

    def test_empty_journal_header_is_checkpointed(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            database = ledger_path(root)
            database.parent.mkdir()
            with contextlib.closing(sqlite3.connect(database)) as db:
                db.execute('PRAGMA journal_mode=WAL')
                db.execute('CREATE TABLE outcomes (value TEXT)')
                db.commit()
                header = write_ahead_log(database).read_bytes()[:32]
                self.assertEqual(db.execute('PRAGMA wal_checkpoint(TRUNCATE)').fetchone(), (0, 0, 0))
            write_ahead_log(database).write_bytes(header)
            checkpoint_closed_store(database, Mock(poll=Mock(return_value=0)))
            with closed_ledger(root) as db:
                self.assertEqual(db.execute('SELECT COUNT(*) FROM outcomes').fetchone()[0], 0)

    def test_active_application_cannot_be_checkpointed(self):
        with tempfile.TemporaryDirectory() as temporary:
            database = pathlib.Path(temporary) / 'store.db'
            with self.assertRaisesRegex(ValueError, 'must exit'):
                checkpoint_closed_store(database, Mock(poll=Mock(return_value=None)))
            self.assertFalse(database.exists())

    def test_other_writer_prevents_immutable_handoff(self):
        with tempfile.TemporaryDirectory() as temporary:
            database = pathlib.Path(temporary) / 'store.db'
            with contextlib.closing(sqlite3.connect(database)) as db:
                db.execute('PRAGMA journal_mode=WAL')
                db.execute('CREATE TABLE outcomes (value TEXT)')
                db.commit()
                db.execute('BEGIN IMMEDIATE')
                with self.assertRaisesRegex(ValueError, 'checkpoint remains blocked'):
                    checkpoint_closed_store(database, Mock(poll=Mock(return_value=0)), timeout=0)

    def test_missing_ledger_is_not_created(self):
        with tempfile.TemporaryDirectory() as temporary:
            database = pathlib.Path(temporary) / 'store.db'
            with self.assertRaisesRegex(ValueError, 'regular file'):
                checkpoint_closed_store(database, Mock(poll=Mock(return_value=0)))
            self.assertFalse(database.exists())


if __name__ == '__main__':
    unittest.main()


class CaptureLayoutTests(unittest.TestCase):
    """Every capture writer and reader reaches the ledger and its evidence through the one capture layout."""

    HERE = pathlib.Path(capture_storage.__file__).parent
    ENTRIES = {part for path in RETAINED_CONFIG_PATHS for part in pathlib.PurePosixPath(path).parts}

    def restated(self, value):
        parts = pathlib.PurePosixPath(value).parts
        return bool(parts) and (parts[0] == capture_storage.CONFIG or bool(self.ENTRIES & set(parts)))

    def test_capture_paths_resolve_only_through_the_layout(self):
        violations = []
        modules = [p for p in sorted(self.HERE.glob('*.py')) if not p.name.startswith('test_') and p != pathlib.Path(capture_storage.__file__)]
        self.assertTrue(modules)
        for module in modules:
            for node in ast.walk(ast.parse(module.read_text(), str(module))):
                if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Div):
                    operands = [node.right]
                elif isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr in {'glob', 'rglob', 'joinpath'}:
                    operands = node.args
                else:
                    continue
                violations.extend(f'{module.name}:{operand.lineno} {operand.value!r}' for operand in operands
                                  if isinstance(operand, ast.Constant) and isinstance(operand.value, str) and self.restated(operand.value))
        launcher = self.HERE.parent / 'eval-agent-live.sh'
        names = '|'.join(re.escape(name) for name in sorted({capture_storage.CONFIG, *self.ENTRIES}))
        for number, line in enumerate(launcher.read_text().splitlines(), 1):
            if re.search(r'\$\{?(?:EVAL_RUN_DIR|LYCAON_CONFIG_DIR|EVAL_CONFIG)\}?/(?:' + names + r')\b', line):
                violations.append(f'{launcher.name}:{number}')
        evaluation = self.HERE.parent.parent / 'lycaon'
        readers = [p for directory in ('internal/eval', 'cmd/lycaon-debug') for p in sorted((evaluation / directory).rglob('*.go'))
                   if not p.name.endswith('_test.go')]
        self.assertTrue(readers)
        literal = re.compile(r'"(?:[^"\\\n]|\\.)*"|`[^`]*`')
        for reader in readers:
            for match in literal.finditer(reader.read_text()):
                if match.group()[1:-1] == capture_storage.LEDGER:
                    violations.append(f'{reader.relative_to(evaluation)}:{reader.read_text().count(chr(10), 0, match.start()) + 1}')
        self.assertEqual(violations, [])

    def write_episode(self, capture, session, job):
        config_directory(capture).mkdir(parents=True)
        with contextlib.closing(sqlite3.connect(ledger_path(capture))) as db:
            db.execute('CREATE TABLE llm_calls (provider_id TEXT,caller TEXT,started_at TEXT,no_charge INTEGER,'
                       'estimated_nano_usd INTEGER,prompt_tokens INTEGER,completion_tokens INTEGER,unpriced_tokens INTEGER)')
            db.executemany('INSERT INTO llm_calls VALUES (?,?,?,?,?,?,?,?)', [
                ('provider', 'coordinator', '2026-09-07T11:59:00Z', 0, 1000000000, 3, 1, 0),
                ('provider', 'coordinator', '2026-09-07T12:01:00Z', 0, 2000000000, 5, 2, 0)])
            db.commit()
        entry = {'session_id': session, 'entry_at': '2026-09-07T12:00:00Z'}
        preparation_directory(capture).mkdir(parents=True)
        (preparation_directory(capture) / (session + '.entry.json')).write_text(json.dumps(entry))
        outcomes_directory(capture).mkdir(parents=True)
        (outcomes_directory(capture) / (job + '.json')).write_text(json.dumps([{'job_id': job, 'kind': 'complete'}]))
        verification = projects_directory(capture) / 'project/evidence/run/tests/verify.jsonl'
        verification.parent.mkdir(parents=True)
        verification.write_text('{}\n')
        (capture / 'report.json').write_text(json.dumps({'cases': [{'session_id': session}]}))
        return entry, verification

    def test_captured_episode_is_graded_from_its_evidence(self):
        import analyze, episode_evidence, focused_evidence, ledger, report
        session, job = '11111111-1111-4111-8111-111111111111', 'job'
        for relocated in [capture_storage.CONFIG, 'relocated-' + secrets.token_hex(4)]:
            with self.subTest(config=relocated), patch.object(capture_storage, 'CONFIG', relocated), \
                    tempfile.TemporaryDirectory() as tmp:
                capture = pathlib.Path(tmp) / 'capture'
                entry, verification = self.write_episode(capture, session, job)
                inputs = set(report.measurement_inputs(capture))
                self.assertTrue({ledger_path(capture), verification,
                                 preparation_directory(capture) / (session + '.entry.json'),
                                 outcomes_directory(capture) / (job + '.json')} <= inputs)
                cost = analyze.cost_observation(capture)
                self.assertEqual((cost['calls'], cost['phases']['preparation']['calls'], cost['priced_usd']), (2, 1, 3))
                spec = {'prelude': [{'id': 'step'}]}
                self.assertEqual(focused_evidence.prepared_case(capture, {'session_id': session}, spec)['preparation'], entry)
                self.assertEqual(ledger.scripted_outcome(capture, job)['kind'], 'complete')
                facts = {'version': episode_evidence.VERSION, 'root_session_id': session}
                with patch.object(episode_evidence.subprocess, 'run', return_value=Mock(stdout=json.dumps(facts))) as run:
                    self.assertEqual(episode_evidence.export(capture, {'session_id': session}, capture), facts)
                arguments = run.call_args.args[0]
                self.assertEqual(arguments[arguments.index('--ledger') + 1], str(ledger_path(capture)))
