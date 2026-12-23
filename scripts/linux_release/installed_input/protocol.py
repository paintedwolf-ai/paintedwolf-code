"""Fixed native input operations and the fresh controller/guest step wire contract."""
from __future__ import annotations

from typing import TypedDict

import hashlib
import json
import re

from ..installed_evidence import IDENTIFIER, PROCESS_FIELDS
from ..installed_cases.provider import GUI_LABEL, GUI_API_KEY, gui_endpoint
from .. import installed_evidence as evidence

EDITOR_TEXT = 'Installed editor fixture changed through the native UI.\nFind the qualification needle.\n'
SSH_FIELDS = ('host', 'port', 'user')
MAX_TRANSACTIONS = 128
MAX_DOCUMENT = 16 << 10


class NativeInput(TypedDict):
    format_version: int
    binding: evidence.ExecutionBinding
    vm_id: str


class Focus(TypedDict):
    launch: dict
    entry: dict
    frame: dict
    entry_focused: bool
    frame_active: bool
    frame_visible: bool


class Request(TypedDict):
    format_version: int
    binding: evidence.ExecutionBinding
    transaction_id: str
    operation: str
    ordinal: int
    focus: Focus


class Delivery(TypedDict):
    format_version: int
    execution_nonce: str
    vm_id: str
    transaction_id: str
    operation: str
    ordinal: int
    event_sha256: str
    lease: dict
    qmp_ack: dict


class Acknowledgment(TypedDict):
    format_version: int
    request_sha256: str
    delivery: Delivery


class GuestEvent(TypedDict):
    request: Request
    delivery: Delivery
    focus_after: Focus


def _editor_steps() -> tuple[tuple[str, ...], ...]:
    punctuation = {' ': 'spc', '.': 'dot', '\n': 'ret'}
    rows = [('ctrl', 'a')]
    for char in EDITOR_TEXT:
        if 'A' <= char <= 'Z':
            rows.append(('shift', char.lower()))
        elif 'a' <= char <= 'z':
            rows.append((char,))
        else:
            rows.append((punctuation[char],))
    return tuple([*rows, ('ctrl', 's')])


def _literal_steps(value: str) -> tuple[tuple[str, ...], ...]:
    punctuation = {' ': ('spc',), '.': ('dot',), ':': ('shift', 'semicolon'),
                   '/': ('slash',), '-': ('minus',)}
    return (('ctrl', 'a'), *(('shift', char.lower()) if 'A' <= char <= 'Z' else
        (char,) if char.isascii() and char.isalnum() else punctuation[char] for char in value))


_PROVIDER_STEPS = {'provider-name-v1': _literal_steps(GUI_LABEL),
                   'provider-fixture-credential-v1': _literal_steps(GUI_API_KEY)}
_ENDPOINT_OPERATION = re.compile(r'provider-endpoint-v1-([0-9]{4,5})')


def endpoint_operation(port: int) -> str:
    """The endpoint operation for a fixture bound to `port`: the only parameter is a validated port."""
    gui_endpoint(port)
    return f'provider-endpoint-v1-{port}'



_EDITOR_STEPS = _editor_steps()
_SEARCH_STEPS = (('ctrl', 'a'), *(('spc',) if char == ' ' else (char,)
                  for char in 'qualification needle'), ('ret',))


def steps(operation: str) -> tuple[tuple[str, ...], ...]:
    if not isinstance(operation, str):
        raise ValueError('native input requires a fixed declared operation')
    if operation in _PROVIDER_STEPS:
        return _PROVIDER_STEPS[operation]
    endpoint = _ENDPOINT_OPERATION.fullmatch(operation)
    if endpoint:
        return _literal_steps(gui_endpoint(int(endpoint.group(1))))
    if operation == 'editor-replace-save-v1':
        return _EDITOR_STEPS
    if operation == 'editor-find-needle-v1':
        return _SEARCH_STEPS
    raise ValueError('native input requires a fixed declared operation')


def event_sha256(operation: str, ordinal: int) -> str:
    events = steps(operation)
    if type(ordinal) is not int or not 0 <= ordinal < len(events):
        raise ValueError('native input ordinal differs from its fixed operation')
    return hashlib.sha256(json.dumps(list(events[ordinal]), separators=(',', ':')).encode()).hexdigest()


