"""Interrupt an installed migration over the released corpus, then verify retry and public restoration."""
from __future__ import annotations

from contextlib import closing
import fcntl
import hashlib
import io
import json
import os
from pathlib import Path
import signal
import sqlite3
import time
from uuid import UUID, uuid4
import zipfile

from .app import InstalledApp, engine_image, process_identity
from .crash import kill_engine
from .desktop_ui import DesktopUI, interactive_window
from .products import require_owned_guest
from .records import CaseFailed, CaseUnavailable

CORPUS = Path(__file__).resolve().parents[3] / 'lycaon/testdata/upgrade-corpus/1.0.2'


def seed(directory: Path, corpus: Path = CORPUS):
    manifest = json.loads((corpus / 'MANIFEST.json').read_text())
    backup = (corpus / 'backup.zip').read_bytes()
    database = (corpus / 'store.db').read_bytes()
    if (hashlib.sha256(backup).hexdigest() != manifest['backup_sha256']
            or hashlib.sha256(database).hexdigest() != manifest['store_sha256']):
        raise ValueError('released recovery corpus digest differs from its manifest')
    project = str(UUID(manifest['project_id']))
    if directory.parent.resolve(strict=True) != directory.parent or directory.parent.stat().st_uid != os.getuid() or directory.parent.stat().st_mode & 0o022:
        raise ValueError('recovery qualification requires the observed user configuration directory')
    try:
        directory.mkdir(mode=0o700)
    except FileExistsError:
        raise CaseUnavailable('recovery-capture-requires-a-fresh-disposable-user-profile') from None
    artifact = None
    with zipfile.ZipFile(io.BytesIO(backup)) as archive:
        hashes = {entry['rel_path']: entry['sha256'] for entry in json.loads(archive.read('manifest.json'))['files']}
        for name in archive.namelist():
            if name in {'manifest.json', 'store.db'}:
                continue
            relative = Path(name)
            if relative.is_absolute() or '..' in relative.parts or archive.getinfo(name).is_dir():
                raise ValueError('unexpected file path in released recovery corpus')
            dest = directory / relative
            dest.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            with dest.open('xb') as output:
                output.write(archive.read(name))
            dest.chmod(0o400 if relative.parts[0] == 'source-content' else 0o600)
            if relative.parts[:3] == ('projects', project, 'artifacts'):
                if artifact is not None or len(relative.parts) != 4 or hashlib.sha256(dest.read_bytes()).hexdigest() != hashes[name]:
                    raise ValueError('released corpus artifact identity is ambiguous')
                artifact = dest
    if artifact is None:
        raise ValueError('released corpus lacks its captured artifact')
    store = directory / 'store.db'
    with store.open('xb') as output:
        output.write(database)
    store.chmod(0o600)
    return manifest, artifact


def stored(directory, manifest):
    with closing(sqlite3.connect((directory / 'store.db').as_uri() + '?mode=ro', uri=True)) as database:
        database.execute('PRAGMA query_only=ON')
        database.execute('PRAGMA trusted_schema=OFF')
        revision, = database.execute('PRAGMA user_version').fetchone()
        project = database.execute('SELECT name FROM projects WHERE id=?', (manifest['project_id'],)).fetchone()
        session = database.execute('SELECT id FROM sessions WHERE id=? AND project_id=?',
                                   (manifest['session_id'], manifest['project_id'])).fetchone()
        integrity = database.execute('PRAGMA integrity_check').fetchall()
    if project is None or session != (manifest['session_id'],) or integrity != [('ok',)]:
        raise CaseFailed('fixture history or SQLite integrity changed during recovery')
    return revision, project[0]


def incompatible_copy(directory, manifest, target, original_name, marker, artifact: Path | None = None):
    if stored(directory, manifest) != (target, original_name):
        raise CaseFailed('migrated corpus changed before the recovery fixture')
    with closing(sqlite3.connect(directory / 'store.db')) as database:
        database.execute('UPDATE projects SET name=? WHERE id=?', (marker, manifest['project_id']))
        database.execute('PRAGMA user_version=2147483647')
        database.commit()
    if stored(directory, manifest) != (2147483647, marker):
        raise CaseFailed('isolated incompatible fixture did not retain its negative control')
    if artifact is not None:
        artifact.write_bytes(b'corrupted-artifact-' + marker.encode('utf-8') + b'\n')


