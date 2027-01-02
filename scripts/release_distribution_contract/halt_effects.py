"""Retain the complete halt preparation barrier and each operation owner's selected actions."""
import argparse
import json
import os
from pathlib import Path

from .halt_plan import validate
from .document import snapshot
from .document_schema import require

def native(rows, selected, _ledger):
    from scripts.linux_release.repository_withdrawal import CHANNELS
    selected_bad = {row["channel"]: row["bad"] for row in selected["channels"]}
    channels = set(selected_bad)
    expected = {(family, channel, architecture) for family, channel, architecture in CHANNELS if channel in channels}
    require(isinstance(rows, list) and len(rows) == len(expected) and
            {(row["family"], row["channel"], row["architecture"]) for row in rows} == expected and
            all(row.get("bad") == selected_bad[row["channel"]] for row in rows),
            "native preparation differs from selected channels or omits a package family")
    return [{key: row[key] for key in ("action", "family", "channel", "architecture")} for row in rows]


def ledger(rows, selected, _ledger):
    require({row["version"] for row in rows} == set(selected["bad_versions"]), "negative ledger omits selected versions")
    return rows


def feeds(receipt, selected, ledger_receipt):
    require(receipt["distribution"] == selected and receipt["ledger"] == ledger_receipt,
            "feed preparation differs from shared plan or negative ledger")
    return receipt["actions"]


def nix(receipt, selected, _ledger):
    from scripts.linux_release.support_matrix import nix_systems
    expected = {(bad, system) for bad in selected["bad_versions"] for system in nix_systems().values()}
    rows = receipt["rows"]
    require(set(receipt["bad_versions"]) == set(selected["bad_versions"]) and
            isinstance(rows, list) and len(rows) == len(expected) and
            {(row["version"], row["system"]) for row in rows} == expected,
            "Nix preparation differs from selected versions or omits a system")
    from nix_cache.records import withdrawal_action
    return [withdrawal_action(row) for row in rows]


def distribution(receipt, selected, _ledger):
    selected_channels = {row["channel"]: row for row in selected["channels"]}
    channels = set(selected_channels)
    bad_versions = set(selected["bad_versions"])
    channel_rows = receipt["channels"]
    mirrors = receipt["mirrors"]
    require(set(receipt["bad_versions"]) == bad_versions and
            isinstance(channel_rows, list) and len(channel_rows) == len(channels) and
            {row["channel"] for row in channel_rows} == channels and
            all(row.get("bad") == selected_channels[row["channel"]]["bad"] and
                row.get("last_good") == selected_channels[row["channel"]]["last_good"]
                for row in channel_rows) and
            isinstance(mirrors, list) and len(mirrors) == len(bad_versions) and
            {row["version"] for row in mirrors} == bad_versions,
            "package, mirror, and website preparation differs from selected plan")
    actions = [{"effect": effect, "channel": row["channel"], "action": row[key]}
               for row in channel_rows for effect, key in (("tap", "tap_action"), ("website", "website_action"))]
    return actions + [{"effect": "mirror", "version": row["version"], "action": row["action"]} for row in mirrors]


OWNERS = {"selection": ("halt-distribution.json", None), "native": ("linux-withdrawal.json", native),
          "ledger": ("halt-ledger.json", ledger), "feeds": ("prepared-halt/prepared.json", feeds),
          "nix": ("nix-withdrawal.json", nix), "distribution": ("withdrawal.json", distribution)}
FILES = {name: fields[0] for name, fields in OWNERS.items()}


def admit(directory, outcomes):
    require(isinstance(outcomes, dict) and set(outcomes) == set(FILES), 'halt barrier requires every preparation outcome')
    evidence, values = {}, {}
    for owner, relative in FILES.items():
        try:
            require(outcomes[owner] == 'success', 'operation owner did not complete preparation')
            path = directory / relative
            captured, raw = snapshot(path, retain=True, limit=16 << 20)
            values[owner] = json.loads(raw)
            evidence[owner] = {'sha256': captured['sha256'], 'actions': []}
        except (OSError, ValueError) as error:
            refusal = {'action': 'refuse', 'code': 'preparation_incomplete', 'reason': str(error)}
            diagnostic = directory / ('halt-' + owner + '-refusal.log')
            if diagnostic.is_file():
                try:
                    _, raw = snapshot(diagnostic, retain=True, limit=65536)
                    refusal['diagnostic'] = raw.decode('utf-8', errors='replace')
                except (OSError, ValueError):
                    refusal['diagnostic'] = 'preparation diagnostic could not be captured within its bound'
            evidence[owner] = {'actions': [refusal]}
    selected = None
    if 'selection' in values:
        try:
            selected = validate(values['selection'])
            evidence['selection']['actions'] = [{'channel': row['channel'], 'action': 'selected', 'version': row['bad']}
                                                for row in selected['channels']]
        except (KeyError, TypeError, ValueError) as error:
            selected = None
            evidence['selection']['actions'] = [{'action': 'refuse', 'code': 'invalid_selection', 'reason': str(error)}]
    for owner, (_, inspect) in OWNERS.items():
        if inspect is None or owner not in values:
            continue
        if selected is None:
            evidence[owner]['actions'] = [{'action': 'refuse', 'code': 'invalid_selection', 'reason': 'shared selection did not prepare'}]
            continue
        try:
            actions = inspect(values[owner], selected, values.get("ledger"))
            require(all(row['action'] in {'withdraw', 'keep'} for row in actions), 'operation owner returned an unsupported action')
            evidence[owner]['actions'] = actions
        except (KeyError, TypeError, ValueError) as error:
            evidence[owner]['actions'] = [{'action': 'refuse', 'code': 'inconsistent_preparation', 'reason': str(error)}]
    complete = all(outcomes[owner] == 'success' for owner in FILES) and not any(
        row['action'] == 'refuse' for record in evidence.values() for row in record['actions'])
    return {'schema_version': 1, 'complete': complete, 'effects': evidence}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--directory', type=Path, required=True)
    args = parser.parse_args()
    result = admit(args.directory, json.loads(os.environ['HALT_PREPARATION_OUTCOMES']))
    (args.directory / 'halt-effects.json').write_text(json.dumps(result, indent=2) + '\n')
    if not result['complete']:
        parser.exit(1, 'halt preparation refused; no effect may apply; see halt-effects.json\n')


if __name__ == '__main__':
    main()
