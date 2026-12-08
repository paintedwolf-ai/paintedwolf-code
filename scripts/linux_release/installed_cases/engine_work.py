"""Engine work counts between two snapshots, and the analogs judged on them (decision 271).

Each analog names the cause it detects. Counts are cumulative in the engine; a window's work is the
difference between the snapshots taken at its edges, so how long the window took does not matter.
"""
from __future__ import annotations

# Den reads the index summary once on load and once per coverage change of a walk: start, first
# readable generation and final generation.
INDEX_READS_PER_WALK = 3


def _diff(before, after, path: str):
    if isinstance(after, bool) or isinstance(before, bool):
        raise ValueError(f'engine work count {path} is not a count')
    if isinstance(after, int) and isinstance(before, int):
        if after < before:
            raise ValueError(f'engine work count {path} fell between snapshots')
        return after - before
    if isinstance(after, dict) and isinstance(before, dict):
        return {key: _diff(before.get(key, _zero(value)), value, f'{path}.{key}') for key, value in after.items()}
    raise ValueError(f'engine work count {path} changed shape between snapshots')


def _zero(value):
    return {key: _zero(inner) for key, inner in value.items()} if isinstance(value, dict) else 0


def between(before: dict, after: dict) -> dict:
    """Work counted from one snapshot to a later one of the same engine."""
    if not isinstance(before.get('sequence'), int) or not isinstance(after.get('sequence'), int) \
            or after['sequence'] < before['sequence']:
        raise ValueError('engine work snapshots are out of sequence')
    counted = {key: value for key, value in after.items() if key not in ('sequence', 'goroutines')}
    return _diff({key: before.get(key) for key in counted}, counted, 'work')


def _requests(work: dict, operation: str) -> int:
    return work.get('requests_by_operation', {}).get(operation, 0)


def judge_index(work: dict, root_id: str) -> list[dict]:
    """The index window: one walk of the new root, reads only on coverage changes, no write waits."""
    failures = []
    walks = work.get('catalog_walks', {}).get(root_id, {'started': 0, 'completed': 0, 'full': 0})
    if walks != {'started': 1, 'completed': 1, 'full': 1}:
        failures.append({'analog': 'index.repeated-or-missing-walk', 'walks': walks})
    reads = _requests(work, 'getProjectSourceIndex')
    if reads > 1 + INDEX_READS_PER_WALK * walks['started']:
        failures.append({'analog': 'index.status-polls', 'reads': reads, 'walks': walks['started']})
    waited = work.get('catalog_write_admissions', {}).get('waited', 0)
    if waited:
        failures.append({'analog': 'index.blocking-waits', 'waited': waited})
    return failures


def judge_search(work: dict, query: int) -> list[dict]:
    """One entered query: one search request and one fresh engine query, no repeats or polls."""
    requests, queries = _requests(work, 'search'), work.get('search_queries', 0)
    if requests != 1 or queries != 1:
        return [{'analog': 'search.repeated-queries-or-polls', 'query': query, 'requests': requests,
                 'queries': queries}]
    return []


def judge_scan(work: dict) -> list[dict]:
    """The scan window: no scanner waited for a lease or a deferred claim."""
    waited = {name: row.get('waited', 0) for name, row in work.get('broker_acquisitions', {}).items()
              if row.get('waited', 0)}
    deferred = work.get('scan_claims_deferred', 0)
    if waited or deferred:
        return [{'analog': 'scan.queue-or-lease-waits', 'waited': waited, 'deferred': deferred}]
    return []


def judge_startup(counts: dict) -> list[dict]:
    """From engine start: every startup task ran once."""
    repeated = {name: runs for name, runs in counts.get('startup_tasks', {}).items() if runs != 1}
    return [{'analog': 'startup.repeated-task', 'tasks': repeated}] if repeated else []


def judge_session(work: dict, sample: int) -> list[dict]:
    """One session window: one model discovery fetch for the provider it added."""
    fetches = work.get('model_discovery', {}).get('fetches', 0)
    if fetches != 1:
        return [{'analog': 'session.prepare.redundant-discovery', 'sample_index': sample, 'fetches': fetches}]
    return []
