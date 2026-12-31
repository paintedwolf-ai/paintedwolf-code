"""Installed driver for files/watch-exhaustion-recovery (disposable Linux guest sysctl)."""
from __future__ import annotations

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp
from .records import CaseFailed, CaseUnavailable, retain

INOTIFY_MAX_WATCHES_PATH = Path('/proc/sys/fs/inotify/max_user_watches')
EXHAUSTED_WATCH_LIMIT = 64
WORKSPACE_DIR_COUNT = 120


def _read_max_watches(proc_path: Path = INOTIFY_MAX_WATCHES_PATH) -> int:
    if not proc_path.is_file():
        raise CaseUnavailable('linux-inotify-max-user-watches-procfs-unavailable')
    raw = proc_path.read_text(encoding='utf-8').strip()
    if not raw.isdecimal() or int(raw) <= 0:
        raise ValueError('invalid /proc/sys/fs/inotify/max_user_watches value')
    return int(raw)


def _write_max_watches(value: int, *, proc_path: Path = INOTIFY_MAX_WATCHES_PATH) -> None:
    if type(value) is not int or value <= 0:
        raise ValueError('inotify watch limit must be a positive integer')
    try:
        proc_path.write_text(f'{value}\n', encoding='utf-8')
        return
    except PermissionError:
        pass
    if shutil.which('sudo') and shutil.which('sysctl'):
        completed = subprocess.run(
            ['sudo', '-n', 'sysctl', '-q', '-w', f'fs.inotify.max_user_watches={value}'],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=10,
            check=False,
        )
        if completed.returncode == 0:
            return
    raise CaseUnavailable('inotify-sysctl-write-permission-unavailable')


def _require_disposable_sysctl_opt_in() -> None:
    if os.environ.get('PW_ALLOW_INOTIFY_SYSCTL', '').strip() != '1':
        raise CaseUnavailable('disposable-guest-inotify-sysctl-required')


def _extract_watch_coverage(workspace_body: dict) -> dict:
    roots = workspace_body.get('roots') if isinstance(workspace_body, dict) else None
    if not isinstance(roots, list) or not roots:
        raise CaseFailed('source-workspace-missing-roots')
    watch = roots[0].get('watch') if isinstance(roots[0], dict) else None
    if not isinstance(watch, dict):
        raise CaseFailed('source-workspace-missing-watch-coverage')
    return watch


def _is_exhausted(watch: dict) -> bool:
    return (
        bool(watch.get('watch_limit_reached')) is True
        and int(watch.get('unwatched_directories', 0) or 0) > 0
        and watch.get('state') in {'partial', 'faulted'}
    )


def _is_recovered(watch: dict) -> bool:
    return (
        bool(watch.get('watch_limit_reached', False)) is False
        and int(watch.get('unwatched_directories', 0) or 0) == 0
        and watch.get('state') == 'live'
    )


def _populate_many_dir_workspace(ws: Path, count: int = WORKSPACE_DIR_COUNT) -> None:
    for idx in range(count):
        sub = ws / f'dir_{idx:03d}'
        sub.mkdir(parents=True, exist_ok=True)
        (sub / 'item.txt').write_text(f'watch fixture {idx}\n', encoding='utf-8')


def _poll_watch(app, project_id: str, predicate, *, timeout: float = 10.0, interval: float = 0.25) -> dict:
    deadline = time.monotonic() + timeout
    last_watch: dict = {}
    while True:
        health = app.request('GET', '/health')
        if health.get('status') != 200:
            raise CaseFailed('installed-engine-unhealthy-during-watch-exhaustion')
        resp = app.request('GET', f'/v1/projects/{project_id}/source/workspace')
        if resp.get('status') != 200:
            raise CaseFailed('source-workspace-endpoint-failed')
        last_watch = _extract_watch_coverage(resp.get('body') or {})
        if predicate(last_watch):
            return last_watch
        if time.monotonic() >= deadline:
            return last_watch
        time.sleep(interval)


