"""Behavioral regression tests for installed Linux qualification case guards."""
from __future__ import annotations

import copy
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release import installed_results
from linux_release.installed_cases import (
    desktop_a11y,
    desktop_a11y_media,
    desktop_ime_dead_keys,
    desktop_low_disk,
    desktop_portal_files,
    desktop_workflow_latency_gui,
    interrupted_recovery,
    lifecycle,
    notification_chat,
    performance,
    profile_observer,
    ui_adapter,
    update_source_panel,
    watch_exhaustion,
    workspace,
)
from linux_release.installed_cases.document_suite import raster, session as doc_session
from linux_release.installed_cases.native_package import development, helpers, native
from linux_release.installed_cases.parallel import workload
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable
from linux_release.support_matrix import CATALOG, expand, variants


class WatchExhaustionGuardTests(unittest.TestCase):
    def test_watch_exhaustion_sends_roots_and_requires_lower_and_restore_readback(self) -> None:
        binding = {
            'format_version': 1,
            'source_commit': '0' * 40,
            'artifact': {'id': 'native-deb-amd64', 'architecture': 'amd64', 'family': 'deb'},
            'environment_id': 'ubuntu-24.04-kvm',
            'variant_id': 'native',
            'case_inputs': {},
        }
        seen_payloads: list[dict] = []

        class StrictApp:
            observations = {
                'private_api_available': True,
                'capture_complete': True,
                'output_limit': False,
            }

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def request(self, method, path, payload=None):
                if method == 'GET' and path == '/health':
                    return {'status': 200, 'body': {'status': 'ok'}}
                if method == 'POST' and path == '/v1/projects':
                    seen_payloads.append(payload)
                    if set(payload) - {'name', 'roots', 'draft'}:
                        return {'status': 400, 'body': {'error': 'unknown field'}}
                    return {'status': 201, 'body': {'id': 'proj-1'}}
                if method == 'GET' and path == '/v1/projects/proj-1/source/workspace':
                    return {'status': 200, 'body': {'roots': [{'id': 'r1', 'watch': {'state': 'exhausted'}}]}}
                raise AssertionError(f'unexpected {method} {path}')

            def stop(self):
                pass

            def streams(self):
                return {'app-stdout': b'ok'}

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / 'ev'
            root.mkdir()
            # Lowering read-back mismatch must fail closed.
            reads = iter([524288, 99999, 524288])
            with (
                patch.dict(os.environ, {'PW_ALLOW_INOTIFY_SYSCTL': '1'}),
                patch.object(watch_exhaustion, '_read_max_watches', side_effect=lambda _p: next(reads)),
                patch.object(watch_exhaustion, '_write_max_watches'),
            ):
                res = watch_exhaustion.run_watch_exhaustion_recovery(
                    binding, root, app_factory=lambda _b: StrictApp(), low_limit=64, dir_count=4, poll_timeout=0.1,
                )
            self.assertEqual(res['status'], 'failed')
            self.assertFalse(seen_payloads)

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / 'ev'
            root.mkdir()
            # Restore read-back mismatch must fail and NOT report watches_restored=True.
            reads = iter([524288, 64, 64, 64])
            with (
                patch.dict(os.environ, {'PW_ALLOW_INOTIFY_SYSCTL': '1'}),
                patch.object(watch_exhaustion, '_read_max_watches', side_effect=lambda _p: next(reads)),
                patch.object(watch_exhaustion, '_write_max_watches'),
            ):
                res = watch_exhaustion.run_watch_exhaustion_recovery(
                    binding, root, app_factory=lambda _b: StrictApp(), low_limit=64, dir_count=4, poll_timeout=0.1,
                )
            self.assertEqual(res['status'], 'failed')
            self.assertEqual(len(seen_payloads), 1)
            self.assertIn('roots', seen_payloads[0])
            self.assertNotIn('path', seen_payloads[0])
            journal = json.loads((root / 'files/watch-exhaustion-recovery/execution.json').read_text())
            self.assertFalse(journal['observations']['watches_restored'])


