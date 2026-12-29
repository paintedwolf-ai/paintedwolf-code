"""The engine's work counts from its opt-in profile snapshot, and the analogs judged on them (decision 271).

The engine writes engine-work.json in its profile when settings.yaml enables `diagnostics.work_snapshot`.
Counts are cumulative; a window's work is the difference between the snapshots at its edges, so how long
the window took does not matter. Each analog names the cause it detects.
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import stat
import time

from .records import CaseUnavailable

SNAPSHOT_FORMAT = 1
SNAPSHOT_SETTINGS = 'diagnostics:\n  work_snapshot: true\n'
SNAPSHOT_LIMIT = 1 << 20


def profile_dir() -> Path:
    return Path.home() / '.config' / 'paintedwolf'


def enable_snapshot() -> Path | None:
    """Opt the scratch profile into the work snapshot; returns the settings file to remove afterwards."""
    settings = profile_dir() / 'settings.yaml'
    if settings.exists():
        if settings.read_text() != SNAPSHOT_SETTINGS:
            raise CaseUnavailable('scratch profile already has device settings; preserving them')
        return None
    settings.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    descriptor = os.open(settings, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, 'w') as stream:
        stream.write(SNAPSHOT_SETTINGS)
    return settings


def disable_snapshot(settings: Path | None) -> None:
    if settings is not None:
        settings.unlink(missing_ok=True)
        (profile_dir() / 'engine-work.json').unlink(missing_ok=True)


def forget_snapshot() -> None:
    """Remove a stopped engine's snapshot so the next engine's first write is the only one read."""
    (profile_dir() / 'engine-work.json').unlink(missing_ok=True)


def started_read(sleep=time.sleep) -> dict:
    """The first quiescent snapshot of an engine that has just started and not yet written one."""
    for _ in range(QUIESCENT_READS):
        if (profile_dir() / 'engine-work.json').exists():
            return quiescent(read, sleep)
        sleep(0.25)
    raise CaseUnavailable('installed engine did not write its work snapshot')


def read() -> dict:
    """One validated snapshot: {sequence, counters: {family: {name: n}}, goroutines}."""
    path = profile_dir() / 'engine-work.json'
    try:
        descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except FileNotFoundError as error:
        raise CaseUnavailable('installed engine does not keep its work snapshot') from error
    with os.fdopen(descriptor, 'rb') as stream:
        info = os.fstat(stream.fileno())
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o600
                or info.st_size > SNAPSHOT_LIMIT):
            raise ValueError('engine work snapshot is not a private owned regular file')
        body = json.loads(stream.read(SNAPSHOT_LIMIT + 1))
    if not isinstance(body, dict) or body.get('format') != SNAPSHOT_FORMAT or type(body.get('sequence')) is not int:
        raise CaseUnavailable('installed engine does not report its work counts')
    counters, gauges = body.get('counters'), body.get('gauges')
    if not isinstance(counters, dict) or not isinstance(gauges, dict) or 'runtime' not in counters or any(
            not isinstance(family, dict) or any(type(value) is not int or value < 0 for value in family.values())
            for family in counters.values()):
        raise CaseUnavailable('installed engine reported invalid work counts')
    goroutines = (gauges.get('runtime') or {}).get('goroutines')
    if type(goroutines) is not int or goroutines <= 0:
        raise CaseUnavailable('installed engine does not report its goroutines')
    if any(not isinstance(family, dict) or any(type(value) is not int or value < 0 for value in family.values())
           for family in gauges.values()):
        raise CaseUnavailable('installed engine reported invalid work gauges')
    return {'sequence': body['sequence'], 'counters': counters, 'gauges': gauges, 'goroutines': goroutines}


# A hang backstop for a request that never returns; quiescence itself is a counted fact.
QUIESCENT_READS = 240


def requests_answered(counters: dict) -> bool:
    """Every request the engine started has returned; event streams are counted apart."""
    started, completed = counters.get('api_requests') or {}, counters.get('api_requests_completed') or {}
    return all(completed.get(operation, 0) == count for operation, count in started.items())


def quiescent(read, sleep=time.sleep) -> dict:
    """The first read with every started request answered, so a window never opens or closes on one in flight."""
    for _ in range(QUIESCENT_READS):
        snapshot = read()
        if requests_answered(snapshot['counters']):
            return snapshot
        sleep(0.25)
    raise ValueError('engine requests did not all complete before the window edge')


def quiescent_read() -> dict:
    return quiescent(read)


def between(before: dict, after: dict) -> dict:
    """Counted work from one snapshot to a later one of the same engine: {family: {name: n}}."""
    if after['sequence'] < before['sequence']:
        raise ValueError('engine work snapshots are out of sequence')
    for family, earlier in before['counters'].items():
        later = after['counters'].get(family, {})
        for name, value in earlier.items():
            if value > 0 and name not in later:
                raise ValueError(f'engine work count {family}.{name} disappeared between snapshots')
    work = {}
    for family, names in after['counters'].items():
        earlier = before['counters'].get(family, {})
        work[family] = {name: value - earlier.get(name, 0) for name, value in names.items()}
        if any(value < 0 for value in work[family].values()):
            raise ValueError(f'engine work count {family} fell between snapshots')
    return work


def _count(work: dict, family: str, name: str) -> int:
    return work.get(family, {}).get(name, 0)


# Den reads the index summary once on open and once per coverage event; a cold walk sends at most
# three (pass started, first readable generation, final generation) and Den polls on no timer.
COVERAGE_EVENTS_PER_WALK = 3


def judge_index(work: dict, root_id: str) -> list[dict]:
    """The index window: one full walk of the new root, one summary read per coverage event, no write waits."""
    failures = []
    walks = {kind: _count(work, f'catalog_walks_{kind}', root_id) for kind in ('started', 'completed', 'full')}
    if walks != {'started': 1, 'completed': 1, 'full': 1}:
        failures.append({'analog': 'index.repeated-or-missing-walk', 'walks': walks})
    reads = _count(work, 'api_requests', 'getProjectSourceIndex')
    if reads > 1 + COVERAGE_EVENTS_PER_WALK * walks['started']:
        failures.append({'analog': 'index.status-polls', 'reads': reads, 'walks': walks['started']})
    waited = _count(work, 'catalog_write_admissions', 'waited')
    if waited:
        failures.append({'analog': 'index.blocking-waits', 'waited': waited})
    return failures


def judge_search(work: dict, query: int) -> list[dict]:
    """One entered query: one search request and one fresh engine query, no repeats or polls."""
    requests, queries = _count(work, 'api_requests', 'search'), _count(work, 'search', 'queries')
    if requests != 1 or queries != 1:
        return [{'analog': 'search.repeated-queries-or-polls', 'query': query, 'requests': requests,
                 'queries': queries}]
    return []


def lease_bounds_read(finished: dict) -> bool:
    """Whether the engine reports each broker resource's capacity and releases, which the lease bar needs."""
    return 'broker_capacity' in finished['gauges'] and 'broker_released' in finished['counters']


