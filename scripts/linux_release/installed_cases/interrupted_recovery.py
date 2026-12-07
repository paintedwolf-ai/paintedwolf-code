"""Recover a fresh installed profile through a real migration and the public snapshot control."""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import sqlite3
import time
from uuid import UUID, uuid4

from .app import InstalledApp, process_identity
from .desktop_ui import DesktopUI, interactive_window
from .products import require_owned_guest
from .records import CaseFailed, CaseUnavailable
from . import recovery_capture, recovery_corpus


def published(recovery: Path, partial: Path | None, source, target_revision):
    if (partial is not None and partial.exists()) or (recovery / 'pending.json').exists():
        raise CaseFailed('startup did not reclaim interrupted capture and finish its retry')
    descriptors = list(recovery.glob('*.json'))
    if len(descriptors) != 1:
        raise CaseFailed('expected one newly published recovery point')
    record = json.loads(descriptors[0].read_text())
    snapshot = str(UUID(record['snapshot']))
    payload = recovery / snapshot / 'recovery.json'
    if (descriptors[0].stem != snapshot or not payload.is_file() or not record.get('ready_at')
            or record['source'] != source or record['target']['revision'] != target_revision):
        raise CaseFailed('published retry does not describe the released source and migrated target')
    inner = json.loads(payload.read_text())
    if any(inner.get(field) != record[field] for field in ('snapshot', 'source', 'target')):
        raise CaseFailed('published recovery descriptor and its snapshot payload disagree')
    return {'id': snapshot, 'source': record['source'], 'target': record['target']}


def restored(directory, manifest, expected):
    deadline = time.monotonic() + 75
    while time.monotonic() < deadline:
        try:
            if recovery_corpus.stored(directory, manifest) == expected:
                return
        except (sqlite3.Error, CaseFailed):
            pass
        time.sleep(0.2)
    raise CaseFailed('public snapshot restoration did not recover the original released history')


def run(binding):
    requested = binding['case_inputs']['recovery']
    if requested != {'format_version': 1, 'fixture': 'released-corpus-1.0.2'} or type(requested['format_version']) is not int:
        raise ValueError('unknown installed interrupted recovery fixture')
    require_owned_guest(binding)
    directory = Path.home() / '.config/paintedwolf'
    manifest, artifact = recovery_corpus.seed(directory)
    source = manifest['schema_identity']
    before_revision, original_name = recovery_corpus.stored(directory, manifest)
    if before_revision != source['revision']:
        raise ValueError('initial installed recovery corpus has an unexpected schema')
    original_artifact = hashlib.sha256(artifact.read_bytes()).hexdigest()
    recovery = directory / 'upgrade-recovery'
    partial, interruption = recovery_capture.interrupt(InstalledApp(binding), artifact, recovery)
    with InstalledApp(binding) as retried:
        retry_window = interactive_window(retried)
        migrated, name = recovery_corpus.stored(directory, manifest)
        if migrated <= before_revision or name != original_name or retried.request('GET', '/health')['status'] != 200:
            raise CaseFailed('normal restart did not migrate and preserve the released project')
        point = published(recovery, partial, source, migrated)
    engine = retried.observations['engine_identity']
    try:
        if process_identity(engine['pid'])['start_time_ticks'] == engine['start_time_ticks']:
            raise CaseUnavailable('migrated installed engine still owns the recovery fixture')
    except (FileNotFoundError, ProcessLookupError):
        pass
    marker = 'recovery-negative-control-' + uuid4().hex
    recovery_corpus.incompatible_copy(directory, manifest, migrated, original_name, marker)
    restore = InstalledApp(binding)
    try:
        restore.launch()
        with DesktopUI(restore) as ui:
            ui.click('Restore snapshot')
        restored(directory, manifest, (migrated, original_name))
    finally:
        restore.stop()
    with InstalledApp(binding) as final:
        final_window = interactive_window(final)
        if (final.request('GET', '/health')['status'] != 200
                or recovery_corpus.stored(directory, manifest) != (migrated, original_name)
                or hashlib.sha256(artifact.read_bytes()).hexdigest() != original_artifact):
            raise CaseFailed('restored history or durable artifact changed after the final relaunch')
        streams = final.streams()
    return {'released_corpus': manifest['app_version'], 'source_store_sha256': manifest['store_sha256'],
            'project_id': manifest['project_id'], 'session_id': manifest['session_id'],
            'restored_artifact_sha256': original_artifact, 'interruption': interruption,
            'recovered_point': point, 'partial_reclaimed': True, 'negative_control_replaced': True,
            'store_integrity': 'ok', 'retry_window': retry_window, 'restored_window': final_window}, streams
