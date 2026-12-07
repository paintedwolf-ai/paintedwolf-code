"""Provision and observe the released upgrade corpus in a fresh qualification profile."""
from __future__ import annotations

from contextlib import closing
import hashlib
import io
import json
import os
from pathlib import Path
import sqlite3
from uuid import UUID
import zipfile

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


def incompatible_copy(directory, manifest, target, original_name, marker):
    if stored(directory, manifest) != (target, original_name):
        raise CaseFailed('migrated corpus changed before the recovery fixture')
    with closing(sqlite3.connect(directory / 'store.db')) as database:
        database.execute('UPDATE projects SET name=? WHERE id=?', (marker, manifest['project_id']))
        database.execute('PRAGMA user_version=2147483647')
        database.commit()
    if stored(directory, manifest) != (2147483647, marker):
        raise CaseFailed('isolated incompatible fixture did not retain its negative control')
