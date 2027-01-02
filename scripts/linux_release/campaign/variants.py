"""Bind required support variants to actual release, snapshot and monitor facts."""
from __future__ import annotations

import hashlib
from decimal import Decimal
import json
import re

from .environment import query
from ..support_matrix import support
from ..installed_evidence import CaseResult, ObservedEnvironment, ObservedVariant, ReleaseSnapshot
from ..installed_cases.records import CaseUnavailable
from ..support_matrix import variants


def requirements(catalog: dict, environment_id: str, capability: str) -> list[dict]:
    environments = {item['id']: item for item in catalog['environments']}
    if environment_id not in environments:
        raise ValueError('qualification selected an undeclared environment')
    return variants(environments[environment_id], capability, {item['id'] for item in catalog['capabilities']})


def snapshot(value: object, variant: dict) -> dict:
    if not isinstance(value, dict) or set(value) != ReleaseSnapshot.__required_keys__:
        raise ValueError('qualification snapshot requires an exact typed identity')
    release = variant['release']
    pattern = r'[a-f0-9]{40}' if release['snapshot_kind'] == 'nixos-revision' else r'[a-f0-9]{64}'
    if (value['kind'] != release['snapshot_kind'] or value['channel'] != release['channel']
            or not isinstance(value['value'], str) or not re.fullmatch(pattern, value['value'])):
        raise ValueError('qualification snapshot differs from the selected release authority')
    return value


def release_version(os_release: dict, release: dict) -> str | None:
    version = os_release.get('VERSION_ID')
    if release.get("version_precision") == "major" and version:
        version = version.split('.')[0]
    return version


def observed(observations: dict, selected_snapshot: dict, variant_observation: dict, release: dict) -> dict:
    """The admission record of what this guest actually ran on."""
    monitors = variant_observation.get('monitors')
    return ObservedEnvironment(
        os_id=observations['os_release']['ID'], version_id=release_version(observations['os_release'], release),
        snapshot=selected_snapshot, display_protocol=observations['session']['Type'],
        scales_percent=monitors['scales_percent'] if monitors else [],
    )


def observe(variant: dict, selected_snapshot: dict, observations: dict, binding: dict) -> dict:
    snapshot(selected_snapshot, variant)
    release, actual = variant['release'], observations['os_release']
    if actual['ID'] not in release['os_ids']:
        raise ValueError('actual distribution differs from the selected qualification variant')
    version = release_version(actual, release)
    if release['version_id'] is not None and version != release['version_id']:
        raise ValueError('actual release differs from the selected qualification variant')
    if observations['session']['Type'] != variant['display']['protocol']:
        raise ValueError('actual session protocol differs from the selected qualification variant')
    if selected_snapshot['kind'] == 'nixos-revision':
        from ..installed_cases.nix.factory import observe as observe_factory
        factory = observe_factory(binding, selected_snapshot)
    else:
        factory = None
        inventory = json.dumps(observations['packages'], sort_keys=True).encode()
        if hashlib.sha256(inventory).hexdigest() != selected_snapshot['value']:
            raise ValueError('actual installed package snapshot differs from the independently selected plan')
    if variant['display']['xwayland'] == 'disabled' or variant['display']['clipboard_manager'] == 'absent':
        raise CaseUnavailable('actual-xwayland-and-clipboard-absence-observer-required')
    monitors = observe_monitors(observations['session'])
    if monitors['scales_percent'] != sorted(variant['scales_percent']):
        raise ValueError('actual logical monitor scales differ from the selected qualification variant')
    return ObservedVariant(format_version=1, variant=variant, snapshot=selected_snapshot,
                           monitors=monitors, factory=factory)


def is_plasma_session(session: dict) -> bool:
    return session.get('Desktop', '').casefold() in support()['desktops']['Plasma']['session_ids']


def observe_monitors(session: dict) -> dict:
    if is_plasma_session(session):
        from .plasma import observe as plasma_monitors
        return plasma_monitors(session)
    return gnome_monitors(session)


