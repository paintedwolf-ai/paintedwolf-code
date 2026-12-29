"""Read bounded nonsecret identities from the captured GUI's disposable profile."""
from __future__ import annotations

from contextlib import contextmanager
from functools import cache
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import time
import uuid
import yaml

from scripts.harness.tool_outcomes import TOOL_MESSAGE_COLUMNS, TOOL_RESULT_OUTCOMES
from scripts.harness.wire_vocabularies import load_wire_enum_set

from .products import require_owned_guest
from .app import engine_image

TOOLS = frozenset({'mcp_qualification_read_sample', 'command', 'python', 'read', 'write', 'edit', 'list', 'search', 'view_image', 'page_open', 'capture_page',
                   'terminal_open', 'terminal_send', 'terminal_read', 'terminal_close'})
COLUMNS = {
    'projects': {'id': 'TEXT'},
    'project_roots': {'id': 'TEXT', 'project_id': 'TEXT', 'path': 'TEXT'},
    'sessions': {'id': 'TEXT', 'project_id': 'TEXT', 'status': 'TEXT', 'provider_id': 'TEXT', 'model': 'TEXT'},
    'messages': TOOL_MESSAGE_COLUMNS,
}


@cache
def observed_wire_states():
    return load_wire_enum_set("SessionStatus"), TOOL_RESULT_OUTCOMES


def tool_document(raw, handle_kind):
    """Decode the tool payload from the published provider/transcript content envelope."""
    if not isinstance(raw, str) or len(raw.encode()) > 128 << 10:
        raise ValueError("tool result must be a bounded text document")
    text = raw.strip().removeprefix("Data from tool:\n").lstrip()
    first, newline, rest = text.partition("\n")
    if newline and re.fullmatch(r"\[" + re.escape(handle_kind) + r"#[0-9]+\]", first):
        text = rest.lstrip()
    payload, end = json.JSONDecoder().raw_decode(text)
    tail = text[end:].strip()
    if tail:
        header, _, metadata = tail.partition("\n")
        if header != "Data from host (tool_feedback):" or not isinstance(json.loads(metadata), dict):
            raise ValueError("unexpected tool feedback envelope")
    return payload


def identifier(value):
    if not isinstance(value, str) or str(uuid.UUID(value)) != value:
        raise ValueError('profile observation requires a canonical durable UUID')
    return value


