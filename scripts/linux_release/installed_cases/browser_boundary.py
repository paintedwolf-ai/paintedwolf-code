"""Observe only the selected engine's sealed, live browser descendants."""
from __future__ import annotations

import json
from pathlib import Path
import re
import subprocess

from ..campaign.runtime import file_identity
from ..installed_evidence import PROCESS_FIELDS
from .app import NAMESPACE_NAMES, process_identity
from .process import RESOURCE_ROLES, probe_path

NAMES = frozenset(NAMESPACE_NAMES)
CAPS = {'CapInh', 'CapPrm', 'CapEff', 'CapBnd', 'CapAmb'}
OBSERVER = '''import json, os, pathlib, sys
expected = json.loads(sys.argv[1])
namespace_names = json.loads(sys.argv[2])
engine = expected['engine']
guardian = expected.get('guardian')
def identity(pid):
    fields = pathlib.Path(f'/proc/{pid}/stat').read_text().rpartition(') ')[2].split()
    return {'pid': pid, 'parent_pid': int(fields[1]), 'start_time_ticks': int(fields[19])}
if identity(engine['pid']) != engine:
    raise SystemExit(73)
if guardian is not None and identity(guardian['pid']) != guardian:
    raise SystemExit(73)
rows = {}
for root in pathlib.Path('/proc').iterdir():
    if root.name.isdecimal():
        try:
            row = identity(int(root.name))
            rows[row['pid']] = row
        except (FileNotFoundError, ProcessLookupError):
            pass
roots = {engine['pid']}
if guardian is not None:
    cur = engine['pid']
    for _ in range(64):
        if cur == guardian['pid']:
            roots.add(guardian['pid'])
            break
        row = rows.get(cur)
        if row is None or row['parent_pid'] <= 1:
            raise SystemExit(73)
        cur = row['parent_pid']
    else:
        raise SystemExit(73)
owned = set(roots)
for _ in range(64):
    children = {pid for pid, row in rows.items() if row['parent_pid'] in owned}
    if children <= owned:
        break
    owned |= children
else:
    raise SystemExit(74)
observed = []
for pid in sorted(owned - roots):
    try:
        image = os.stat(f'/proc/{pid}/exe')
        allowed = expected.get('images') or [expected['image']]
        if [image.st_dev, image.st_ino, image.st_size] not in allowed:
            continue
        current = pid
        chain = []
        while current not in roots:
            row = rows[current]
            if identity(current) != row or len(chain) >= 64:
                raise SystemExit(75)
            chain.append(row)
            current = row['parent_pid']
        status = dict(line.split(':', 1) for line in pathlib.Path(f'/proc/{pid}/status').read_text().splitlines() if ':' in line)
        namespaces = {name: os.stat(f'/proc/{pid}/ns/{name}').st_ino for name in namespace_names}
        final = os.stat(f'/proc/{pid}/exe')
        if identity(pid) != rows[pid] or [final.st_dev, final.st_ino, final.st_size] not in allowed:
            raise SystemExit(76)
        observed.append({'identity': rows[pid], 'ancestors': chain, 'namespaces': namespaces,
                         'uids': [int(value) for value in status['Uid'].split()],
                         'no_new_privs': int(status['NoNewPrivs']), 'seccomp': int(status['Seccomp']),
                         'capabilities': {name: int(status[name], 16) for name in ('CapInh', 'CapPrm', 'CapEff', 'CapBnd', 'CapAmb')}})
    except (FileNotFoundError, ProcessLookupError):
        pass
if identity(engine['pid']) != engine:
    raise SystemExit(77)
if guardian is not None and identity(guardian['pid']) != guardian:
    raise SystemExit(77)
print(json.dumps({'engine': engine, 'browsers': observed}))
'''


def _valid_guardian_pid(guardian: dict) -> int:
    if (not isinstance(guardian, dict) or set(guardian) != PROCESS_FIELDS
            or any(type(value) is not int or value <= 0 for value in guardian.values())
            or guardian['pid'] <= 1):
        raise ValueError('browser observer received a malformed guardian identity')
    return guardian['pid']