def lane_capacity(capacity: dict, resource: str) -> int:
    """The capacity one root's requests compete for: a bounded lane, else the share left after the
    interactive reserve (scanner work is background), else the total."""
    for key in (f'{resource}.per_lane', f'{resource}.background', resource):
        if key in capacity:
            return capacity[key]
    return 0


def lease_evidence(work: dict, finished: dict) -> dict:
    """Per resource: waits, peak requesters and the lane capacity they competed for. Waiting at capacity is the
    broker working as designed, so these are recorded, not judged."""
    peaks, capacity = finished['counters'].get('broker_peak_requesters', {}), finished['gauges']['broker_capacity']
    return {resource: {'waited': _count(work, 'broker_waited', resource), 'peak_requesters': peaks.get(resource, 0),
                       'capacity': lane_capacity(capacity, resource)}
            for resource in sorted(set(work.get('broker_acquired', {})) | set(work.get('broker_waited', {})))}


def search_budgets_read(counters: dict) -> bool:
    """Whether the engine counts search queries by budget and their answers' issues."""
    return 'search_queries_by_budget' in counters


def judge_search_budgets(work: dict, window: str) -> list[dict]:
    """One window of searches: exactly one interactive query, and complete refinements only after an
    interactive answer that reported an issue. Which issues Den refines on is product logic; the reasons
    are recorded, not judged."""
    interactive = _count(work, 'search_queries_by_budget', 'interactive')
    complete = _count(work, 'search_queries_by_budget', 'complete')
    issues = {key.split('.', 1)[1]: value for key, value in work.get('search_answer_issues', {}).items()
              if key.startswith('interactive.') and value}
    with_issue = min(interactive, 1) if issues else 0
    if interactive != 1 or complete > with_issue:
        return [{'analog': 'search.unexpected-queries', 'window': window, 'interactive': interactive,
                 'complete': complete, 'interactive_issues': issues}]
    return []