def physical(path, directory=False):
    info = path.lstat()
    expected = stat.S_ISDIR if directory else stat.S_ISREG
    if (not expected(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077
            or path.resolve(strict=True) != path or (not directory and info.st_size > 128 << 20)):
        raise ValueError('profile observation requires private physical owned storage')
    return info.st_dev, info.st_ino, info.st_uid, info.st_mode


SCAN_COLUMNS = {
    'security_assessments': {'canonical_path': 'TEXT', 'target_kind': 'TEXT', 'is_complete': 'INTEGER',
                             'required_scanners_json': 'TEXT'},
    'code_scans': {'canonical_path': 'TEXT', 'scanner_id': 'TEXT', 'status': 'TEXT', 'attempt': 'INTEGER',
                   'replacement_scan_id': 'TEXT'},
}


def schema(connection, columns=COLUMNS):
    if connection.execute('PRAGMA user_version').fetchone() not in {(4,), (5,)}:
        raise ValueError('profile observer does not support this store revision')
    for table, required in columns.items():
        row = connection.execute('SELECT type, sql FROM sqlite_schema WHERE name = ?', (table,)).fetchone()
        if row is None or row[0] != 'table' or not re.match(r'CREATE TABLE\b', row[1], re.IGNORECASE):
            raise ValueError('profile observer requires the declared physical tables')
        observed = {row[1]: row[2] for row in connection.execute('PRAGMA table_xinfo(' + table + ')')}
        if any(observed.get(name) != kind for name, kind in required.items()):
            raise ValueError('profile observer required column contract differs')


def _expected_engine_image(app) -> tuple[int, int, int]:
    root = Path(app.binding['install_root'])
    expected = app.binding['images'][str(root / 'bin/pw')]
    gen_id = app.observations.get('selected_generation_id')
    if isinstance(gen_id, str) and re.fullmatch(r'[0-9a-f]{64}', gen_id):
        gen_dir = root / 'generations' / gen_id
        resolver = getattr(app, '_expected_image_identity', None)
        if callable(resolver):
            resolved = resolver('bin/pw', (gen_id, gen_dir))
            if resolved is not None:
                return resolved
        from ..campaign.runtime import file_identity
        candidate = file_identity(gen_dir / 'bin/pw')
        if (candidate['sha256'] != expected['sha256']
                or candidate['bytes'] != expected['bytes']
                or candidate['mode'] != expected['mode']):
            raise ValueError('profile observer selected generation executable differs from the sealed candidate image')
        return candidate['device'], candidate['inode'], candidate['bytes']
    return expected['device'], expected['inode'], expected['bytes']


@contextmanager
def profile(app):
    require_owned_guest(app.binding)
    app.require_running()
    app.require_engine()
    engine = app.observations.get('engine_identity')
    if not isinstance(engine, dict):
        raise ValueError('profile observer requires the captured ready engine')
    engine = dict(engine)
    image = _expected_engine_image(app)
    if engine_image(engine['pid']) != image:
        raise ValueError('profile observer engine image differs from the installed artifact')
    directory = Path.home() / '.config/paintedwolf'
    for ancestor in (directory.parent, directory.parent.parent):
        info = ancestor.lstat()
        if (not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o022
                or ancestor.resolve(strict=True) != ancestor):
            raise ValueError('profile observation crosses an unsafe owned ancestor')
    before = physical(directory, True)
    yield directory
    app.require_running()
    app.require_engine()
    if (app.observations.get('engine_identity') != engine or engine_image(engine['pid']) != image
            or physical(directory, True) != before):
        raise ValueError('captured profile or engine changed during observation')


@contextmanager
def _database(app):
    with profile(app) as directory:
        path = directory / 'store.db'
        before = physical(path)
        # Do not use immutable=1: it ignores live WAL commits. Existing sidecars
        # avoid creating an observer-owned WAL/SHM pair in the product profile.
        for suffix in ('-wal', '-shm'):
            physical(Path(str(path) + suffix))
        connection = sqlite3.connect(path.as_uri() + '?mode=ro', uri=True, timeout=1)
        deadline, instructions = time.monotonic() + 2, 0
        def progress():
            nonlocal instructions
            instructions += 1000
            return int(instructions > 200000 or time.monotonic() > deadline)
        connection.set_progress_handler(progress, 1000)
        try:
            connection.execute('PRAGMA query_only = ON')
            connection.execute('PRAGMA trusted_schema = OFF')
            connection.execute('BEGIN')
            schema(connection)
            yield connection
            if physical(path) != before:
                raise ValueError('captured profile or engine changed during observation')
        finally:
            connection.close()


def rows(cursor):
    result = cursor.fetchmany(257)
    if len(result) > 256:
        raise ValueError('profile observation exceeds its fixed row bound')
    return result


def project_for_owned_root(app, fixture_path):
    path = Path(fixture_path)
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or path.resolve(strict=True) != path:
        raise ValueError('project observer requires its physical owned fixture root')
    with _database(app) as connection:
        found = rows(connection.execute('SELECT p.id,r.id FROM projects p JOIN project_roots r ON r.project_id=p.id WHERE r.path=? LIMIT 257', (str(path),)))
    if len(found) > 1:
        raise ValueError('fixture root has ambiguous project ownership')
    return None if not found else dict(zip(('project_id', 'root_id'), map(identifier, found[0])))


def scan_ledger(app, root):
    """Security assessments and scanner runs recorded for one owned root."""
    with _database(app) as connection:
        schema(connection, SCAN_COLUMNS)
        assessments = rows(connection.execute(
            'SELECT target_kind,is_complete,required_scanners_json FROM security_assessments '
            'WHERE canonical_path=? LIMIT 257', (str(root),)))
        scans = rows(connection.execute(
            "SELECT COALESCE(scanner_id,''),status,attempt,replacement_scan_id FROM code_scans "
            'WHERE canonical_path=? LIMIT 257', (str(root),)))
    return {
        'assessments': [{'target_kind': kind, 'complete': bool(complete), 'required_scanners': sorted(json.loads(required))}
                        for kind, complete, required in assessments],
        'scans': [{'scanner_id': scanner, 'status': status, 'attempt': attempt, 'replaced': bool(replacement)}
                  for scanner, status, attempt, replacement in scans],
    }


def sessions_for_project(app, project_id):
    identifier(project_id)
    with _database(app) as connection:
        found = rows(connection.execute('SELECT id,status,provider_id,model FROM sessions WHERE project_id=? ORDER BY id LIMIT 257', (project_id,)))
    session_states, _ = observed_wire_states()
    if any(status not in session_states for _, status, _, _ in found):
        raise ValueError('profile observer encountered an undeclared session state')
    if any(any(value is not None and (not isinstance(value, str) or not 1 <= len(value) <= 128)
               for value in (provider, model)) for _, _, provider, model in found):
        raise ValueError('profile observer provider identity exceeds its declared bound')
    return [{'id': identifier(key), 'status': status, 'provider_id': provider, 'model': model}
            for key, status, provider, model in found]


def wait_session_idle(app, project_id: str, session_id: str, timeout: float = 30.0) -> tuple[bool, str | None]:
    """Poll read-only profile_observer until the given session settles to 'idle'."""
    deadline = time.monotonic() + timeout
    last_status: str | None = None
    while time.monotonic() < deadline:
        rows = sessions_for_project(app, project_id)
        for row in rows:
            if row.get('id') == session_id:
                last_status = row.get('status')
                if last_status == 'idle':
                    return True, last_status
                if last_status == 'error':
                    return False, last_status
        time.sleep(0.1)
    return False, last_status


def _bounded_codes(raw_codes) -> list[str]:
    if raw_codes is None:
        return []
    parsed = raw_codes
    if isinstance(raw_codes, str):
        try:
            parsed = json.loads(raw_codes)
        except json.JSONDecodeError:
            raise ValueError('profile observer encountered malformed tool codes JSON') from None
    if not isinstance(parsed, list) or len(parsed) > 32 or any(
            not isinstance(code, str) or not 1 <= len(code) <= 128 for code in parsed):
        raise ValueError('profile observer tool codes exceed declared bound')
    return list(parsed)


def fixture_call_ids(app, session_id, tool, arguments):
    """Read host call IDs for exactly the arguments supplied by this local fixture."""
    identifier(session_id)
    if tool not in TOOLS:
        raise ValueError("undeclared installed fixture tool")
    with _database(app) as connection:
        found = rows(connection.execute("""
            SELECT json_extract(call.value,'$.id'), json_extract(call.value,'$.args')
            FROM messages AS m, json_each(
                CASE WHEN length(CAST(m.tool_calls_json AS BLOB)) <= 65536
                THEN m.tool_calls_json ELSE '[]' END) AS call
            WHERE m.session_id=? AND m.role='assistant' AND json_extract(call.value,'$.name')=?
            AND NOT coalesce(json_extract(call.value,'$.args_truncated'), 0)
            AND NOT coalesce(json_extract(call.value,'$.args_malformed'), 0)
            UNION ALL
            SELECT json_extract(m.tool_result_json,'$.tool_call_id'), json_extract(m.tool_result_json,'$.tool_args')
            FROM messages AS m
            WHERE m.session_id=? AND m.role='tool' AND length(CAST(m.tool_result_json AS BLOB)) <= 1048576
            AND json_extract(m.tool_result_json,'$.tool')=?
            LIMIT 257""", (session_id, tool, session_id, tool)))
    def _json_equal(left, right) -> bool:
        if type(left) is not type(right):
            return False
        if isinstance(left, dict):
            return left.keys() == right.keys() and all(_json_equal(left[k], right[k]) for k in left)
        if isinstance(left, list):
            return len(left) == len(right) and all(_json_equal(a, b) for a, b in zip(left, right))
        return left == right

    return {call_id for call_id, raw in found if isinstance(call_id, str) and
            re.fullmatch(r"[a-zA-Z0-9_.:-]{1,128}", call_id) and raw and _json_equal(json.loads(raw), arguments)}


def invocations(app, session_id, tool_names, *, include_result: bool = False):
    identifier(session_id)
    if (not isinstance(tool_names, (list, tuple)) or not tool_names or len(tool_names) > len(TOOLS)
            or any(not isinstance(name, str) or name not in TOOLS for name in tool_names)
            or len(set(tool_names)) != len(tool_names)):
        raise ValueError('profile observer requires fixed declared fixture tools')
    with _database(app) as connection:
        found = rows(connection.execute(
            "SELECT id,length(CAST(tool_result_json AS BLOB)),"
            "json_extract(CASE WHEN length(CAST(tool_result_json AS BLOB))<=1048576 THEN tool_result_json ELSE '{}' END,'$.tool_call_id'),"
            "json_extract(CASE WHEN length(CAST(tool_result_json AS BLOB))<=1048576 THEN tool_result_json ELSE '{}' END,'$.tool'),"
            "json_extract(CASE WHEN length(CAST(tool_result_json AS BLOB))<=1048576 THEN tool_result_json ELSE '{}' END,'$.outcome'),"
            "json_extract(CASE WHEN length(CAST(tool_result_json AS BLOB))<=1048576 THEN tool_result_json ELSE '{}' END,'$.content'),"
            "json_extract(CASE WHEN length(CAST(tool_result_json AS BLOB))<=1048576 THEN tool_result_json ELSE '{}' END,'$.codes') "
            "FROM messages WHERE session_id=? AND role='tool' AND tool_result_json IS NOT NULL AND tool_result_json!='' ORDER BY id LIMIT 257",
            (session_id,),
        ))
    result = []
    for message_id, length, call_id, tool, outcome, raw_content, raw_codes in found:
        if type(length) is not int or length > 1 << 20:
            raise ValueError('profile observer tool result exceeds its fixed byte bound')
        if tool not in tool_names:
            continue
        if (not isinstance(call_id, str) or not re.fullmatch(r'[A-Za-z0-9_.:-]{1,128}', call_id)
                or outcome not in observed_wire_states()[1]):
            raise ValueError('profile observer encountered an undeclared tool identity or outcome')
        row = {'message_id': identifier(message_id), 'tool_call_id': call_id, 'tool': tool, 'outcome': outcome}
        if include_result:
            if raw_content is None:
                content = ''
            elif isinstance(raw_content, str):
                content = raw_content[:65536]
            else:
                raise ValueError('profile observer tool content must be a string')
            row['content'] = content
            row['codes'] = _bounded_codes(raw_codes)
        result.append(row)
    return result


def provider_for_endpoint(
    app,
    label: str,
    endpoint: str,
    *,
    expected_kind: str = 'openai-compatible',
    requires_credential: bool = False,
    credential_observed: bool = False,
) -> dict | None:
    """Read-only nonsecret witness of a custom provider in providers.local.yaml."""
    if not isinstance(label, str) or not 1 <= len(label) <= 128 or not isinstance(endpoint, str) or not endpoint:
        raise ValueError('provider observer requires bounded label and endpoint')
    if not isinstance(expected_kind, str) or not expected_kind or type(requires_credential) is not bool:
        raise ValueError('provider observer requires an explicit supported provider kind')
    if type(credential_observed) is not bool:
        raise ValueError('provider observer credential_observed flag must be a boolean')
    with profile(app) as directory:
        path = directory / 'providers.local.yaml'
        try:
            before = physical(path)
        except FileNotFoundError:
            return None
        descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
        try:
            raw = os.read(descriptor, (1 << 20) + 1)
        finally:
            os.close(descriptor)
        if len(raw) > 1 << 20 or physical(path) != before:
            raise ValueError('providers.local.yaml exceeded bound or changed during observation')
    text = raw.decode('utf-8', 'strict')
    try:
        document = yaml.safe_load(text)
    except yaml.YAMLError:
        raise ValueError('providers.local.yaml is not valid YAML') from None
    if document is None:
        return None
    if not isinstance(document, dict):
        raise ValueError('providers.local.yaml root must be a mapping')
    rows_raw = document.get('providers')
    if rows_raw is None:
        return None
    if not isinstance(rows_raw, list) or len(rows_raw) > 256 or any(not isinstance(row, dict) for row in rows_raw):
        raise ValueError('providers.local.yaml providers list exceeds its typed bound')
    seen_ids: set[str] = set()
    matches: list[dict] = []
    for row in rows_raw:
        for field in ('id', 'label', 'kind', 'base_url'):
            value = row.get(field)
            if value is not None and type(value) is not str:
                raise ValueError('providers.local.yaml contains a non-string provider identity field')
        req_key = row.get('requires_api_key')
        if req_key is not None and type(req_key) is not bool:
            raise ValueError('providers.local.yaml requires_api_key must be a boolean')
        cred_present_raw = row.get('credential_present')
        if cred_present_raw is not None and type(cred_present_raw) is not bool:
            raise ValueError('providers.local.yaml credential_present must be a boolean')
        row_id = row.get('id')
        if row_id is not None:
            if row_id in seen_ids:
                raise ValueError('providers.local.yaml contains duplicate provider ids')
            seen_ids.add(row_id)
        if row.get('label') == label or row.get('base_url') == endpoint:
            matches.append(row)
    if len(matches) > 1:
        raise ValueError('normal provider setup created ambiguous identity')
    if not matches:
        return None
    row = matches[0]
    provider_id = row.get('id')
    req_key = row.get('requires_api_key')
    persisted_credential = row.get('credential_present')
    if (not isinstance(provider_id, str) or re.fullmatch(r'[a-zA-Z0-9_.-]{1,128}', provider_id) is None
            or row.get('label') != label or row.get('kind') != expected_kind
            or row.get('base_url') != endpoint):
        raise ValueError('normal provider setup differs from its fixture identity')
    if not requires_credential:
        if req_key is True or persisted_credential is True or credential_observed:
            raise ValueError('normal provider setup differs from its keyless fixture identity')
        requires_api_key = False
        credential_present = False
    else:
        # Derive keyed/credential status from persisted metadata or observed authenticated use,
        # never from provider kind alone.
        if req_key is False or (req_key is None and not credential_observed):
            raise ValueError('normal provider setup differs from its keyed fixture identity')
        if persisted_credential is False and credential_observed:
            raise ValueError('normal provider setup has contradictory credential metadata')
        requires_api_key = True
        credential_present = (persisted_credential is True) or credential_observed
    return {'provider_id': provider_id, 'kind': expected_kind, 'configured': True,
            'requires_api_key': requires_api_key,
            'credential_present': credential_present,
            'witness_source': 'profile_observer'}


def default_model_policy(app) -> dict | None:
    """Read-only nonsecret witness of coordinator default model in model-policy.yaml."""
    with profile(app) as directory:
        path = directory / 'model-policy.yaml'
        try:
            before = physical(path)
        except FileNotFoundError:
            return None
        descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
        try:
            raw = os.read(descriptor, (1 << 20) + 1)
        finally:
            os.close(descriptor)
        if len(raw) > 1 << 20 or physical(path) != before:
            raise ValueError('model-policy.yaml exceeded bound or changed during observation')
    text = raw.decode('utf-8', 'strict')
    try:
        document = yaml.safe_load(text)
    except yaml.YAMLError:
        raise ValueError('model-policy.yaml is not valid YAML') from None
    if document is None:
        return None
    if not isinstance(document, dict):
        raise ValueError('model-policy.yaml root must be a mapping')
    coordinator = document.get('coordinator')
    if coordinator is None:
        return None
    if not isinstance(coordinator, dict):
        raise ValueError('model-policy.yaml coordinator entry must be a mapping')
    provider_id, model = coordinator.get('provider_id'), coordinator.get('model')
    if (type(provider_id) is not str or not 1 <= len(provider_id) <= 128
            or type(model) is not str or not 1 <= len(model) <= 128):
        raise ValueError('model-policy.yaml coordinator identity exceeds its typed bound')
    return {'provider_id': provider_id, 'model': model, 'witness_source': 'profile_observer'}