def run_watch_exhaustion_recovery(
    binding: dict,
    root: Path,
    *,
    proc_path: Path = INOTIFY_MAX_WATCHES_PATH,
    low_limit: int = EXHAUSTED_WATCH_LIMIT,
    dir_count: int = WORKSPACE_DIR_COUNT,
    poll_timeout: float = 10.0,
    poll_interval: float = 0.25,
    app_factory=InstalledApp,
    read_watches=_read_max_watches,
    write_watches=_write_max_watches,
) -> dict:
    _require_disposable_sysctl_opt_in()
    orig_watches = read_watches(proc_path)
    if orig_watches <= low_limit:
        raise CaseUnavailable('host-inotify-limit-already-at-or-below-exhaustion-threshold')

    with tempfile.TemporaryDirectory(prefix='watch-exhaustion-') as ws_tmp:
        ws = Path(ws_tmp)
        _populate_many_dir_workspace(ws, count=dir_count)
        app = app_factory(binding)
        observations: dict = {
            'orig_max_user_watches': orig_watches,
            'low_max_user_watches': low_limit,
            'workspace_dir_count': dir_count,
            'workspace_root': str(ws),
            'watches_restored': False,
        }
        lowered = False
        status = 'failed'
        try:
            with app:
                init_health = app.request('GET', '/health')
                if init_health.get('status') != 200:
                    raise CaseFailed('installed-engine-unhealthy-before-watch-exhaustion')
                observations['health_initial'] = init_health['status']
                if app.observations.get('private_api_available') is not True:
                    raise CaseUnavailable('private-api-unavailable-for-watch-exhaustion')

                write_watches(low_limit, proc_path=proc_path)
                lowered = True
                applied_low = read_watches(proc_path)
                observations['applied_low_watches'] = applied_low
                if applied_low != low_limit:
                    raise CaseFailed(f'watch-limit-lower-not-verified: applied={applied_low} expected={low_limit}')

                from .workflow import create_project
                try:
                    created_body = create_project(
                        app, 'watch-exhaustion-test', ws, accepted_statuses={200, 201}
                    )
                except ValueError as exc:
                    raise CaseFailed('project-create-failed-under-watch-exhaustion') from exc
                if not isinstance(created_body, dict) or not created_body.get('id'):
                    raise CaseFailed('project-create-failed-under-watch-exhaustion')
                project_id = str(created_body['id'])
                observations['project_id'] = project_id

                under_exhaustion = _poll_watch(
                    app, project_id, _is_exhausted, timeout=poll_timeout, interval=poll_interval
                )
                observations['watch_under_exhaustion'] = under_exhaustion
                if not _is_exhausted(under_exhaustion):
                    raise CaseFailed('watch-exhaustion-not-observed')

                write_watches(orig_watches, proc_path=proc_path)
                restored_watches = read_watches(proc_path)
                observations['restored_watches'] = restored_watches
                observations['watches_restored'] = restored_watches == orig_watches
                if restored_watches != orig_watches:
                    raise CaseFailed(
                        f'watch-limit-restore-not-verified: restored={restored_watches} expected={orig_watches}'
                    )
                lowered = False

                (ws / 'dir_000' / 'recovery-trigger.txt').write_text('recovered\n', encoding='utf-8')
                after_recovery = _poll_watch(
                    app, project_id, _is_recovered, timeout=poll_timeout, interval=poll_interval
                )
                observations['watch_after_recovery'] = after_recovery
                if not _is_recovered(after_recovery):
                    raise CaseFailed('watch-exhaustion-did-not-recover')
            status = 'passed'
        except CaseUnavailable as error:
            observations['reason'] = str(error)
            status = 'unverified'
        except CaseFailed as error:
            observations['reason'] = str(error)
            status = 'failed'
        finally:
            if lowered:
                try:
                    write_watches(orig_watches, proc_path=proc_path)
                    restored_finally = read_watches(proc_path)
                    observations['restored_watches'] = restored_finally
                    observations['watches_restored'] = restored_finally == orig_watches
                except Exception:
                    observations['watches_restored'] = False
            app.stop()

        if status == 'passed' and (
            app.observations.get('capture_complete') is not True
            or app.observations.get('output_limit')
        ):
            observations['reason'] = 'installed-app-capture-incomplete-or-output-limit'
            status = 'failed'
        observations['app'] = app.observations
        return retain(binding, 'files', 'watch-exhaustion-recovery', root, status, observations, app.streams())