def captured_engines(app, generation, expected):
    candidates = []
    for process in Path('/proc').iterdir():
        if not process.name.isdecimal():
            continue
        try:
            if process.stat().st_uid != os.getuid() or (process / 'comm').read_text().strip() != 'pw':
                continue
            identity = process_identity(int(process.name))
            lineage = identity
            for _ in range(5):
                if lineage['parent_pid'] == app.process.pid:
                    if engine_image(identity['pid']) == expected and process_identity(identity['pid']) == identity:
                        candidates.append(identity)
                    break
                if lineage['parent_pid'] <= 1:
                    break
                lineage = process_identity(lineage['parent_pid'])
        except (FileNotFoundError, ProcessLookupError):
            continue
    parents = [p for p in candidates if p['parent_pid'] not in {c['pid'] for c in candidates}]
    if len(parents) != 1:
        raise CaseUnavailable('interrupted capture has no unique installed engine for this launch')
    primary = parents[0]
    app._verify_engine_lineage(primary, generation)
    workers = [p for p in candidates if p != primary]
    if any(p['parent_pid'] != primary['pid'] for p in workers):
        raise CaseUnavailable('interrupted capture engine process lineage is ambiguous')
    return [*workers, primary]


def interrupt(app, artifact: Path, recovery: Path):
    generation = app._selected_generation()
    image = app._expected_image_identity('bin/pw', generation)
    lease_break = False

    def requested(_signal, _frame):
        nonlocal lease_break
        lease_break = True

    previous_handler = signal.signal(signal.SIGIO, requested)
    try:
        with artifact.open('r+b') as lease:
            fcntl.fcntl(lease, fcntl.F_SETOWN, os.getpid())
            fcntl.fcntl(lease, fcntl.F_SETLEASE, fcntl.F_WRLCK)
            try:
                app.launch()
                deadline = time.monotonic() + 40
                while not lease_break and time.monotonic() < deadline:
                    app.require_running()
                    time.sleep(0.025)
                staged = list(recovery.glob('.backup-snapshot-*'))
                if not lease_break or len(staged) != 1 or fcntl.fcntl(lease, fcntl.F_GETLEASE) == fcntl.F_WRLCK:
                    raise CaseUnavailable('installed capture did not reach the leased corpus artifact')
                snapshot = staged[0].name.removeprefix('.backup-snapshot-')
                if str(UUID(snapshot)) != snapshot or (recovery / snapshot).exists() or (recovery / 'pending.json').exists():
                    raise CaseFailed('interrupted capture was already published')
                owners = captured_engines(app, generation, image)
                exits = [kill_engine(owner) for owner in owners]
                if not staged[0].is_dir() or (recovery / snapshot).exists() or (recovery / 'pending.json').exists():
                    raise CaseFailed('capture did not remain unpublished after interruption')
                return staged[0], {'stage': staged[0].name, 'lease_break_observed': True, 'engine_exits': exits}
            finally:
                fcntl.fcntl(lease, fcntl.F_SETLEASE, fcntl.F_UNLCK)
    finally:
        signal.signal(signal.SIGIO, previous_handler)
        app.stop()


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
            if stored(directory, manifest) == expected:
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
    manifest, artifact = seed(directory)
    source = manifest['schema_identity']
    before_revision, original_name = stored(directory, manifest)
    if before_revision != source['revision']:
        raise ValueError('initial installed recovery corpus has an unexpected schema')
    original_artifact = hashlib.sha256(artifact.read_bytes()).hexdigest()
    recovery = directory / 'upgrade-recovery'
    partial, interruption = interrupt(InstalledApp(binding), artifact, recovery)
    with InstalledApp(binding) as retried:
        retry_window = interactive_window(retried)
        migrated, name = stored(directory, manifest)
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
    incompatible_copy(directory, manifest, migrated, original_name, marker, artifact=artifact)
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
                or stored(directory, manifest) != (migrated, original_name)
                or hashlib.sha256(artifact.read_bytes()).hexdigest() != original_artifact):
            raise CaseFailed('restored history or durable artifact changed after the final relaunch')
        streams = final.streams()
    return {'released_corpus': manifest['app_version'], 'source_store_sha256': manifest['store_sha256'],
            'project_id': manifest['project_id'], 'session_id': manifest['session_id'],
            'restored_artifact_sha256': original_artifact, 'interruption': interruption,
            'recovered_point': point, 'partial_reclaimed': True, 'negative_control_replaced': True,
            'store_integrity': 'ok', 'retry_window': retry_window, 'restored_window': final_window}, streams
