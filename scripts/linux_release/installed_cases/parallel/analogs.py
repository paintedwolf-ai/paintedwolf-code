"""Structural analogs of the parallel workload's cost, read from host state rather than the clock.

Each analog detects one cause of a slow index display, a sluggish search or a slow scan. Elapsed times are
recorded as evidence and judge nothing; an analog whose host facts a run could not read leaves the run
unverified (decision 271).
"""
from __future__ import annotations

from pathlib import Path
import sqlite3
import stat

from . import workload
from .. import engine_work as work_snapshot

MAX_STORES = 64
FILES = workload.DIRECTORIES * workload.FILES_PER_DIRECTORY
# The API operation each entered query runs as; its waits and polls count under it.
SEARCH_OPERATION = 'search'


_EXPECTED_FIXTURE_PATHS = tuple(f'module_{d}/file_0.py' for d in range(workload.DIRECTORIES))


def index_stores(config: Path, *, exclude_stores: set[str] | None = None) -> list[dict]:
    """Facts of every file-index store holding the fixture: one per root is expected."""
    directory = config / 'cache' / 'sourcecatalog' / 'tree-v1'
    try:
        paths = sorted(directory.glob('*.db'))[:MAX_STORES]
    except OSError:
        return []
    placeholders = ','.join('?' for _ in _EXPECTED_FIXTURE_PATHS)
    query = (
        f"SELECT count(DISTINCT path) FROM nodes WHERE path IN ({placeholders}) "
        "AND name='file_0.py' AND indexed=1 AND regular=1"
    )
    stores = []
    for path in paths:
        if exclude_stores and path.name in exclude_stores:
            continue
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid != Path(config).lstat().st_uid:
            continue
        connection = sqlite3.connect(path.as_uri() + '?mode=ro', uri=True, timeout=1)
        try:
            connection.execute('PRAGMA query_only = ON')
            holds = connection.execute(query, _EXPECTED_FIXTURE_PATHS).fetchone()[0]
            if holds != workload.DIRECTORIES:
                continue
            complete = connection.execute('SELECT complete FROM meta WHERE id=1').fetchone()
            files = connection.execute('SELECT files FROM totals WHERE id=1').fetchone()
            stores.append({
                'complete': bool(complete and complete[0]),
                'files': files[0] if files else None,
                'faults': connection.execute('SELECT count(*) FROM faults').fetchone()[0],
                'frontier': connection.execute('SELECT count(*) FROM frontier').fetchone()[0],
            })
        except sqlite3.DatabaseError:
            continue
        finally:
            connection.close()
    return stores


def engine_work(opened: dict, finished: dict, searches: list, search_opening: list, root_id: str) -> dict:
    """Counted engine work: from project open to scan finished, per search, and since engine start; lease waits
    are kept as evidence when the engine reports capacity."""
    work = {'root_id': root_id, 'workload': work_snapshot.between(opened, finished),
            'searches': [work_snapshot.between(before, after) for before, after in searches],
            'search_opening': work_snapshot.between(*search_opening),
            'since_start': finished['counters'], 'finished': {'counters': finished['counters'],
                                                              'gauges': finished['gauges']}}
    if work_snapshot.lease_bounds_read(work['finished']):
        work['leases'] = work_snapshot.lease_evidence(work['workload'], work['finished'])
    if work_snapshot.waits_read(finished):
        work['waits'] = work_snapshot.wait_evidence(work['workload'])
    return work


def judge(result: dict) -> list[dict]:
    """Analog failures: each names the cause it detects and what the host recorded."""
    failures = []

    def fail(cause: str, **observed):
        failures.append({'analog': cause, **observed})

    stores = result.get('index_stores')
    if stores is not None:
        if len(stores) != 1:
            fail('index.duplicate-or-missing-store', stores=len(stores))
        for store in stores:
            if not store['complete'] or store['files'] != FILES or store['faults'] or store['frontier']:
                fail('index.incomplete-or-redundant-coverage', store=store, expected_files=FILES)
    if result.get('index_count_mounts') not in (None, 1):
        fail('index.count-remounted', mounts=result['index_count_mounts'])
    for index, rows in enumerate(result.get('search_rows') or []):
        if rows is not None and rows != 1:
            fail('search.extra-rows-returned', query=index, rows=rows)
    for index, mounts in enumerate(result.get('search_row_mounts') or []):
        if mounts is not None and mounts != 1:
            fail('search.result-remounted', query=index, mounts=mounts)
    work = result.get('engine_work')
    if work is not None:
        failures.extend(work_snapshot.judge_index(work['workload'], work['root_id']))
        for index, searched in enumerate(work['searches']):
            failures.extend(work_snapshot.judge_search(searched, index))
        if work_snapshot.search_budgets_read(work['since_start']):
            failures.extend(work_snapshot.judge_search_budgets(work['search_opening'], 'opening'))
            for index, searched in enumerate(work['searches']):
                failures.extend(work_snapshot.judge_search_budgets(searched, f'query-{index}'))
        if work_snapshot.waits_read(work['finished']):
            declared = work['finished']['gauges']['declared_waits']
            failures.extend(work_snapshot.judge_waits(work['search_opening'], declared, 'search', {SEARCH_OPERATION},
                                                      window='opening'))
            for index, searched in enumerate(work['searches']):
                failures.extend(work_snapshot.judge_waits(searched, declared, 'search', {SEARCH_OPERATION},
                                                          window=f'query-{index}'))
        failures.extend(work_snapshot.judge_claims(work['workload']))
        if work_snapshot.lease_bounds_read(work['finished']):
            failures.extend(work_snapshot.judge_scan(work['workload']))
        failures.extend(work_snapshot.judge_startup(work['since_start']))
    ledger = result.get('scan_ledger')
    if ledger is not None:
        full = [row for row in ledger['assessments'] if row['target_kind'] == 'full']
        if len(ledger['assessments']) != 1 or len(full) != 1 or not full[0]['complete']:
            fail('scan.more-than-one-assessment', assessments=ledger['assessments'])
        required = {scanner for row in full for scanner in row['required_scanners']}
        by_scanner: dict[str, list[dict]] = {}
        for scan in ledger['scans']:
            by_scanner.setdefault(scan['scanner_id'], []).append(scan)
        for scanner in sorted(required | set(by_scanner)):
            runs = by_scanner.get(scanner, [])
            if (scanner not in required or len(runs) != 1 or runs[0]['status'] != 'complete'
                    or runs[0]['attempt'] != 1 or runs[0]['replaced']):
                fail('scan.rescan-or-retry', scanner=scanner, runs=runs, required=scanner in required)
    return failures


def covered(result: dict) -> dict:
    """Whether each analog had host facts to read; an analog without facts leaves the run unverified."""
    return {
        'index_store': result.get('index_stores') is not None,
        'index_count_mounts': result.get('index_count_mounts') is not None,
        'search_rows': bool(result.get('search_rows')) and None not in result['search_rows'],
        'search_row_mounts': bool(result.get('search_row_mounts')) and None not in result['search_row_mounts'],
        'scan_ledger': result.get('scan_ledger') is not None,
        'engine_work': result.get('engine_work') is not None
                       and len(result['engine_work']['searches']) == len(workload.SEARCH_TARGETS),
        'search_budgets': result.get('engine_work') is not None
                          and work_snapshot.search_budgets_read(result['engine_work']['since_start']),
        'lease_bounds': result.get('engine_work') is not None
                        and work_snapshot.lease_bounds_read(result['engine_work']['finished']),
        'search_waits': result.get('engine_work') is not None
                        and work_snapshot.waits_read(result['engine_work']['finished']),
    }
