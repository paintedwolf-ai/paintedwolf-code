"""Select early checks before a pull request enters integration."""
from fnmatch import fnmatchcase

from verification_plan import catalog


def admission_runs(lane, scope):
    """The admission lane's early checks a change reaches through their input globs; a scope without a base,
    or a broad one, runs them all. Package lint needs no build, so a packaging change meets it before the queue."""
    checks = lane.get('admission_checks', [])
    if scope is None or scope['full']:
        return [check['run'] for check in checks]
    return [check['run'] for check in checks
            if any(fnmatchcase(path, pattern) for path in scope['paths'] for pattern in check['inputs'])]


def commands(scope):
    admission = next((lane for lane in catalog()['ci'].values() if lane.get('phases') == 'admission'), {})
    return [['./task', *run] for run in admission_runs(admission, scope)]