class ContentAndTimingGuardTests(unittest.TestCase):
    def test_workspace_restore_compares_file_hash_against_seeded_bytes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            calls = []

            class FakeApp:
                def __init__(self, _binding):
                    self.observations = {
                        'engine_identity': {'pid': 100 + len(calls)},
                        'capture_complete': True,
                        'output_limit': False,
                    }
                    calls.append(self)

                def __enter__(self):
                    if len(calls) == 2:
                        # Mutate the seeded file on disk before second launch finishes.
                        seeded = next(root.rglob('*.txt'))
                        seeded.write_text('tampered content\n', encoding='utf-8')
                    return self

                def __exit__(self, *args):
                    return False

                def request(self, _m, _p, _payload=None):
                    return {'status': 200, 'body': {'store_revision': len(calls)}}

                def streams(self):
                    return {'stdout': b''}

            with (
                patch.object(workspace, 'InstalledApp', FakeApp),
                patch.object(workspace, 'interactive_window', return_value={'visible': True}),
                patch.object(workspace, 'run', return_value={'exit_code': 0, 'stdout': b''}),
                patch('linux_release.installed_cases.profile_observer.project_for_owned_root',
                      return_value={'project_id': 'p1', 'root_id': 'r1'}),
            ):
                status, obs, _ = workspace.restore_after_restart({'artifact': {'id': 'a'}}, root)
            self.assertEqual(status, 'failed')
            self.assertFalse(obs['fixture_intact'])

    def test_parallel_workload_rejects_same_filename_in_wrong_folder(self) -> None:
        class WrongFolderSurface:
            def __init__(self):
                self.queries = []

            def press(self, _name):
                pass

            def fill_search(self, query):
                self.queries.append(query)

            def labels(self):
                return ['Full scan finished']

            def labels_within(self, region):
                if region == 'Project root details':
                    return ['2,000 indexed']
                if region == 'Search results':
                    return ['File module_00/file_23.py 1m ago']
                return []

            def outline(self):
                return {}

        t = [0.0]

        def clock():
            t[0] += 1.0
            return t[0]

        with patch.object(workload, 'STEP_SECONDS', 2.0):
            res = workload.measure(WrongFolderSurface(), clock=clock, sleep=lambda _s: None)
        self.assertTrue(any('search-result-not-shown' in e for e in res['errors']))

    def test_ime_dead_keys_rejects_raw_prefix_with_composed_character(self) -> None:
        texts = iter(['', 'u00e8', 'u00e8\u00e8'])
        with (
            patch.object(desktop_ime_dead_keys, '_read_entry_text', side_effect=lambda _n: next(texts)),
            patch.object(desktop_ime_dead_keys, '_send_keysyms'),
            patch.object(desktop_ime_dead_keys.time, 'sleep'),
        ):
            with self.assertRaises(CaseFailed):
                desktop_ime_dead_keys._exercise_ime_preedit_and_commit(
                    object(), {}, 'xdotool', {'backend': 'ibus'},
                )

    def test_raster_session_rejects_duplicate_fixture_entries(self) -> None:
        def fake_verify(_turn, _provider, cases, **_kw):
            for _ in range(24):
                cases.append({'fixture': 'rotation-0.png', 'passed': True})

        def fake_recovery(_turn, _provider, cases, **_kw):
            for i in range(16):
                cases.append({'fixture': f'f{i}', 'passed': True})

        fake_app = MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.request.return_value = {'status': 200}
        fake_app.observations = {'capture_complete': True, 'output_limit': False}
        fake_app.streams.return_value = {}
        fake_provider = MagicMock()
        fake_provider.__enter__.return_value = fake_provider
        fake_provider.__exit__.return_value = False
        fake_provider.errors = []
        fake_turn = MagicMock()
        fake_turn.__enter__.return_value = fake_turn
        fake_turn.__exit__.return_value = False
        fake_turn.session_id = 's1'

        with (
            patch.object(doc_session, 'InstalledApp', return_value=fake_app),
            patch.object(doc_session, 'GuiToolTurn', return_value=fake_turn),
            patch.object(doc_session.DocumentProvider, 'gui', return_value=fake_provider),
            patch.object(doc_session.raster, 'language_profile', return_value='eng'),
            patch.object(doc_session.raster, 'verify', side_effect=fake_verify),
            patch.object(doc_session.recovery, 'verify', side_effect=fake_recovery),
        ):
            obs, _ = doc_session.qualify({}, {}, lambda b: b)
        self.assertFalse(obs['raster_and_recovery']['passed'])

    def test_soak_work_analogs_compares_equal_commands_or_whole_cycles(self) -> None:
        idle = {
            'engine_wakeups': 10,
            'samples': [{'engine_thread_wakeups': 10}, {'engine_thread_wakeups': 20}],
            'engine_work': {'counted_work': 0, 'undeclared_store_statements': 0,
                            'declared_store_statements_over_allowed': 0},
            'engine_work_reads': [{'periodic_wakes': {'heartbeat': 1}, 'periodic_period_ms': {'heartbeat': 1000},
                                   'periodic_peak_instances': {'heartbeat': 1}}],
        }
        recovery = {
            'engine_wakeups': 10,
            'samples': [{'cpu_ticks': 1, 'engine_thread_wakeups': 10}, {'cpu_ticks': 2, 'engine_thread_wakeups': 20}],
            'engine_work': {'process_launches': 0, 'source_change_flushes': 0},
            'engine_work_second_half': {'counted_work': 0, 'undeclared_store_statements': 0,
                                        'declared_store_statements_over_allowed': 0},
            'engine_work_reads': [{'periodic_wakes': {'heartbeat': 2}, 'periodic_period_ms': {'heartbeat': 1000},
                                   'periodic_peak_instances': {'heartbeat': 1}}],
        }
        # Two identical 4-command cycles where commands 0..3 have wildly different baseline costs [10, 100, 1000, 500].
        # Old code divided 500 by min(10, 100) = 50x false growth; cycle comparison yields exact 1.0!
        cycle = [10, 100, 1000, 500]
        soak = {
            'engine_wakeups_per_turn': cycle + cycle,
            'engine_cpu_ticks_per_turn': cycle + cycle,
            'engine_work_per_turn': [{'store_statements': v, 'process_launches': 1} for v in cycle + cycle],
        }
        with patch.object(performance, 'PERIODIC_REFERENCE', 'heartbeat'):
            analogs = performance.soak_work_analogs(idle, soak, recovery)
        self.assertEqual(analogs['soak.engine_wakeups_turn_growth'], 1.0)
        self.assertEqual(analogs['soak.store_statements_turn_growth'], 1.0)

    def test_notification_chat_starts_timer_after_submit(self) -> None:
        source_lines = Path(notification_chat.__file__).read_text(encoding='utf-8').splitlines()
        submit_idx = next(i for i, line in enumerate(source_lines) if 'turn.submit()' in line)
        started_idx = next(i for i, line in enumerate(source_lines) if 'started = time.monotonic()' in line)
        self.assertGreater(started_idx, submit_idx)


