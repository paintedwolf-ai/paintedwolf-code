"""Structural analogs of the parallel workload's cost, read from host state rather than the clock.

Each analog detects one cause of a slow index display, a sluggish search or a slow scan. Causes
that no host fact can show yet are listed in OPEN_CAUSES; their time ceilings stay in force.
"""
from __future__ import annotations

from pathlib import Path
import sqlite3
import stat

from . import workload

MAX_STORES = 64
FILES = workload.DIRECTORIES * workload.FILES_PER_DIRECTORY

# Causes of each concern that the shipped build exposes no structured fact for.
OPEN_CAUSES = {
    'index_ready_ms': ('repeated-walks-of-an-unchanged-root', 'polling-instead-of-a-completion-event',
                       'blocking-waits-before-publication'),
    'search_result_ms': ('repeated-queries-per-entry', 'polling-instead-of-a-result-event',
                         'blocking-waits-before-results'),
    'scan_complete_ms': ('queueing-or-lease-waits-between-scanners',),
}


def index_stores(config: Path) -> list[dict]:
    """Facts of every file-index store holding the fixture: one per root is expected."""
    directory = config / 'cache' / 'sourcecatalog' / 'tree-v1'
    try:
        paths = sorted(directory.glob('*.db'))[:MAX_STORES]
    except OSError:
        return []
    stores = []
    for path in paths:
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid != Path(config).lstat().st_uid:
            continue
        connection = sqlite3.connect(path.as_uri() + '?mode=ro', uri=True, timeout=1)
        try:
            connection.execute('PRAGMA query_only = ON')
            holds = connection.execute(
                "SELECT count(*) FROM nodes WHERE name='file_0.py' AND indexed=1 AND regular=1").fetchone()[0]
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
    """Whether each analog had host facts to read; an analog without facts leaves its cause open."""
    return {
        'index_store': result.get('index_stores') is not None,
        'index_count_mounts': result.get('index_count_mounts') is not None,
        'search_rows': bool(result.get('search_rows')) and None not in result['search_rows'],
        'search_row_mounts': bool(result.get('search_row_mounts')) and None not in result['search_row_mounts'],
        'scan_ledger': result.get('scan_ledger') is not None,
    }
