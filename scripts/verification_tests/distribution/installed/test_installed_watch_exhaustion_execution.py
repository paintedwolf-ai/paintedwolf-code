"""Unit tests and Decision 080 negative controls for files/watch-exhaustion-recovery."""
from __future__ import annotations

import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release.installed_cases import watch_exhaustion, workspace
from scripts.linux_release.installed_cases.records import CaseUnavailable


def _binding() -> dict:
    return {
        'format_version': 1,
        'source_commit': '0' * 40,
        'artifact': {'id': 'native-deb-amd64', 'architecture': 'amd64', 'family': 'deb'},
        'environment_id': 'ubuntu-24.04-kvm',
        'variant_id': 'native',
        'case_inputs': {},
    }


class _FakeAPI:
    def __init__(self, *, exhaustion_watch: dict, recovery_watch: dict, health_during: int = 200):
        self._exhaustion_watch = exhaustion_watch
        self._recovery_watch = recovery_watch
        self._health_during = health_during
        self._created = False
        self._calls = 0

    def request(self, method: str, path: str, payload=None) -> dict:
        if method == 'GET' and path == '/health':
            status = 200 if not self._created else self._health_during
            return {'status': status, 'body': {'status': 'ok'}}
        if method == 'POST' and path == '/v1/projects':
            self._created = True
            return {'status': 201, 'body': {'id': 'proj-1'}}
        if method == 'GET' and path == '/v1/projects/proj-1/source/workspace':
            self._calls += 1
            watch = self._exhaustion_watch if self._calls == 1 else self._recovery_watch
            return {'status': 200, 'body': {'roots': [{'id': 'r1', 'watch': watch}]}}
        raise AssertionError(f'unexpected API request: {method} {path}')


class _FakeInstalledApp:
    def __init__(self, api: _FakeAPI):
        self.api = api
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def stop(self):
        self.stopped = True

    def streams(self) -> dict:
        return {}


class WatchExhaustionExecutionTests(unittest.TestCase):
    def _run_with_state(self, *, exhaustion_watch: dict, recovery_watch: dict, health_during: int = 200):
        watch_state = {'value': 45930, 'writes': []}
        fake_app = _FakeInstalledApp(
            _FakeAPI(
                exhaustion_watch=exhaustion_watch,
                recovery_watch=recovery_watch,
                health_during=health_during,
            )
        )

        def read_watches(_path: Path) -> int:
            return watch_state['value']

        def write_watches(val: int, *, proc_path: Path) -> None:
            watch_state['value'] = val
            watch_state['writes'].append(val)

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with patch.dict(os.environ, {'PW_ALLOW_INOTIFY_SYSCTL': '1'}):
                record = watch_exhaustion.run_watch_exhaustion_recovery(
                    _binding(),
                    root,
                    dir_count=4,
                    poll_timeout=0.1,
                    poll_interval=0.01,
                    app_factory=lambda _b: fake_app,
                    read_watches=read_watches,
                    write_watches=write_watches,
                )
            execution = json.loads((root / 'files' / 'watch-exhaustion-recovery' / 'execution.json').read_text())
        return record, execution['observations'], watch_state, fake_app

    def test_positive_exhaustion_and_recovery_passes_and_restores_sysctl(self) -> None:
        record, obs, watch_state, fake_app = self._run_with_state(
            exhaustion_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 56},
            recovery_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
        )
        self.assertEqual(record['status'], 'passed')
        self.assertTrue(obs['watches_restored'])
        self.assertEqual(watch_state['writes'], [64, 45930])
        self.assertEqual(watch_state['value'], 45930)
        self.assertTrue(fake_app.stopped)

    def test_negative_control_broken_app_never_reports_exhaustion_fails(self) -> None:
        record, obs, watch_state, _ = self._run_with_state(
            exhaustion_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
            recovery_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
        )
        self.assertEqual(record['status'], 'failed')
        self.assertEqual(obs['reason'], 'watch-exhaustion-not-observed')
        self.assertEqual(watch_state['value'], 45930)

    def test_negative_control_broken_app_never_recovers_after_restore_fails(self) -> None:
        record, obs, watch_state, _ = self._run_with_state(
            exhaustion_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 56},
            recovery_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 12},
        )
        self.assertEqual(record['status'], 'failed')
        self.assertEqual(obs['reason'], 'watch-exhaustion-did-not-recover')
        self.assertEqual(watch_state['value'], 45930)

    def test_negative_control_engine_unhealthy_under_exhaustion_fails_and_restores(self) -> None:
        record, obs, watch_state, _ = self._run_with_state(
            exhaustion_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 56},
            recovery_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
            health_during=503,
        )
        self.assertEqual(record['status'], 'failed')
        self.assertEqual(obs['reason'], 'installed-engine-unhealthy-during-watch-exhaustion')
        self.assertEqual(watch_state['value'], 45930)

    def test_safety_refuses_sysctl_mutation_without_explicit_disposable_opt_in(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            env = {k: v for k, v in os.environ.items() if k != 'PW_ALLOW_INOTIFY_SYSCTL'}
            with patch.dict(os.environ, env, clear=True):
                with self.assertRaises(CaseUnavailable):
                    workspace.execute(_binding(), 'files', 'watch-exhaustion-recovery', root)


if __name__ == '__main__':
    unittest.main()