class EvidenceAndRestoreGuardTests(unittest.TestCase):
    def test_installed_results_rejects_shared_unmarked_file_and_accepts_marked_manual(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            proof_file = root / 'native.txt'
            proof_file.write_text('shared\n', encoding='utf-8')
            sha = hashlib.sha256(proof_file.read_bytes()).hexdigest()
            catalog = json.loads(CATALOG.read_text())
            env = catalog['environments'][0]
            env['architectures'] = [catalog['architectures'][0]['id']]
            env['installations'] = [catalog['installations'][0]['id']]
            catalog['environments'] = [env]
            catalog['architectures'] = catalog['architectures'][:1]
            catalog['installations'] = catalog['installations'][:1]
            catalog['capabilities'] = [catalog['capabilities'][0]]
            for key in ('mixed_capabilities', 'uniform_capabilities'):
                env['qualification']['scaling'][key] = [
                    c for c in env['qualification']['scaling'][key] if c == catalog['capabilities'][0]['id']
                ]
            src = 'a' * 40
            art = {'id': 'cand', 'installation': env['installations'][0],
                   'architecture': env['architectures'][0], 'source_commit': src,
                   'identity': {'kind': 'file', 'sha256': 'b' * 64}}
            final = {'format_version': 1, 'source_commit': src, 'artifacts': [art]}
            row = expand(catalog)[0]
            vlist = [{
                'id': v['id'], 'status': 'passed',
                'observed': {
                    'os_id': v['release']['os_ids'][0], 'version_id': v['release']['version_id'],
                    'snapshot': {'kind': v['release']['snapshot_kind'], 'channel': v['release']['channel'],
                                 'value': hashlib.sha256(v['release']['id'].encode()).hexdigest()},
                    'display_protocol': v['display']['protocol'], 'scales_percent': v['scales_percent'],
                },
            } for v in variants(env, row['capability'], {row['capability']})]

            # Unmarked shared file must be rejected.
            campaign = {**copy.deepcopy(final), 'results': [{
                'row_id': row['id'], 'source_commit': src, 'artifact_id': 'cand',
                'tier': row['tier'], 'execution': 'native', 'status': 'passed',
                'environment_facts': {k: 'v' for k in catalog['recorded_environment_facts']},
                'cases': [{'id': c, 'status': 'passed', 'evidence': [{'path': 'native.txt', 'sha256': sha}]}
                          for c in row['cases']],
                'variants': vlist,
            }]}
            rep = installed_results.admit(catalog, campaign, final, src, root)
            self.assertFalse(rep['accepted'])

            # Explicitly marked shared_manual evidence is accepted.
            for case in campaign['results'][0]['cases']:
                case['evidence'][0]['shared_manual'] = True
            rep2 = installed_results.admit(catalog, campaign, final, src, root)
            self.assertTrue(rep2['accepted'])

    def test_a11y_media_fails_when_animation_restore_fails(self) -> None:
        fake_app = MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {'session': {}, 'capture_complete': True, 'output_limit': False}
        fake_app.streams.return_value = {}
        set_calls = []

        def fake_set(_session, _schema, _key, value, **_kw):
            set_calls.append(value)
            if len(set_calls) == 5:
                raise CaseUnavailable('dconf-restore-failed')

        diffs = iter([[{'changed_pixels': 10}], [{'changed_pixels': 0}]])
        with (
            patch.object(desktop_a11y, 'require_owned_guest'),
            patch.object(desktop_a11y, 'graphical_session', return_value={}),
            patch.object(desktop_a11y, '_gsettings_get', return_value='true'),
            patch.object(desktop_a11y, '_gsettings_set', side_effect=fake_set),
            patch.object(desktop_a11y_media, 'wait_for_portal_boolean', side_effect=[True, False]),
            patch.object(desktop_a11y, 'InstalledApp', return_value=fake_app),
            patch.object(desktop_a11y, 'interactive_window', return_value={'visible': True}),
            patch.object(desktop_a11y, '_capture_frame_diffs', side_effect=lambda *a, **kw: next(diffs)),
        ):
            with self.assertRaises(CaseFailed):
                desktop_a11y_media._run_reduced_motion({
                    'reduced_motion_animator': lambda _app: MagicMock(__enter__=lambda s: None, __exit__=lambda *a: False),
                })

    def test_native_command_converts_wait_timeout_to_case_unavailable(self) -> None:
        fake_proc = MagicMock()
        fake_proc.pid = 99999
        fake_proc.stdout.fileno.return_value = 10
        fake_proc.stderr.fileno.return_value = 11
        fake_proc.wait.side_effect = [subprocess.TimeoutExpired(['echo'], 1), 0]

        class EmptySelector:
            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def register(self, *_args):
                pass

            def get_map(self):
                return {}

        with (
            patch.object(native.subprocess, 'Popen', return_value=fake_proc),
            patch.object(native.selectors, 'DefaultSelector', return_value=EmptySelector()),
            patch.object(native.os, 'set_blocking'),
            patch.object(native.os, 'killpg'),
        ):
            with self.assertRaises(CaseUnavailable):
                native.command(['echo'])

    def test_interrupted_recovery_incompatible_copy_mutates_artifact_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            db = d / 'store.db'
            conn = sqlite3.connect(db)
            conn.execute('CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT)')
            conn.execute('CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT)')
            conn.execute("INSERT INTO projects VALUES ('p1', 'orig')")
            conn.execute("INSERT INTO sessions VALUES ('s1', 'p1')")
            conn.execute('PRAGMA user_version=5')
            conn.commit()
            conn.close()
            art = d / 'artifact.txt'
            art.write_bytes(b'original-bytes')
            manifest = {'project_id': 'p1', 'session_id': 's1'}
            interrupted_recovery.incompatible_copy(d, manifest, 5, 'orig', 'm1', artifact=art)
            self.assertNotEqual(art.read_bytes(), b'original-bytes')

    def test_low_items_guards(self) -> None:
        # lifecycle.state treats zombie 'Z' as dead (None)
        with patch.object(Path, 'read_text', return_value='123 (pw) Z 1 1 1 0 -1 0 0 0 0 0 0 0 0 20 0 1 0 4242 0'):
            self.assertIsNone(lifecycle.state({'pid': 123, 'start_ticks': '4242'}))

        # native_store_facts rejects bare 'sha256-' without a hash value
        self.assertFalse(development.native_store_facts(
            '/nix/store/x',
            {'store_exit_code': 0, 'store_stdout': json.dumps({'/nix/store/x': {'narHash': 'sha256-'}})},
        ))

        # profile_observer distinguishes bool True from int 1
        with tempfile.TemporaryDirectory() as tmp:
            conn = sqlite3.connect(Path(tmp) / 'db.sqlite')
            conn.execute('CREATE TABLE messages (session_id TEXT, role TEXT, tool_calls_json TEXT, tool_result_json TEXT)')
            sid = '00000000-0000-0000-0000-000000000001'
            conn.execute(
                "INSERT INTO messages VALUES (?, 'assistant', ?, NULL)",
                (sid, json.dumps([{'id': 'c1', 'name': 'command', 'args': {'flag': 1}}])),
            )
            conn.commit()
            conn.close()
            with patch.object(profile_observer, '_database', return_value=sqlite3.connect(Path(tmp) / 'db.sqlite')):
                self.assertEqual(profile_observer.fixture_call_ids(object(), sid, 'command', {'flag': True}), set())
                self.assertEqual(profile_observer.fixture_call_ids(object(), sid, 'command', {'flag': 1}), {'c1'})

        # ui_adapter.GuiToolTurn cleans up provider if __enter__ fails after adding it
        removed = []
        turn = ui_adapter.GuiToolTurn(object(), SimpleNamespace(), Path('/tmp'))
        with (
            patch.object(ui_adapter, 'add_litellm_provider_via_ui', return_value=('lbl-1', {'provider_id': 'p1'}, {})),
            patch.object(ui_adapter, 'select_discovered_model_via_ui', side_effect=CaseFailed('boom')),
            patch.object(ui_adapter, 'remove_provider_via_ui', side_effect=lambda _a, lbl: removed.append(lbl)),
        ):
            with self.assertRaises(CaseFailed):
                turn.__enter__()
        self.assertEqual(removed, ['lbl-1'])
        self.assertIsNone(turn.provider_label)