def gnome_monitors(session: dict) -> dict:
    if session.get('Desktop', '').casefold() not in {'gnome', 'ubuntu', 'gnome-xorg'}:
        raise CaseUnavailable('actual-compositor-monitor-observer-required')
    import os
    response = query(['busctl', '--address=unix:path=/run/user/' + str(os.getuid()) + '/bus', '--json=short', 'call',
                      'org.gnome.Mutter.DisplayConfig', '/org/gnome/Mutter/DisplayConfig',
                      'org.gnome.Mutter.DisplayConfig', 'GetCurrentState'])
    if response['exit_code'] != 0:
        raise CaseUnavailable('actual-mutter-monitor-state-unavailable')
    state = json.loads(response['stdout'])
    signature = 'ua((ssss)a(siiddada{sv})a{sv})a(iiduba(ssss)a{sv})a{sv}'
    if set(state) != {'type', 'data'} or state['type'] != signature or len(state['data']) != 4:
        raise ValueError('Mutter monitor state has an unexpected typed shape')
    physical = state['data'][1]
    if not isinstance(physical, list) or not 1 <= len(physical) <= 16:
        raise ValueError('Mutter physical monitor inventory is empty or invalid')
    physical_ids = set()
    for entry in physical:
        if (not isinstance(entry, list) or len(entry) != 3
                or not isinstance(entry[0], list) or len(entry[0]) != 4
                or not all(isinstance(part, str) for part in entry[0])
                or not entry[0][0]):
            raise ValueError('Mutter physical monitor record has an invalid identity')
        physical_ids.add(tuple(entry[0]))
    logical = state['data'][2]
    if not isinstance(logical, list) or not 1 <= len(logical) <= 16:
        raise ValueError('Mutter logical monitor count is invalid')
    scales = []
    for monitor in logical:
        if (not isinstance(monitor, list) or len(monitor) != 7 or type(monitor[2]) not in {int, float}
                or not 1 <= monitor[2] <= 4 or not isinstance(monitor[5], list) or not monitor[5]):
            raise ValueError('Mutter logical monitor has an invalid scale or physical binding')
        for binding in monitor[5]:
            if (not isinstance(binding, list) or len(binding) != 4
                    or not all(isinstance(part, str) for part in binding)
                    or tuple(binding) not in physical_ids):
                raise ValueError('Mutter logical monitor references an unknown or malformed physical monitor')
        exact = Decimal(str(monitor[2])) * 100
        if exact != int(exact):
            raise ValueError('Mutter monitor scale is not an exact declared percentage')
        scales.append(int(exact))
    return {'scales_percent': sorted(set(scales)), 'state': state}


def aggregate(catalog: dict, observations: dict[str, list[tuple[str, dict]]], known: dict) -> list[dict]:
    results = []
    for row_id, variants in sorted(observations.items()):
        selected = known[row_id]
        required = {item['id'] for item in requirements(catalog, selected['environment'], selected['capability'])}
        actual = {identifier: row for identifier, row in variants}
        if len(actual) != len(variants) or set(actual) - required:
            raise ValueError('campaign repeats or invents a required support variant')
        first = next(iter(actual.values()))
        cases = []
        for case_id in selected['cases']:
            samples = [next(case for case in row['cases'] if case['id'] == case_id) for row in actual.values()]
            status = ('failed' if any(case['status'] == 'failed' for case in samples) else
                      'unverified' if set(actual) != required or any(case['status'] != 'passed' for case in samples) else 'passed')
            cases.append(CaseResult(id=case_id, status=status, evidence=[
                record for case in samples for record in case['evidence']
            ]))
        status = ('failed' if any(case['status'] == 'failed' for case in cases) else
                  'unverified' if any(case['status'] != 'passed' for case in cases) else 'passed')
        facts = {name: json.dumps({identifier: {'sha256': hashlib.sha256(row['environment_facts'][name].encode()).hexdigest(),
                                               'bytes': len(row['environment_facts'][name].encode())}
                                  for identifier, row in sorted(actual.items())}, sort_keys=True)
                 for name in first['environment_facts']}
        results.append({**first, 'status': status, 'cases': cases, 'environment_facts': facts,
                        'variants': [entry for row in actual.values() for entry in row['variants']]})
    return results
