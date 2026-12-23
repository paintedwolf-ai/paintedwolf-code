"""Select early checks before a pull request enters integration."""
from fnmatch import fnmatchcase

from ci_policy.native_impact import dependencies as native_dependencies
from verification_plan import catalog


def _reaches_go(path):
    if not path.startswith('lycaon/'):
        return False
    dependency = native_dependencies(path)
    return dependency is None or bool(dependency['go'])


def admission_runs(lane, scope, resolve=True):
    """The admission lane's early checks a change reaches: through their input globs, or through Go's resolved
    imports of the package a check names. A scope without a base, a broad one, or a Go graph that cannot be
    resolved runs them all. Without `resolve` a Go change counts as reaching every named package, which is enough
    to provision the lane. Package lint needs no build, so a packaging change meets it before the queue."""
    checks = lane.get('admission_checks', [])
    if scope is None or scope['full']:
        return [check['run'] for check in checks]
    paths = scope['paths']
    selected = [check for check in checks
                if any(fnmatchcase(path, pattern) for path in paths for pattern in check.get('inputs', []))]
    pending = [check for check in checks if 'package' in check and check not in selected]
    if pending and any(_reaches_go(path) for path in paths):
        reached = None
        if resolve:
            from ci_policy.impact import go_scope
            reached = go_scope(scope)
        selected += [check for check in pending if reached is None or check['package'] in reached]
    return [check['run'] for check in checks if check in selected]


def commands(scope):
    admission = next((lane for lane in catalog()['ci'].values() if lane.get('phases') == 'admission'), {})
    return [['./task', *run] for run in admission_runs(admission, scope)]
