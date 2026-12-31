"""Behavioral regression tests for installed Linux qualification case guards."""
from __future__ import annotations

import copy
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import struct
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release import installed_results, pacman_publication, repository_transaction
from linux_release.campaign import guests
from linux_release.installed_cases import (
    app as installed_app,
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
from linux_release.installed_cases.document_suite import raster, recovery as doc_recovery, session as doc_session
from linux_release.installed_cases.native_package import development, distribution, helpers, native
from linux_release.installed_cases.parallel import workload
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable
from linux_release.support_matrix import CATALOG, expand, variants


def _watch_binding() -> dict:
    return {
        'format_version': 1,
        'source_commit': '0' * 40,
        'artifact': {'id': 'native-deb-amd64', 'architecture': 'amd64', 'family': 'deb'},
        'environment_id': 'ubuntu-24.04-kvm',
        'variant_id': 'native',
        'case_inputs': {},
    }


def _make_strict_watch_app(seen_payloads: list[dict]):
    class StrictApp:
        def __init__(self):
            self.observations = {
                'private_api_available': True,
                'capture_complete': True,
                'output_limit': False,
            }
            self._ws_polls = 0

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
                self._ws_polls += 1
                if self._ws_polls == 1:
                    watch = {'watch_limit_reached': True, 'unwatched_directories': 2, 'state': 'partial'}
                else:
                    watch = {'watch_limit_reached': False, 'unwatched_directories': 0, 'state': 'live'}
                return {'status': 200, 'body': {'roots': [{'id': 'r1', 'watch': watch}]}}
            raise AssertionError(f'unexpected {method} {path}')

        def stop(self):
            pass

        def streams(self):
            return {'app-stdout': b'ok'}

    return StrictApp


class WatchExhaustionGuardTests(unittest.TestCase):
    def test_watch_exhaustion_sends_roots_payload(self) -> None:
        seen_payloads: list[dict] = []
        StrictApp = _make_strict_watch_app(seen_payloads)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / 'ev'
            root.mkdir()
            reads = iter([524288, 64, 524288, 524288])
            with patch.dict(os.environ, {'PW_ALLOW_INOTIFY_SYSCTL': '1'}):
                res = watch_exhaustion.run_watch_exhaustion_recovery(
                    _watch_binding(), root, app_factory=lambda _b: StrictApp(), low_limit=64, dir_count=4,
                    poll_timeout=0.1, read_watches=lambda _p: next(reads), write_watches=lambda *_a, **_k: None,
                )
            self.assertEqual(res['status'], 'passed')
            self.assertEqual(len(seen_payloads), 1)
            self.assertIn('roots', seen_payloads[0])
            self.assertNotIn('path', seen_payloads[0])

    def test_watch_exhaustion_fails_when_lower_readback_mismatches(self) -> None:
        seen_payloads: list[dict] = []
        StrictApp = _make_strict_watch_app(seen_payloads)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / 'ev'
            root.mkdir()
            reads = iter([524288, 99999, 524288])
            with patch.dict(os.environ, {'PW_ALLOW_INOTIFY_SYSCTL': '1'}):
                res = watch_exhaustion.run_watch_exhaustion_recovery(
                    _watch_binding(), root, app_factory=lambda _b: StrictApp(), low_limit=64, dir_count=4,
                    poll_timeout=0.1, read_watches=lambda _p: next(reads), write_watches=lambda *_a, **_k: None,
                )
            self.assertEqual(res['status'], 'failed')
            self.assertFalse(seen_payloads)

    def test_watch_exhaustion_fails_when_restore_readback_mismatches(self) -> None:
        seen_payloads: list[dict] = []
        StrictApp = _make_strict_watch_app(seen_payloads)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / 'ev'
            root.mkdir()
            reads = iter([524288, 64, 64, 64])
            with patch.dict(os.environ, {'PW_ALLOW_INOTIFY_SYSCTL': '1'}):
                res = watch_exhaustion.run_watch_exhaustion_recovery(
                    _watch_binding(), root, app_factory=lambda _b: StrictApp(), low_limit=64, dir_count=4,
                    poll_timeout=0.1, read_watches=lambda _p: next(reads), write_watches=lambda *_a, **_k: None,
                )
            self.assertEqual(res['status'], 'failed')
            journal = json.loads((root / 'files/watch-exhaustion-recovery/execution.json').read_text())
            self.assertFalse(journal['observations']['watches_restored'])


class LowDiskAndContentGuardTests(unittest.TestCase):
    def test_desktop_low_disk_reads_exit_code_from_real_stop(self) -> None:
        import threading
        # Construct real InstalledApp instances whose real stop() records observations['exit_code'].
        apps = []

        class TestApp(installed_app.InstalledApp):
            def __init__(self, binding, timeout=30):
                idx = len(apps)
                self.binding = binding
                self.process = SimpleNamespace(pid=99990 + idx, poll=lambda i=idx: -11 if i == 1 else 0)
                self.observations = {}
                self._streams = {'stdout': b'', 'stderr': b''}
                self._readers = []
                self._overflow = threading.Event()
                self.api = SimpleNamespace(request=lambda m, p, payload=None: {'status': 200, 'body': {'status': 'ok'}})
                apps.append(self)

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def require_engine(self):
                return None

        with tempfile.TemporaryDirectory() as tmp:
            tmpfs_dir = Path(tmp) / 'lowfs'
            tmpfs_dir.mkdir()
            ballast = tmpfs_dir / 'ballast.bin'
            ballast.write_bytes(b'x')
            with (
                patch.object(installed_app, 'stop_stack'),
                patch.object(desktop_low_disk, 'InstalledApp', TestApp),
                patch.object(desktop_low_disk, 'interactive_window', return_value={'visible': True}),
                patch.object(desktop_low_disk, '_mount_bounded_tmpfs', return_value=(False, ['mount'])),
                patch.object(desktop_low_disk, '_unmount_bounded_tmpfs', return_value={'unmounted': True}),
                patch.object(desktop_low_disk, '_find_sqlite_databases', return_value=[tmpfs_dir / 'store.db']),
                patch.object(desktop_low_disk, '_check_sqlite_integrity', return_value=[{'path': 'store.db', 'ok': True}]),
                patch.object(desktop_low_disk, '_fill_to_enospc',
                             return_value={'enospc_hit': True, 'free_bytes_after_fill': 0, 'ballast_path': str(ballast)}),
            ):
                res = desktop_low_disk.execute_low_and_full_disk(
                    {'artifact': {'id': 'a'}, 'source_commit': '0' * 40, 'environment_id': 'e', 'variant_id': 'v'},
                    Path(tmp) / 'ev',
                )
        self.assertEqual(res['status'], 'failed')
        self.assertEqual(apps[1].observations['exit_code'], -11)
        self.assertNotIn('returncode', apps[1].observations)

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

    def test_parallel_workload_checks_whole_path_parts_and_opens_row_when_location_hidden(self) -> None:
        class WrongFolderListItemSurface:
            def press(self, _name):
                pass

            def fill_search(self, _query):
                pass

            def labels(self):
                return ['Full scan finished']

            def items_within(self, region):
                if region == 'Search results':
                    return [['File file_23.py 2d ago', 'module_1']]
                return []

            def labels_within(self, region):
                if region == 'Project root details':
                    return ['2,000 indexed']
                if region == 'Search results':
                    return ['File file_23.py 2d ago']
                return []

            def outline(self):
                return []

        t = [0.0]

        def clock():
            t[0] += 1.0
            return t[0]

        with patch.object(workload, 'STEP_SECONDS', 2.0):
            res = workload.measure(WrongFolderListItemSurface(), clock=clock, sleep=lambda _s: None)
        self.assertTrue(any('search-result-not-shown' in e for e in res['errors']))

        class HiddenLocationSurface:
            def __init__(self, opened_path_override: str | None = None):
                self.opened_path_override = opened_path_override
                self.pressed: list[str] = []
                self.query = ''
                self.opened = ''

            def press(self, name):
                self.pressed.append(name)
                if name.startswith('File '):
                    self.opened = self.opened_path_override or self.query.split()[-1]

            def fill_search(self, query):
                self.query = query
                self.opened = ''

            def labels(self):
                out = ['Full scan finished']
                if self.opened:
                    out.append(self.opened)
                return out

            def labels_within(self, region):
                if region == 'Project root details':
                    return ['2,000 indexed']
                if region == 'Search results':
                    if not self.query:
                        return ['fixture']
                    wanted = self.query.split()[-1].split('/')[-1]
                    return [f'File {wanted} 2d ago']
                return []

            def outline(self):
                return []

        t2 = [0.0]

        def clock2():
            t2[0] += 0.5
            return t2[0]

        # Hidden location column: opens row and accepts exact path.
        ok_surface = HiddenLocationSurface()
        with patch.object(workload, 'STEP_SECONDS', 2.0):
            ok_res = workload.measure(ok_surface, clock=clock2, sleep=lambda _s: None)
        self.assertEqual(ok_res['errors'], [])
        self.assertIn('File file_23.py 2d ago', ok_surface.pressed)

        # Hidden location column: opened row shows wrong module (module_1 instead of module_17) -> fails.
        bad_surface = HiddenLocationSurface(opened_path_override='module_1/file_23.py')
        with patch.object(workload, 'STEP_SECONDS', 2.0):
            bad_res = workload.measure(bad_surface, clock=clock2, sleep=lambda _s: None)
        self.assertTrue(any('search-result-path-mismatch' in e for e in bad_res['errors']))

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

    def test_raster_verify_and_session_qualify_accept_real_fixtures_and_reject_duplicates(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ui = SimpleNamespace(workspace=Path(tmp))
            cases: list[dict] = []
            rejection_codes = iter(['IMAGE_CORRUPTED', 'IMAGE_CORRUPTED', 'IMAGE_DIMENSIONS_EXCEEDED'])

            def fake_submit(_turn, _provider, _tool, _args):
                return (
                    {'outcome': 'rejected', 'idle': True, 'codes': [next(rejection_codes)], 'call_id': 'c1', 'message_id': 'm1'},
                    {},
                )

            def fake_read_image(_turn, _provider, path, size):
                if path.name == 'blank.png':
                    return {'passed': True, 'text': ''}
                if path.name == 'rotation-0.png':
                    return {'passed': True, 'text': raster.LANGUAGES['eng']}
                lang = path.stem.split('-')[-1] if path.stem.startswith('language-') else 'eng'
                return {'passed': True, 'text': raster.LANGUAGES.get(lang, raster.LANGUAGES['eng'])}

            last_text = [raster.LANGUAGES['eng']]

            def fake_recognize(_binding, _pgm, _size, language):
                if language in raster.LANGUAGES:
                    last_text[0] = raster.LANGUAGES[language]
                text = last_text[0]
                return {'language': language, 'words': [{'text': text}], 'text': text}

            def fake_decode(raw):
                width, height = struct.unpack('>II', raw[16:24])
                return f'P5\n{width} {height}\n255\n'.encode() + bytes(width * height)

            with (
                patch.object(doc_recovery, 'submit', side_effect=fake_submit),
                patch.object(raster, 'read_image', side_effect=fake_read_image),
                patch.object(raster, 'recognize', side_effect=fake_recognize),
            ):
                raster.verify(ui, None, {}, 'eng+deu+fra+spa+rus+ara+chi_sim+jpn', cases, fake_decode)
            self.assertEqual([row.get('fixture') for row in cases], raster.EXPECTED_FIXTURES)
            self.assertTrue(all(row['passed'] for row in cases))

        def fake_verify_dup(_turn, _provider, cases, **_kw):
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
            patch.object(doc_session.raster, 'verify', side_effect=fake_verify_dup),
            patch.object(doc_session.recovery, 'verify', side_effect=fake_recovery),
        ):
            obs, _ = doc_session.qualify({}, {}, lambda b: b)
        self.assertFalse(obs['raster_and_recovery']['passed'])

    def test_soak_work_analogs_compares_equal_commands_and_requires_over_four_turns(self) -> None:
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

        # 3 or 4 turns must not be judged because commands cannot be paired.
        for short_len in (3, 4):
            short_soak = {
                'engine_wakeups_per_turn': cycle[:short_len],
                'engine_cpu_ticks_per_turn': cycle[:short_len],
                'engine_work_per_turn': [{'store_statements': v, 'process_launches': 1} for v in cycle[:short_len]],
            }
            with patch.object(performance, 'PERIODIC_REFERENCE', 'heartbeat'):
                with self.assertRaises(ValueError):
                    performance.soak_work_analogs(idle, short_soak, recovery)

    def test_notification_chat_sleeps_five_seconds_after_six_second_submit(self) -> None:
        now = [100.0]
        sleeps: list[float] = []

        def fake_monotonic() -> float:
            return now[0]

        def fake_sleep(seconds: float) -> None:
            sleeps.append(seconds)
            now[0] += seconds

        class SlowSubmitTurn:
            session_id = 's-1'

            def __init__(self, *_a, **_kw):
                pass

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def submit(self):
                # Submission itself takes 6 seconds before the turn starts waiting.
                now[0] += 6.0

        class FakeProvider:
            errors: list[str] = []

            def __init__(self):
                self.finished = SimpleNamespace(wait=lambda _t: True)
                self.release = SimpleNamespace(set=lambda: None)

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

        fake_ui = MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        fake_ui.__exit__.return_value = False
        fake_ui._x11_session_env.return_value = {'DISPLAY': ':99'}
        fake_ui._active_x11_window.return_value = 'other-win'
        fake_ui.api = SimpleNamespace(ROLE_ENTRY=1)
        fake_bus = MagicMock()
        fake_bus.events.return_value = []
        obs = {'initial': {'interactive_window': {'ui_identity': {'pid': 1}}}}

        with (
            patch.object(notification_chat, 'DesktopUI', return_value=fake_ui),
            patch.object(notification_chat.shutil, 'which', return_value='/usr/bin/xdotool'),
            patch.object(notification_chat, '_HeldCompletion', FakeProvider),
            patch.object(notification_chat, 'GuiToolTurn', SlowSubmitTurn),
            patch.object(notification_chat, '_background_owned_window', return_value='owned-win'),
            patch.object(notification_chat, '_finished_notice', return_value={'id': 7}),
            patch.object(notification_chat, '_await_activated_chat'),
            patch.object(notification_chat.subprocess, 'run', return_value=SimpleNamespace(stdout='12345\n')),
            patch.object(notification_chat.time, 'monotonic', side_effect=fake_monotonic),
            patch.object(notification_chat.time, 'sleep', side_effect=fake_sleep),
        ):
            notification_chat.notification_chat(MagicMock(), fake_bus, obs)
        self.assertTrue(any(s >= 5.0 for s in sleeps), f'expected >=5s sleep after 6s submit, got {sleeps}')


class EvidenceAndRestoreGuardTests(unittest.TestCase):
    def _single_row_fixture(self):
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
        vspecs = variants(env, row['capability'], {row['capability']})
        return catalog, env, src, art, final, row, vspecs

    def test_guests_execute_with_real_admit_accepts_passing_target_and_refuses_other_case_journal(self) -> None:
        catalog, env, src, art, final, row, vspecs = self._single_row_fixture()
        vspec = vspecs[0]
        tree = 'c' * 40
        target_id = 'guest-1'
        snap = {
            'kind': vspec['release']['snapshot_kind'],
            'channel': vspec['release']['channel'],
            'value': hashlib.sha256(vspec['release']['id'].encode()).hexdigest(),
        }
        target_def = {
            'id': target_id, 'host': '127.0.0.1', 'port': 2222, 'user': 'tester',
            'identity_file': '/tmp/key', 'known_hosts': '/tmp/kh', 'checkout': '/tmp/repo',
            'runtime_bin_dirs': ['/usr/bin'], 'artifact_id': art['id'], 'environment_id': env['id'],
            'final_artifacts': '/tmp/final.json', 'file_root': '/tmp/files', 'install_root': '/opt/pw',
            'output': '/tmp/out', 'nix_program': None, 'case_inputs': None,
            'variant_id': vspec['id'], 'snapshot': snap, 'input_adapter': None,
        }
        plan = {'format_version': guests.PLAN_FORMAT_VERSION, 'source_commit': src, 'driver_tree': tree, 'targets': [target_def]}

        def build_leaf(output_dir: Path, *, swap_case_journal: bool) -> Path:
            leaf = output_dir / target_id / 'leaf'
            ev_root = leaf / 'evidence'
            ev_root.mkdir(parents=True)
            cases = []
            for idx, cid in enumerate(row['cases']):
                jpath = ev_root / row['capability'] / cid / 'execution.json'
                jpath.parent.mkdir(parents=True, exist_ok=True)
                journal = {
                    'format_version': 1, 'source_commit': src, 'artifact': art,
                    'environment_id': env['id'], 'variant_id': vspec['id'],
                    'capability': row['capability'], 'case': cid, 'status': 'passed', 'observations': {},
                }
                raw = (json.dumps(journal, sort_keys=True) + '\n').encode('utf-8')
                jpath.write_bytes(raw)
                cases.append({
                    'id': cid, 'status': 'passed',
                    'evidence': [{'path': f"{row['capability']}/{cid}/execution.json",
                                  'sha256': hashlib.sha256(raw).hexdigest()}],
                })
            if swap_case_journal and len(cases) >= 2:
                cases[0]['evidence'] = copy.deepcopy(cases[1]['evidence'])
            vlist = [{
                'id': vspec['id'], 'status': 'passed',
                'observed': {
                    'os_id': vspec['release']['os_ids'][0], 'version_id': vspec['release']['version_id'],
                    'snapshot': snap, 'display_protocol': vspec['display']['protocol'],
                    'scales_percent': vspec['scales_percent'],
                },
            }]
            campaign = {**copy.deepcopy(final), 'results': [{
                'row_id': row['id'], 'source_commit': src, 'artifact_id': art['id'],
                'tier': row['tier'], 'execution': 'native', 'status': 'passed',
                'environment_facts': {k: 'v' for k in catalog['recorded_environment_facts']},
                'cases': cases, 'variants': vlist,
            }]}
            (leaf / 'campaign.json').write_text(json.dumps(campaign))
            (leaf / 'environment-facts.json').write_text('{}')
            (leaf / 'variant.json').write_text(json.dumps({'variant': {'id': vspec['id']}}))
            # Target-level execution.json request file (no capability/case fields).
            (leaf / 'execution.json').write_text(json.dumps({
                'format_version': 1, 'execution_nonce': '0' * 32, 'variant_id': vspec['id'],
            }))
            (output_dir / target_id / 'execution-request.json').write_text(json.dumps({
                'format_version': 1, 'variant_id': vspec['id'],
            }))
            return leaf

        # Complete passing target through guests.execute with REAL admit is accepted.
        with tempfile.TemporaryDirectory() as tmp:
            out_ok = Path(tmp) / 'ok'
            with patch.object(guests, 'run_guest', side_effect=lambda t, s, tr, o: build_leaf(o, swap_case_journal=False)):
                rep = guests.execute(plan, final, catalog, out_ok)
            self.assertTrue(rep['accepted'], rep)

        # Journal of another case is refused by REAL admit.
        if len(row['cases']) >= 2:
            with tempfile.TemporaryDirectory() as tmp:
                out_bad = Path(tmp) / 'bad'
                with patch.object(guests, 'run_guest', side_effect=lambda t, s, tr, o: build_leaf(o, swap_case_journal=True)):
                    rep_bad = guests.execute(plan, final, catalog, out_bad)
                self.assertFalse(rep_bad['accepted'])

    def test_portal_files_fails_when_small_screen_not_reached_or_not_restored_and_preserves_primary_error(self) -> None:
        fake_app = MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {'session': {'Type': 'x11', 'Display': ':99'}}

        # 1. Screen size not reached -> CaseFailed.
        xrandr_not_reached = [
            SimpleNamespace(returncode=0, stdout='Screen 0: current 1920 x 1080\n   800x600 60.0\n'),
            SimpleNamespace(returncode=0, stdout=''),
            SimpleNamespace(returncode=0, stdout='Screen 0: current 1920 x 1080\n'),
            SimpleNamespace(returncode=0, stdout=''),
            SimpleNamespace(returncode=0, stdout='Screen 0: current 1920 x 1080\n'),
        ]
        with (
            patch.dict(os.environ, {'DISPLAY': ':99', 'XDG_SESSION_TYPE': 'x11'}),
            patch.object(desktop_portal_files.shutil, 'which', side_effect=lambda name: f'/usr/bin/{name}'),
            patch.object(desktop_portal_files, 'InstalledApp', return_value=fake_app),
            patch.object(desktop_portal_files, 'session_environment', return_value={'DISPLAY': ':99'}),
            patch.object(desktop_portal_files, '_check_portal_available'),
            patch.object(desktop_portal_files.subprocess, 'run', side_effect=xrandr_not_reached),
            patch.object(desktop_portal_files.time, 'sleep'),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                desktop_portal_files._verify_small_screen_geometry_and_folder_return({})
            self.assertIn('800x600', str(ctx.exception))

        # 2. Primary error without observations + xrandr timeout in finally -> preserves primary error & creates observations.
        def xrandr_then_timeout(cmd, **_kw):
            if '-s' in cmd and '1920x1080' in cmd:
                raise subprocess.TimeoutExpired(cmd, 5)
            if '-s' in cmd and '800x600' in cmd:
                return SimpleNamespace(returncode=0, stdout='')
            return SimpleNamespace(returncode=0, stdout='Screen 0: current 1920 x 1080\n   800x600 60.0\n')

        with (
            patch.dict(os.environ, {'DISPLAY': ':99', 'XDG_SESSION_TYPE': 'x11'}),
            patch.object(desktop_portal_files.shutil, 'which', side_effect=lambda name: f'/usr/bin/{name}'),
            patch.object(desktop_portal_files, 'InstalledApp', return_value=fake_app),
            patch.object(desktop_portal_files, 'session_environment', return_value={'DISPLAY': ':99'}),
            patch.object(desktop_portal_files, '_check_portal_available'),
            patch.object(desktop_portal_files.subprocess, 'run', side_effect=xrandr_then_timeout),
            patch.object(desktop_portal_files.time, 'sleep'),
        ):
            with self.assertRaises(CaseFailed) as ctx2:
                desktop_portal_files._verify_small_screen_geometry_and_folder_return({})
            self.assertIn('800x600', str(ctx2.exception))
            self.assertIsInstance(getattr(ctx2.exception, 'observations', None), dict)
            self.assertIn('restore_mode_probe', ctx2.exception.observations)

    def test_a11y_media_fails_when_animation_restore_fails_and_creates_observations(self) -> None:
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

        # Primary error without observations gets observations created with restore_animations_probe.
        set_calls2 = []

        def fail_on_restore(_session, _schema, _key, value, **_kw):
            set_calls2.append(value)
            if len(set_calls2) >= 2:
                raise CaseUnavailable('restore-failed')

        with (
            patch.object(desktop_a11y, 'require_owned_guest'),
            patch.object(desktop_a11y, 'graphical_session', return_value={}),
            patch.object(desktop_a11y, '_gsettings_get', return_value='true'),
            patch.object(desktop_a11y, '_gsettings_set', side_effect=fail_on_restore),
            patch.object(desktop_a11y_media, 'wait_for_portal_boolean', side_effect=CaseFailed('portal-stuck')),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                desktop_a11y_media._run_reduced_motion({})
            self.assertEqual(str(ctx.exception), 'portal-stuck')
            self.assertIsInstance(getattr(ctx.exception, 'observations', None), dict)
            self.assertIn('restore_animations_probe', ctx.exception.observations)

    def test_distribution_interrupted_publication_uses_real_publish_and_interrupts_before_pointer(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            for family, pub_mod in (('deb', repository_transaction), ('pacman', pacman_publication)):
                with self.subTest(family=family):
                    fwork = work / family
                    fwork.mkdir()

                    def fake_assemble(fam, src, arch, ver, full_ver, dst, cat):
                        dst.mkdir(parents=True, exist_ok=True)
                        raw = ver.encode('utf-8')
                        (dst / 'p.pkg').write_bytes(raw)
                        digest = hashlib.sha256(raw).hexdigest()
                        return {
                            'family': fam,
                            'channel': 'preview',
                            'architecture': arch,
                            'version': ver,
                            'source_commit': 'a' * 40,
                            'inventory_sha256': digest,
                            'signing_generation': 1,
                            'key_fingerprint': 'A' * 40,
                            'rehearsal': True,
                            'packages': [{'file': 'p.pkg'}],
                            'objects': [{'path': 'p.pkg', 'sha256': digest}],
                        }

                    def call_real_publish(fam, rec, dst, st, orig, cat, prev, mode='publish'):
                        return pub_mod.publish(rec, dst, st, orig, cat, prev, rehearsal=True, operation=mode)

                    def fake_pacman_stage(rec, d, st, u, c, r):
                        from linux_release.repository_operations import encoded, identity as gen_id
                        gen_dir = st / 'generations' / gen_id(rec)
                        gen_dir.mkdir(parents=True, exist_ok=True)
                        (gen_dir / 'generation.json').write_bytes(encoded(rec))
                        return None, gen_dir

                    patches = [
                        patch.object(distribution, 'ephemeral', return_value=fwork / 'cat'),
                        patch.object(distribution, 'serve', return_value=MagicMock(
                            __enter__=lambda s: ('https://127.0.0.1:9', None), __exit__=lambda *a: False)),
                        patch.object(distribution, '_build_fixture', side_effect=lambda f, d, v: (d, 'x86_64', v)),
                        patch.object(distribution, '_assemble', side_effect=fake_assemble),
                        patch.object(distribution, '_publish', side_effect=call_real_publish),
                        patch.object(distribution, '_install'),
                        patch.object(distribution, '_installed_payload', return_value='0.0.2'),
                        patch.object(pub_mod, 'admit'),
                        patch.object(pub_mod, 'activate', side_effect=lambda *a, **kw: a[2].mkdir(parents=True, exist_ok=True)),
                    ]
                    if family == 'deb':
                        patches.extend([
                            patch.object(pub_mod, 'selection', return_value=({'fingerprint': 'A' * 40}, b'pub')),
                            patch.object(pub_mod, 'archive_trust'),
                            patch.object(pub_mod, 'configuration', return_value='deb https://example/ preview main\n'),
                        ])
                    else:
                        patches.append(patch.object(pub_mod, 'stage', side_effect=fake_pacman_stage))
                    with patch.object(distribution, 'ORIGIN_PLACEHOLDER', 'https://127.0.0.1:9'):
                        from contextlib import ExitStack
                        with ExitStack() as stack:
                            for p in patches:
                                stack.enter_context(p)
                            obs = distribution._case_interrupted_publication(family, fwork)
                    self.assertTrue(obs.get('interrupted_before_pointer_change'))
                    self.assertTrue(obs.get('pointer_preserved_generation'))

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

    def test_interrupted_recovery_run_fails_when_restore_leaves_artifact_damaged(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            cfg = home / '.config/paintedwolf'
            cfg.mkdir(parents=True)
            db = cfg / 'store.db'
            conn = sqlite3.connect(db)
            conn.execute('CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT)')
            conn.execute('CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT)')
            conn.execute("INSERT INTO projects VALUES ('p1', 'orig')")
            conn.execute("INSERT INTO sessions VALUES ('s1', 'p1')")
            conn.execute('PRAGMA user_version=5')
            conn.commit()
            conn.close()
            art = cfg / 'artifact.txt'
            art.write_bytes(b'original-bytes')
            manifest = {
                'app_version': '1.0.2', 'store_sha256': '0' * 64,
                'project_id': 'p1', 'session_id': 's1',
                'schema_identity': {'revision': 5},
            }
            stored_values = iter([(5, 'orig'), (6, 'orig'), (6, 'orig'), (6, 'orig')])
            fake_app = MagicMock()
            fake_app.__enter__.return_value = fake_app
            fake_app.__exit__.return_value = False
            fake_app.request.return_value = {'status': 200}
            fake_app.observations = {'engine_identity': {'pid': 1, 'start_time_ticks': 10}}
            fake_app.streams.return_value = {}
            fake_ui = MagicMock()
            fake_ui.__enter__.return_value = fake_ui
            fake_ui.__exit__.return_value = False
            binding = {'case_inputs': {'recovery': {'format_version': 1, 'fixture': 'released-corpus-1.0.2'}}}
            with (
                patch.object(Path, 'home', return_value=home),
                patch.object(interrupted_recovery, 'require_owned_guest'),
                patch.object(interrupted_recovery, 'seed', return_value=(manifest, art)),
                patch.object(interrupted_recovery, 'stored', side_effect=lambda _d, _m: next(stored_values)),
                patch.object(interrupted_recovery, 'interrupt', return_value=(None, {'ok': True})),
                patch.object(interrupted_recovery, 'InstalledApp', return_value=fake_app),
                patch.object(interrupted_recovery, 'interactive_window', return_value={'visible': True}),
                patch.object(interrupted_recovery, 'published', return_value={'id': 'snap-1'}),
                patch.object(interrupted_recovery, 'process_identity', return_value={'start_time_ticks': 99}),
                patch.object(interrupted_recovery, 'DesktopUI', return_value=fake_ui),
                patch.object(interrupted_recovery, 'restored'),
            ):
                # Restore did not restore art's bytes back to b'original-bytes' -> run MUST raise CaseFailed.
                with self.assertRaises(CaseFailed):
                    interrupted_recovery.run(binding)


class IndividualLowItemGuardTests(unittest.TestCase):
    def test_lifecycle_state_treats_zombie_as_dead(self) -> None:
        # Field 0 after ') ' is state ('Z'); field 19 is start_ticks ('4242').
        stat_line = '123 (pw) ' + ' '.join(['Z'] + ['0'] * 18 + ['4242', '0'])
        with patch.object(Path, 'read_text', return_value=stat_line):
            self.assertIsNone(lifecycle.state({'pid': 123, 'start_ticks': '4242'}))

    def test_native_store_facts_rejects_bare_sha256_prefix(self) -> None:
        self.assertFalse(development.native_store_facts(
            '/nix/store/x',
            {'store_exit_code': 0, 'store_stdout': json.dumps({'/nix/store/x': {'narHash': 'sha256-'}})},
        ))

    def test_profile_observer_distinguishes_bool_from_int(self) -> None:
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

    def test_gui_tool_turn_cleans_up_provider_on_enter_failure(self) -> None:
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

    def test_helpers_vault_helper_requires_usage_with_socket_flag_and_ocr_langs(self) -> None:
        binding = {'payload': 'deb', 'source_commit': '0' * 40, 'artifact': {'id': 'a'}}

        def run_with_bad_vault(_b, role, _args):
            if role == 'pw-vault-identity':
                return {'exit_code': 1, 'timed_out': False, 'output_limit': False,
                        'stdout': b'', 'stderr': b'pw-vault-identity: failed to start\n'}
            if role == 'ocr-observer':
                return {'exit_code': 0, 'timed_out': False, 'output_limit': False,
                        'stdout': b'List of available languages (0):\n', 'stderr': b''}
            return {'exit_code': 0, 'timed_out': False, 'output_limit': False, 'stdout': b'ok\n', 'stderr': b''}

        with (
            tempfile.TemporaryDirectory() as tmp,
            patch.object(helpers, 'require_owned_guest'),
            patch.object(helpers, 'run', side_effect=run_with_bad_vault),
            patch.object(helpers, 'retain', side_effect=lambda b, cap, c, r, status, obs, st: {'status': status, 'observations': obs}),
        ):
            res = helpers.execute(binding, 'installation', 'all-helpers-and-resources', Path(tmp))
        self.assertEqual(res['status'], 'failed')
        probes = {p['probe']: p for p in res['observations']['probes']}
        self.assertFalse(probes['vault-helper']['passed'])
        self.assertFalse(probes['ocr-language-data']['passed'])

    def test_desktop_workflow_latency_gui_reports_unreadable_transcript(self) -> None:
        fake_app = MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.__exit__.return_value = False
        fake_app.observations = {'capture_complete': True, 'output_limit': False, 'private_api_available': False}
        fake_app.request.return_value = {'status': 200}
        fake_app.streams.return_value = {}
        fake_provider = MagicMock()
        fake_provider.__enter__.return_value = fake_provider
        fake_provider.__exit__.return_value = False
        fake_provider.observations = []
        fake_provider.discovery_observations = []
        fake_provider.errors = []
        fake_provider.refusals = []
        fake_turn = MagicMock()
        fake_turn.__enter__.return_value = fake_turn
        fake_turn.__exit__.return_value = False
        fake_turn.observations = {}
        fake_turn.wait.return_value = [{'ok': True}]
        with (
            patch.object(desktop_workflow_latency_gui, 'WORKFLOW_LATENCY_SAMPLES', 1),
            patch.object(desktop_workflow_latency_gui, 'InstalledApp', return_value=fake_app),
            patch.object(desktop_workflow_latency_gui, 'interactive_window', return_value={'visible': True}),
            patch.object(desktop_workflow_latency_gui, 'ProviderFixture', return_value=fake_provider),
            patch.object(desktop_workflow_latency_gui, '_open_turn', return_value=(fake_turn, True)),
            patch.object(desktop_workflow_latency_gui, '_invocation_succeeded', return_value=True),
            patch.object(desktop_workflow_latency_gui, '_transcript_identities', return_value=None),
            patch.object(desktop_workflow_latency_gui.work_snapshot, 'enable_snapshot', return_value={}),
            patch.object(desktop_workflow_latency_gui.work_snapshot, 'disable_snapshot'),
            patch.object(desktop_workflow_latency_gui, '_engine_edge', return_value=None),
            patch.object(desktop_workflow_latency_gui, '_engine_windows', return_value=({}, None)),
            patch.object(desktop_workflow_latency_gui, '_judge_engine_windows', return_value=[]),
            patch.object(desktop_workflow_latency_gui, '_provider_work', return_value={
                'model_requests': 2, 'utility_requests': 0, 'completed_requests': 1,
                'discovery_requests': 0, 'provider_errors': [], 'refused_requests': [],
            }),
        ):
            obs, _ = desktop_workflow_latency_gui.workflow_samples_gui({})
        self.assertEqual(obs['sub_assertions']['protected_gui_workflow_turn_latency'], 'failed')
        self.assertTrue(any(f.get('analog') == 'prompt.settle.transcript-unreadable' for f in obs['failures']))

    def test_update_source_panel_accepts_scrolled_four_lines_in_same_reading(self) -> None:
        record = {'name': 'painted-wolf-code', 'version': '1.0.0', 'architecture': 'amd64'}
        expected = [
            'Package database owner of the installed executable path: painted-wolf-code.',
            'Package database version: 1.0.0 (amd64). The running version is shown separately above.',
            'Cached package candidate: 1.0.0 (amd64). It is not newer than the database version.',
            'Source: Painted Wolf Code; suite: preview. Its release channel is independent of your upstream feed preference.',
        ]
        scrolled = [False]

        class Node:
            def __init__(self, name, role, *, visible=True):
                self.name = name
                self._role = role
                self._visible = visible

            def getRole(self):
                return self._role

            def queryText(self):
                raise NotImplementedError()

            def queryAction(self):
                return SimpleNamespace(nActions=1, doAction=lambda _i: True)

            def queryComponent(self):
                def scroll_to(_where):
                    scrolled[0] = True
                return SimpleNamespace(scrollTo=scroll_to)

        api = SimpleNamespace(
            ROLE_PUSH_BUTTON=1, ROLE_PAGE_TAB=2, ROLE_TOGGLE_BUTTON=3,
            ROLE_PARAGRAPH=4, ROLE_TEXT=5, ROLE_STATIC=6, SCROLL_ANYWHERE=0,
        )
        ui = MagicMock()
        ui.api = api
        ui.app.process.poll.return_value = None
        ui.windows.return_value = [(0, 'win')]

        def descendants(_w, _d):
            # All 4 lines exist in the same reading, but only 2 are showing before scroll and the other 2 after scroll.
            return [
                Node('Check now', api.ROLE_PUSH_BUTTON, visible=True),
                Node(expected[0], api.ROLE_STATIC, visible=not scrolled[0]),
                Node(expected[1], api.ROLE_STATIC, visible=not scrolled[0]),
                Node(expected[2], api.ROLE_STATIC, visible=scrolled[0]),
                Node(expected[3], api.ROLE_STATIC, visible=scrolled[0]),
            ]

        ui.descendants.side_effect = descendants
        ui.visible.side_effect = lambda node, require_showing=True: True if not require_showing else node._visible
        with patch.object(update_source_panel.time, 'sleep'):
            res = update_source_panel.rendered_facts(ui, record, 'preview')
        self.assertEqual(len(res['visible']), 4)
        self.assertTrue(scrolled[0])

    def test_native_tests_sh_require_tests_rejects_zero_matched_tests(self) -> None:
        script = Path(__file__).resolve().parents[3] / 'linux_release/native-tests.sh'
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / 'bin'
            fake_bin.mkdir()
            fake_go = fake_bin / 'go'
            fake_go.write_text('#!/bin/sh\nexit 0\n', encoding='utf-8')
            fake_go.chmod(0o755)
            # Extract require_tests function from native-tests.sh and run with a renamed non-matching pattern.
            res = subprocess.run(
                [
                    'bash', '-c',
                    'eval "$(sed -n "/^require_tests()/,/^}/p" "$1")"; ROOT="$2"; require_tests ./pkg "^TestRenamedMissing$"',
                    'test-require', str(script), tmp,
                ],
                env={**os.environ, 'PATH': f'{fake_bin}:{os.environ["PATH"]}'},
                capture_output=True,
                text=True,
                check=False,
            )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn('matched 0 tests', res.stderr)