def judge_scan(work: dict) -> list[dict]:
    """Broker leases over the window, per resource: no grant delayed while a slot was free, and every
    acquisition released by the end."""
    failures = []
    for resource in sorted(set(work.get('broker_acquired', {})) | set(work.get('broker_released', {}))
                           | set(work.get('broker_delayed_with_free_slot', {}))):
        delayed = _count(work, 'broker_delayed_with_free_slot', resource)
        acquired, released = _count(work, 'broker_acquired', resource), _count(work, 'broker_released', resource)
        if delayed or released != acquired:
            failures.append({'analog': 'scan.lease-delayed-or-unreleased', 'resource': resource,
                             'delayed_with_free_slot': delayed, 'acquired': acquired, 'released': released})
    return failures


def judge_claims(work: dict) -> list[dict]:
    """The scan window: no scanner claim was deferred."""
    deferred = _count(work, 'scan', 'claims_deferred')
    return [{'analog': 'scan.claims-deferred', 'deferred': deferred}] if deferred else []


def judge_startup(counts: dict) -> list[dict]:
    """From engine start: every startup task ran once."""
    repeated = {name: runs for name, runs in counts.get('startup_tasks', {}).items() if runs != 1}
    return [{'analog': 'startup.repeated-task', 'tasks': repeated}] if repeated else []


def judge_session(work: dict, sample: int) -> list[dict]:
    """One session window: one model discovery fetch for the provider it added."""
    fetches = sum(work.get('model_discovery_fetches', {}).values())
    if fetches != 1:
        return [{'analog': 'session.prepare.redundant-discovery', 'sample_index': sample, 'fetches': fetches}]
    return []


# Waits and polls made outside any operation; recorded as evidence.
BACKGROUND = 'background'


def waits_read(snapshot: dict) -> bool:
    """Whether the engine counts blocking waits and polls by operation and declares its designed waits."""
    return 'declared_waits' in snapshot['gauges']


def _by_operation(work: dict, family: str) -> dict:
    """Nonzero counts of a family keyed <operation>.<name>, grouped by operation."""
    grouped: dict[str, dict] = {}
    for key, count in work.get(family, {}).items():
        operation, _, name = key.partition('.')
        if count:
            grouped.setdefault(operation, {})[name] = count
    return grouped


def _runs(work: dict, operation: str) -> int:
    """Runs of an operation in a window: its requests for an API operation, otherwise one."""
    return work.get('api_requests', {}).get(operation, 1)


def undeclared_waits(work: dict, declared: dict, operations: set[str] | None = None) -> dict:
    """Waits made for operations (all but background, or only those named) beyond what each declares per run."""
    excess = {}
    for operation, kinds in _by_operation(work, 'blocking_waits').items():
        if operation == BACKGROUND or (operations is not None and operation not in operations):
            continue
        for kind, count in kinds.items():
            key = f'{operation}.{kind}'
            if count > declared.get(key, 0) * _runs(work, operation):
                excess[key] = count
    return excess


def polls(work: dict, operations: set[str] | None = None) -> dict:
    """Sleep-and-recheck iterations in a window, for the named operations or for all."""
    return {f'{operation}.{name}': count for operation, names in _by_operation(work, 'poll_iterations').items()
            if operations is None or operation in operations for name, count in names.items()}


def judge_waits(work: dict, declared: dict, analog: str, operations: set[str] | None = None, **context) -> list[dict]:
    """A window of an operation the user waits on: no polls, and only the blocking waits the engine declares."""
    failures = []
    polled = polls(work, operations)
    if polled:
        failures.append({'analog': f'{analog}.polls', 'polls': polled, **context})
    excess = undeclared_waits(work, declared, operations)
    if excess:
        failures.append({'analog': f'{analog}.blocking-waits', 'waits': excess, 'declared': declared, **context})
    return failures


def declared_wait_counts(work: dict, declared: dict) -> dict:
    """Each declared wait's count in a window, zero when it did not occur."""
    return {key: work.get('blocking_waits', {}).get(key, 0) for key in sorted(declared)}


def judge_fixed_waits(windows: list[dict], declared: dict, analog: str) -> list[dict]:
    """Declared waits per run stay the same across runs: they must not grow with turns or sessions."""
    counts = [declared_wait_counts(window, declared) for window in windows]
    if any(count != counts[0] for count in counts):
        return [{'analog': f'{analog}.declared-waits-grew', 'per_run': counts}]
    return []


def wait_evidence(work: dict) -> dict:
    """Blocking waits and polls by operation, background included."""
    return {'blocking_waits': _by_operation(work, 'blocking_waits'), 'polls': _by_operation(work, 'poll_iterations')}