def nonce(value: str) -> str:
    if not isinstance(value, str) or not re.fullmatch(r'[a-f0-9]{32}', value):
        raise ValueError('native input requires a fresh bounded nonce')
    return value


def canonical(document: dict) -> bytes:
    raw = (json.dumps(document, sort_keys=True, separators=(',', ':'), ensure_ascii=True, allow_nan=False) + '\n').encode()
    if len(raw) > MAX_DOCUMENT:
        raise ValueError('native input document exceeds its bound')
    return raw


def binding(value: dict) -> dict:
    if (not isinstance(value, dict) or set(value) != evidence.ExecutionBinding.__required_keys__
            or type(value['format_version']) is not int or value['format_version'] != 1):
        raise ValueError('native input requires the exact execution binding')
    nonce(value['execution_nonce'])
    for name in ('source_commit', 'driver_tree'):
        if not isinstance(value[name], str) or not re.fullmatch(r'[a-f0-9]{40}', value[name]):
            raise ValueError('native input source binding is invalid')
    for name in ('artifact_id', 'environment_id', 'variant_id'):
        if not isinstance(value[name], str) or not IDENTIFIER.fullmatch(value[name]):
            raise ValueError('native input artifact/environment/variant binding is invalid')
    return value


def process_identity(value: dict) -> dict:
    if (not isinstance(value, dict) or set(value) != PROCESS_FIELDS
            or any(type(number) is not int for number in value.values())
            or value['pid'] <= 1 or value['parent_pid'] < 1 or value['start_time_ticks'] <= 0):
        raise ValueError('native input process identity is invalid')
    return value


def focus(value: dict) -> dict:
    fields = Focus.__required_keys__
    if not isinstance(value, dict) or set(value) != fields:
        raise ValueError('native input focus proof has an unknown shape')
    for name in ('launch', 'entry', 'frame'):
        process_identity(value[name])
    if value['frame'] != value['launch'] or any(value[name] is not True
            for name in ('entry_focused', 'frame_active', 'frame_visible')):
        raise ValueError('native input requires its focused entry and active captured frame')
    return value


def request(document: dict, execution: dict) -> dict:
    binding(execution)
    fields = Request.__required_keys__
    if (not isinstance(document, dict) or set(document) != fields
            or type(document['format_version']) is not int or document['format_version'] != 1
            or document['binding'] != execution):
        raise ValueError('native input request differs from its fresh execution')
    binding(document['binding'])
    nonce(document['transaction_id'])
    event_sha256(document['operation'], document['ordinal'])
    focus(document['focus'])
    canonical(document)
    return document


def request_sha256(document: dict) -> str:
    return hashlib.sha256(canonical(document)).hexdigest()


def acknowledgment(document: dict, pending: dict, vm_id: str) -> dict:
    if (not isinstance(document, dict) or set(document) != Acknowledgment.__required_keys__
            or type(document['format_version']) is not int or document['format_version'] != 1
            or document['request_sha256'] != request_sha256(pending)):
        raise ValueError('native input acknowledgment is stale or differs from its pending step')
    row = document['delivery']
    fields = Delivery.__required_keys__
    if not isinstance(row, dict) or set(row) != fields or type(row['format_version']) is not int or row['format_version'] != 1:
        raise ValueError('native input delivery has an unknown shape')
    expected = {'execution_nonce': pending['binding']['execution_nonce'], 'vm_id': vm_id,
                'transaction_id': pending['transaction_id'], 'operation': pending['operation'],
                'ordinal': pending['ordinal'], 'event_sha256': event_sha256(pending['operation'], pending['ordinal'])}
    if any(type(row[name]) is not type(value) or row[name] != value for name, value in expected.items()):
        raise ValueError('native input delivery differs from its selected step')
    ack = row['qmp_ack']
    if (not isinstance(ack, dict) or set(ack) != {'id', 'return'} or ack['return'] != {}
            or type(ack['id']) is not int or not 0 < ack['id'] < 1 << 31
            or not isinstance(row['lease'], dict) or row['lease'].get('vm_id') != vm_id):
        raise ValueError('native input delivery omitted its actual bounded QMP acknowledgment')
    canonical(document)
    return row
