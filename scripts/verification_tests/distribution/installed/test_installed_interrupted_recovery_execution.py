"""Exercise the released recovery corpus and refuse incomplete or unrelated interruption evidence."""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock
from uuid import uuid4

from linux_release.installed_cases import interrupted_recovery as case, recovery_capture as capture, recovery_corpus as corpus
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class InterruptedRecoveryTests(unittest.TestCase):
    def test_seed_requires_actual_corpus_and_fresh_profile(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            directory = root / 'profile'
            manifest, artifact = corpus.seed(directory)
            self.assertEqual(hashlib.sha256((directory / 'store.db').read_bytes()).hexdigest(), manifest['store_sha256'])
            self.assertEqual(artifact.stat().st_mode & 0o777, 0o600)
            before, name = corpus.stored(directory, manifest)
            self.assertEqual(before, 4)
            with self.assertRaises(CaseUnavailable):
                corpus.seed(directory)
            with self.assertRaises(CaseFailed):
                corpus.incompatible_copy(directory, manifest, before, 'wrong project', 'marker')
            corpus.incompatible_copy(directory, manifest, before, name, 'marker')
            self.assertEqual(corpus.stored(directory, manifest), (2147483647, 'marker'))
            with self.assertRaises(CaseFailed):
                corpus.stored(directory, {**manifest, 'session_id':str(uuid4())})
            bad = root / 'bad'
            bad.mkdir()
            for name in ['backup.zip','store.db']:
                (bad / name).symlink_to(corpus.CORPUS / name)
            (bad / 'MANIFEST.json').write_text(json.dumps({**manifest, 'store_sha256': '0' * 64}))
            with self.assertRaisesRegex(ValueError, 'digest'):
                corpus.seed(root / 'unused', bad)
            self.assertFalse((root / 'unused').exists())

    def test_retry_requires_reclaimed_partial_and_its_own_completed_snapshot(self):
        with tempfile.TemporaryDirectory() as temporary:
            recovery = Path(temporary)
            partial = recovery / '.backup-snapshot-partial'
            partial.mkdir()
            with self.assertRaisesRegex(CaseFailed, 'reclaim'):
                case.published(recovery, partial, {'revision':4}, 5)
            partial.rmdir()
            with self.assertRaisesRegex(CaseFailed, 'one newly'):
                case.published(recovery, partial, {'revision':4}, 5)
            ident = str(uuid4())
            (recovery / ident).mkdir()
            (recovery / ident / 'recovery.json').write_text('{}')
            record = {'snapshot':ident,'source':{'revision':4},'target':{'revision':5},'ready_at':'now'}
            descriptor = recovery / (ident + '.json')
            descriptor.write_text(json.dumps(record))
            with self.assertRaisesRegex(CaseFailed, 'payload disagree'):
                case.published(recovery, partial, record['source'], 5)
            (recovery / ident / 'recovery.json').write_text(json.dumps(record))
            self.assertEqual(case.published(recovery, partial, record['source'], 5)['id'], ident)
            for key, value in [('ready_at',''),('source',{}),('target',{'revision':6})]:
                descriptor.write_text(json.dumps({**record,key:value}))
                with self.subTest(key=key), self.assertRaises(CaseFailed):
                    case.published(recovery, partial, record['source'], 5)

    def test_restore_waits_for_archived_project_and_rejects_unrestored_marker(self):
        with mock.patch.object(corpus,'stored',side_effect=[CaseFailed('in progress'),(5,'original')]), \
                mock.patch.object(case.time,'sleep'):
            case.restored(Path('/unused'), {}, (5,'original'))
        with mock.patch.object(corpus,'stored',return_value=(5,'marker')), \
                mock.patch.object(case.time,'monotonic',side_effect=[0,1,76]), mock.patch.object(case.time,'sleep'), \
                self.assertRaisesRegex(CaseFailed,'did not recover'):
            case.restored(Path('/unused'), {}, (5,'original'))

    def test_unknown_destructive_input_fails_before_profile_access(self):
        for spec in ({}, {'format_version': True, 'fixture':'released-corpus-1.0.2'},
                     {'format_version':1,'fixture':'arbitrary'}):
            with self.subTest(spec=spec), self.assertRaisesRegex(ValueError, 'unknown'):
                case.run({'case_inputs':{'recovery':spec}})

    def test_no_owned_engine_cannot_be_interrupted(self):
        with tempfile.TemporaryDirectory() as temporary:
            fake_proc = Path(temporary)
            (fake_proc / 'not-a-pid').mkdir()
            with mock.patch.object(capture,'Path',return_value=fake_proc), self.assertRaises(CaseUnavailable):
                capture.captured_engines(SimpleNamespace(process=SimpleNamespace(pid=1)),None,(1,2,3))
