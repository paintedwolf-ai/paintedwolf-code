"""Select the fast tier's phases without dropping checks."""
from fnmatch import fnmatchcase
from pathlib import PurePosixPath
import re
from types import SimpleNamespace

from verification_plan import catalog


def coverage_partition(changed, metadata, exclude):
    from coverage_changes import go_touched
    touched = go_touched(changed, metadata, exclude)
    return {'./' + PurePosixPath(metadata[package]['dir']).relative_to('lycaon').as_posix()
            for package in touched if metadata[package]['tested']}


def go_change(scope):
    """Whether the change can alter what Go compiles; a scope without one is treated as such."""
    return scope is None or scope['full'] or any(
        path.endswith('.go') or path in {'lycaon/go.mod', 'lycaon/go.sum'} for path in scope.get('paths', []))


def check_phases(targets, scope):
    """Native admission, then the checks with the drift checks the change reaches; the cross-platform build
    only when Go can compile differently."""
    from ci_policy.native_admission import commands as native_commands
    if not go_change(scope):
        targets = [target for target in targets if target != 'build:cross']
    runs = drift_runs(scope)
    stages = [run[0] for run in runs if len(run) == 1]
    return [*native_commands(scope), ['./task', *targets, *stages], *(['./task', *run] for run in runs if len(run) > 1)]


def drift_runs(scope):
    """The plan's drift checks a change reaches: through an input glob, or through its generators' Go imports,
    which include the files the imported packages embed. A scope without a base, or a Go graph that cannot be
    resolved, reaches them all."""
    entries = list(catalog()['ready_drift'].values())
    if scope is None or scope['full']:
        return [entry['run'] for entry in entries]
    paths = scope.get('paths', [])
    selected = [entry for entry in entries
                if any(fnmatchcase(path, pattern) for path in paths for pattern in entry['inputs'])]
    pending = [entry for entry in entries if 'generators' in entry and entry not in selected]
    if pending and any(path.startswith('lycaon/') for path in paths):
        from ci_policy.impact import go_scope
        reached = go_scope(scope)
        selected += [entry for entry in pending if reached is None or any(g in reached for g in entry['generators'])]
    return [entry['run'] for entry in entries if entry in selected]


def test_phases(scope):
    """Repository contracts, the affected short tests that changed coverage does not already run, then the
    integration tests of the packages the change edits."""
    phases, packages = short_phases(scope)
    return [*phases, ['./task', 'test:integration:changes']], packages


def short_phases(scope):
    from ci_policy.impact import go_scope
    contracts = ['./task', 'test:contract', '--', './test/contract/...']
    if scope is None:
        return [contracts, ['./task', 'test:short']], None
    from coverage_changes import go_changed_files
    packages = go_scope(scope)
    recipe = catalog()['go']['test:short']
    exclude = re.compile(recipe['exclude'])
    covered = set()
    changed = go_changed_files(SimpleNamespace(paths=scope.get('paths', [])))
    # Only this recipe is identical to the short tests coverage actually runs.
    if changed and recipe['options'] == []:
        from coverage_changes import go_packages
        metadata = go_packages()
        if packages is None:
            packages = sorted('./' + PurePosixPath(info['dir']).relative_to('lycaon').as_posix()
                              for info in metadata.values())
        covered = coverage_partition(changed, metadata, exclude)
    if packages is None:
        return [contracts, ['./task', 'test:short']], None
    packages = [package for package in packages if not exclude.search('/' + package.removeprefix('./'))]
    remaining = [package for package in packages if package not in covered]
    return [contracts, *([['./task', 'test:short', '--', *remaining]] if remaining else [])], packages
