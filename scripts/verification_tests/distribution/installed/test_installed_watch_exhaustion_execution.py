"""Unit tests and Decision 080 negative controls for files/watch-exhaustion-recovery."""
from __future__ import annotations

import json
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, call, patch

from linux_release.installed_cases import watch_exhaustion, workspace
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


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
    def __init__(
        self,
        api: _FakeAPI,
        *,
        private_api_available: bool = True,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
        self._api = api
        self.observations = {
            'private_api_available': private_api_available,
            'capture_complete': capture_complete,
            'output_limit': output_limit,
        }
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def request(self, method: str, path: str, payload=None) -> dict:
        return self._api.request(method, path, payload)

    def stop(self):
        self.stopped = True

    def streams(self) -> dict:
        return {'app-stdout': b'ok', 'app-stderr': b''}


class WatchExhaustionHelperTests(unittest.TestCase):
    def test_read_and_write_max_watches_direct_sudo_and_errors(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp) / 'max_user_watches'
            # Missing procfs file -> CaseUnavailable
            with self.assertRaises(CaseUnavailable):
                watch_exhaustion._read_max_watches(proc)

            # Invalid contents -> ValueError
            proc.write_text('not-a-number\n', encoding='utf-8')
            with self.assertRaises(ValueError):
                watch_exhaustion._read_max_watches(proc)

            # Valid direct write and read
            watch_exhaustion._write_max_watches(64, proc_path=proc)
            self.assertEqual(watch_exhaustion._read_max_watches(proc), 64)

            # Non-positive / non-int write -> ValueError
            with self.assertRaises(ValueError):
                watch_exhaustion._write_max_watches(0, proc_path=proc)
            with self.assertRaises(ValueError):
                watch_exhaustion._write_max_watches(True, proc_path=proc)

            # PermissionError falls back to sudo sysctl when available
            with (
                patch.object(Path, 'write_text', side_effect=PermissionError('denied')),
                patch.object(watch_exhaustion.shutil, 'which', return_value='/usr/bin/tool'),
                patch.object(
                    watch_exhaustion.subprocess,
                    'run',
                    return_value=SimpleNamespace(returncode=0),
                ) as run_mock,
            ):
                watch_exhaustion._write_max_watches(128, proc_path=proc)
            run_mock.assert_called_once()

            # PermissionError with failing sudo sysctl -> CaseUnavailable
            with (
                patch.object(Path, 'write_text', side_effect=PermissionError('denied')),
                patch.object(watch_exhaustion.shutil, 'which', return_value='/usr/bin/tool'),
                patch.object(
                    watch_exhaustion.subprocess,
                    'run',
                    return_value=SimpleNamespace(returncode=1),
                ),
            ):
                with self.assertRaises(CaseUnavailable):
                    watch_exhaustion._write_max_watches(128, proc_path=proc)


class WatchExhaustionExecutionTests(unittest.TestCase):
    def _run_with_state(
        self,
        *,
        exhaustion_watch: dict,
        recovery_watch: dict,
        health_during: int = 200,
        private_api_available: bool = True,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
        watch_state = {'value': 45930, 'writes': []}
        fake_app = _FakeInstalledApp(
            _FakeAPI(
                exhaustion_watch=exhaustion_watch,
                recovery_watch=recovery_watch,
                health_during=health_during,
            ),
            private_api_available=private_api_available,
            capture_complete=capture_complete,
            output_limit=output_limit,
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
            # Confirm zero workspace temp dirs leaked into the evidence root
            self.assertEqual([p.name for p in root.iterdir()], ['files'])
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

    def test_protected_install_measures_the_notice_and_live_edit_with_sysctl_restored(self) -> None:
        recovery = {'notice_cleared': True, 'outside_edit_reflected': True, 'same_desktop_process': True}
        with (
            patch.object(watch_exhaustion, '_prepare_desktop_watch', return_value={'ui_identity': {'pid': 81}}),
            patch.object(watch_exhaustion, '_observe_desktop_watch_exhaustion') as pressure,
            patch.object(watch_exhaustion, '_observe_desktop_watch_recovery', return_value=recovery) as reopen,
        ):
            record, obs, state, fake_app = self._run_with_state(
                exhaustion_watch={}, recovery_watch={}, private_api_available=False,
            )
        self.assertEqual(record['status'], 'passed')
        self.assertTrue(obs['native_watch_notice'])
        self.assertEqual(obs['native_watch_recovery'], recovery)
        self.assertEqual(state['writes'], [64, 45930])
        self.assertTrue(fake_app.stopped)
        pressure.assert_called_once()
        reopen.assert_called_once()

    def test_protected_path_does_not_lower_the_limit_when_owned_desktop_verification_fails(self) -> None:
        with patch.object(watch_exhaustion, '_prepare_desktop_watch', side_effect=CaseUnavailable('not owned')):
            record, obs, state, fake_app = self._run_with_state(
                exhaustion_watch={}, recovery_watch={}, private_api_available=False,
            )
        self.assertEqual(record['status'], 'unverified')
        self.assertEqual(obs['reason'], 'not owned')
        self.assertEqual(state['writes'], [])
        self.assertTrue(fake_app.stopped)

    def test_watch_notice_is_observed_through_the_editors_exact_controls(self) -> None:
        app = MagicMock(binding=_binding())
        ui = MagicMock()
        with (
            tempfile.TemporaryDirectory() as tmp,
            patch.object(watch_exhaustion, 'DesktopUI') as desktop,
            patch.object(watch_exhaustion, 'require_owned_guest') as owned,
            patch.object(watch_exhaustion, 'interactive_window', return_value={'ui_identity': {'pid': 81}}),
            patch.object(watch_exhaustion, 'dismiss_first_run_gate') as dismiss,
            patch.object(watch_exhaustion, 'run', side_effect=[
                {'exit_code': 0, 'timed_out': False, 'output_limit': False},
                {'exit_code': 1, 'timed_out': False, 'output_limit': False},
            ]),
        ):
            desktop.return_value.__enter__.return_value = ui
            workspace_path = Path(tmp)
            self.assertEqual(watch_exhaustion._prepare_desktop_watch(app, workspace_path), {'ui_identity': {'pid': 81}})
            owned.assert_called_once_with(app.binding)
            dismiss.assert_called_once_with(ui)
            self.assertTrue((workspace_path / watch_exhaustion.TARGET_FOLDER / watch_exhaustion.PRIMARY_FILE).is_file())
            self.assertTrue((workspace_path / watch_exhaustion.TARGET_FOLDER / watch_exhaustion.SECONDARY_FILE).is_file())
            watch_exhaustion._observe_desktop_watch_exhaustion(app, workspace_path)
            self.assertEqual(ui.click.call_args_list, [
                call('Files'), call(f'Expand {watch_exhaustion.TARGET_FOLDER}'), call(watch_exhaustion.PRIMARY_FILE)])
            ui.find.assert_called_with(ui.api.ROLE_STATUS_BAR, watch_exhaustion.WATCH_NOTICE)
            with self.assertRaisesRegex(CaseFailed, 'refused'):
                watch_exhaustion._observe_desktop_watch_exhaustion(app, workspace_path)

    def test_watch_recovery_requires_exact_edit_and_disappearance_on_the_same_desktop(self) -> None:
        app, ui, editor, notice = (MagicMock() for _ in range(4))
        ui.api.ROLE_ENTRY, ui.api.ROLE_STATUS_BAR = 1, 2
        ui.windows.return_value = [({'pid': 42}, 'foreign'), ({'pid': 81}, 'selected')]
        editor.name = 'Contents of ' + watch_exhaustion.PRIMARY_FILE
        editor.getRole.return_value = ui.api.ROLE_ENTRY
        content = watch_exhaustion.OUTSIDE_EDIT
        editor.queryText.return_value.characterCount = len(content)
        editor.queryText.return_value.getText.return_value = content
        notice.name = watch_exhaustion.WATCH_NOTICE
        notice.getRole.return_value = ui.api.ROLE_STATUS_BAR
        with tempfile.TemporaryDirectory() as tmp, patch.object(watch_exhaustion, 'DesktopUI') as desktop:
            desktop.return_value.__enter__.return_value = ui
            (Path(tmp) / watch_exhaustion.TARGET_FOLDER).mkdir()
            ui.descendants.return_value = [editor, notice]
            with (
                patch.object(watch_exhaustion.time, 'monotonic', side_effect=[0, 1, 21]),
                patch.object(watch_exhaustion.time, 'sleep'),
                self.assertRaisesRegex(CaseFailed, 'did not recover'),
            ):
                watch_exhaustion._observe_desktop_watch_recovery(app, Path(tmp), {'ui_identity': {'pid': 81}})
            ui.descendants.return_value = [editor]
            result = watch_exhaustion._observe_desktop_watch_recovery(app, Path(tmp), {'ui_identity': {'pid': 81}})
            self.assertEqual(result, {'notice_cleared': True, 'outside_edit_reflected': True, 'same_desktop_process': True})
            self.assertTrue(all(entry.args[0] == 'selected' for entry in ui.descendants.call_args_list))
            self.assertEqual((Path(tmp) / watch_exhaustion.TARGET_FOLDER / watch_exhaustion.PRIMARY_FILE).read_text(), content + '\n')

    def test_negative_control_broken_app_never_reports_exhaustion_fails_and_records_restore(self) -> None:
        record, obs, watch_state, _ = self._run_with_state(
            exhaustion_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
            recovery_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
        )
        self.assertEqual(record['status'], 'failed')
        self.assertEqual(obs['reason'], 'watch-exhaustion-not-observed')
        self.assertTrue(obs['watches_restored'])
        self.assertEqual(watch_state['value'], 45930)

    def test_negative_control_broken_app_never_recovers_after_restore_fails(self) -> None:
        record, obs, watch_state, _ = self._run_with_state(
            exhaustion_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 56},
            recovery_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 12},
        )
        self.assertEqual(record['status'], 'failed')
        self.assertEqual(obs['reason'], 'watch-exhaustion-did-not-recover')
        self.assertTrue(obs['watches_restored'])
        self.assertEqual(watch_state['value'], 45930)

    def test_negative_control_engine_unhealthy_under_exhaustion_fails_and_restores(self) -> None:
        record, obs, watch_state, _ = self._run_with_state(
            exhaustion_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 56},
            recovery_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
            health_during=503,
        )
        self.assertEqual(record['status'], 'failed')
        self.assertEqual(obs['reason'], 'installed-engine-unhealthy-during-watch-exhaustion')
        self.assertTrue(obs['watches_restored'])
        self.assertEqual(watch_state['value'], 45930)

    def test_negative_control_incomplete_capture_or_output_limit_fails_closed(self) -> None:
        for kwargs in ({'capture_complete': False}, {'output_limit': True}):
            with self.subTest(**kwargs):
                record, obs, _, _ = self._run_with_state(
                    exhaustion_watch={'state': 'partial', 'watch_limit_reached': True, 'unwatched_directories': 56},
                    recovery_watch={'state': 'live', 'watch_limit_reached': False, 'unwatched_directories': 0},
                    **kwargs,
                )
                self.assertEqual(record['status'], 'failed')
                self.assertEqual(obs['reason'], 'installed-app-capture-incomplete-or-output-limit')

    def test_safety_refuses_sysctl_mutation_without_explicit_disposable_opt_in(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            env = {k: v for k, v in os.environ.items() if k != 'PW_ALLOW_INOTIFY_SYSCTL'}
            with patch.dict(os.environ, env, clear=True):
                with self.assertRaises(CaseUnavailable):
                    workspace.execute(_binding(), 'files', 'watch-exhaustion-recovery', root)


if __name__ == '__main__':
    unittest.main()
