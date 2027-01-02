"""Validate source metadata before expensive hosted planning."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess

from ci_policy.github import api, repository


def rejection(event):
    pull = event.get('pull_request', {})
    # Bot certification follows successful CI through the trusted workflow_run route.
    if pull.get('user', {}).get('login') == 'dependabot[bot]':
        return None
    head = pull.get('head', {}).get('sha', '')
    if not isinstance(head, str) or not re.fullmatch(r'[0-9a-f]{40}', head):
        return None
    try:
        state = api(f'{repository()}/commits/{head}/status?per_page=100', timeout=15)
        if state.get('sha') != head:
            return None
        for row in state.get('statuses', []):
            if row.get('context') == 'DCO-owned':
                return {'head': head, 'state': row['state']} if row.get('state') in {'failure', 'error'} else None
    except (KeyError, TypeError, AttributeError, ValueError, OSError, subprocess.SubprocessError):
        return None
    return None



def _locked_packages(raw: str) -> dict[str, str]:
    """Each registry package bun.lock selects, as name@version with its integrity."""
    # bun.lock is JSON with trailing commas. Strings are kept as they are.
    lock = json.loads(re.sub(r'("(?:[^"\\]|\\.)*")|,(?=\s*[}\]])', lambda match: match[1] or '', raw))
    result = {}
    for key, row in lock['packages'].items():
        if not isinstance(row, list) or len(row) < 2 or not all(isinstance(row[index], str) for index in (0, -1)):
            raise ValueError(f'bun.lock entry {key} has no package integrity to compare')
        result[row[0]] = row[-1]
    return result


def _expressed_packages(raw: str) -> dict[str, str]:
    """Each package bun.nix fetches, as name@version with its integrity."""
    return dict(re.findall(r'^  "([^"]+)" = fetchurl \{[^}]*?\bhash = "([^"]+)";', raw, re.MULTILINE))


def require_nix_bun(root: Path) -> None:
    identity = json.loads((root / 'packaging/nix/bun-lock.json').read_text())
    if not isinstance(identity, dict) or set(identity) != {
            'source_sha256', 'expression_sha256', 'generator_revision'}:
        raise ValueError('Nix Bun identity has an unsupported shape')
    revision = json.loads((root / 'flake.lock').read_text())['nodes']['bun2nix']['locked']['rev']
    lock = (root / 'lycaon-den/bun.lock').read_bytes()
    expression = (root / 'packaging/nix/bun.nix').read_bytes()
    expected = {
        'source_sha256': hashlib.sha256(lock).hexdigest(),
        'expression_sha256': hashlib.sha256(expression).hexdigest(),
        'generator_revision': revision,
    }
    changed = [field for field, value in expected.items() if identity[field] != value]
    if changed:
        raise ValueError('Nix Bun inputs are stale (' + ', '.join(changed) +
                         '); run ./task codegen:dependency-inventory -- --nix-bun')
    locked, expressed = _locked_packages(lock.decode()), _expressed_packages(expression.decode())
    differing = sorted(name for name in locked.keys() | expressed.keys() if locked.get(name) != expressed.get(name))
    if differing:
        raise ValueError('packaging/nix/bun.nix does not fetch the packages of lycaon-den/bun.lock (' +
                         ', '.join(differing[:5]) + (', ...' if len(differing) > 5 else '') +
                         '); run ./task codegen:dependency-inventory -- --nix-bun')


def main():
    if os.environ.get('GITHUB_EVENT_NAME') != 'pull_request':
        return 0
    with Path(os.environ['GITHUB_EVENT_PATH']).open() as source:
        failed = rejection(json.load(source))
    if failed:
        print('::error title=Commit certification::DCO-owned rejected this head; repair certification before verification.')
        print(json.dumps(failed, sort_keys=True))
        return 1
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