def validate(document: dict, engine: dict, namespaces: dict, uid: int, *, guardian: dict | None = None) -> list[dict]:
    if (not isinstance(document, dict) or set(document) != {'engine', 'browsers'} or document['engine'] != engine
            or not isinstance(document['browsers'], list) or not 1 <= len(document['browsers']) <= 64
            or not isinstance(namespaces, dict) or set(namespaces) != NAMES
            or any(type(value) is not int or value <= 0 for value in namespaces.values())):
        raise ValueError('browser observer did not capture its selected engine and live browser processes')
    root_pids = {engine['pid']}
    if guardian is not None:
        root_pids.add(_valid_guardian_pid(guardian))
    identities, seen = [], set()
    for row in document['browsers']:
        if not isinstance(row, dict):
            raise ValueError('browser observer returned a malformed process')
        identity = row.get('identity', {})
        if (not isinstance(identity, dict) or set(identity) != PROCESS_FIELDS
                or any(type(value) is not int or value <= 0 for value in identity.values())
                or identity['pid'] <= 1 or identity['pid'] in seen or identity['pid'] in root_pids):
            raise ValueError('browser observer returned a reused or malformed process identity')
        seen.add(identity['pid'])
        chain = row.get('ancestors')
        if (not isinstance(chain, list) or not 1 <= len(chain) <= 64 or chain[0] != identity
                or any(not isinstance(member, dict) or set(member) != set(identity)
                       or any(type(value) is not int or value <= 0 for value in member.values()) for member in chain)
                or len({member['pid'] for member in chain}) != len(chain)
                or any(child['parent_pid'] != parent['pid'] for child, parent in zip(chain, chain[1:]))
                or chain[-1]['parent_pid'] not in root_pids):
            raise ValueError('browser observer did not retain a complete owned ancestry')
        actual, caps = row.get('namespaces'), row.get('capabilities')
        if (row.get('uids') != [uid] * 4 or any(type(value) is not int for value in row['uids'])
                or type(row.get('no_new_privs')) is not int or row['no_new_privs'] != 1
                or type(row.get('seccomp')) is not int or row['seccomp'] != 2
                or not isinstance(caps, dict) or set(caps) != CAPS
                or any(type(value) is not int or value != 0 for value in caps.values())
                or not isinstance(actual, dict) or set(actual) != NAMES
                or any(type(value) is not int or value <= 0 or value == namespaces[name] for name, value in actual.items())):
            raise ValueError('live installed browser lost a required kernel boundary')
        identities.append({'pid': identity['pid'], 'start_ticks': str(identity['start_time_ticks'])})
    return identities


def _expected_browser_images(binding: dict, selected_generation_id: str | None = None) -> list[list[int]]:
    image = probe_path(binding, 'browser-observer')
    expected = binding['images'][str(image)]
    logical = [expected['device'], expected['inode'], expected['bytes']]
    if selected_generation_id is None:
        return [logical]
    if not isinstance(selected_generation_id, str) or re.fullmatch(r'[0-9a-f]{64}', selected_generation_id) is None:
        raise ValueError('browser observer received malformed selected_generation_id')
    install_root = Path(binding['install_root'])
    expected_gen = install_root.resolve(strict=True) / 'generations' / selected_generation_id
    gen_image = install_root / 'generations' / selected_generation_id / RESOURCE_ROLES['browser-observer']
    if not gen_image.exists() and not gen_image.is_symlink():
        return [logical]
    resolved = gen_image.resolve(strict=True)
    if not resolved.is_relative_to(expected_gen):
        raise ValueError('selected generation browser observer escapes generation root')
    candidate = file_identity(resolved)
    candidate.pop('header', None)
    if (candidate['sha256'] != expected['sha256']
            or candidate['bytes'] != expected['bytes']
            or candidate['mode'] != expected['mode']):
        raise ValueError('selected generation browser observer differs from the sealed candidate image')
    gen_ident = [candidate['device'], candidate['inode'], candidate['bytes']]
    return [gen_ident, logical] if gen_ident != logical else [gen_ident]


def observe(
    binding: dict,
    engine: dict,
    *,
    selected_generation_id: str | None = None,
    guardian: dict | None = None,
) -> dict:
    expected_images = _expected_browser_images(binding, selected_generation_id=selected_generation_id)
    if process_identity(engine['pid']) != engine:
        raise ValueError('browser observation lost its engine identity')
    guardian_pid = _valid_guardian_pid(guardian) if guardian is not None else None
    if guardian_pid is not None and process_identity(guardian_pid) != guardian:
        raise ValueError('browser observation lost its guardian identity')
    selected: dict = {'engine': engine, 'image': expected_images[0]}
    if len(expected_images) > 1:
        selected['images'] = expected_images
    if guardian is not None:
        selected['guardian'] = guardian
    result = subprocess.run(['/usr/bin/sudo', '-n', '/usr/bin/python3', '-c', OBSERVER,
                             json.dumps(selected), json.dumps(NAMESPACE_NAMES)],
        capture_output=True, timeout=20, check=False, env={'PATH': '/usr/bin:/bin', 'LC_ALL': 'C'})
    if (result.returncode or len(result.stdout) > 256 << 10 or process_identity(engine['pid']) != engine
            or (guardian_pid is not None and process_identity(guardian_pid) != guardian)):
        error = ValueError('browser observer could not bind live sealed descendants to its engine')
        error.observations = {
            'observer_phase': 'browser-process-observer',
            'error_type': 'ValueError',
            'observer_exit_code': int(result.returncode),
        }
        raise error
    if _expected_browser_images(binding, selected_generation_id=selected_generation_id) != expected_images:
        raise ValueError('browser observer image changed during observation')
    return json.loads(result.stdout)
