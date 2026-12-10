"""Parallel workload analogs read host state and fail on redundant index, search and scan work."""
from contextlib import contextmanager
import copy
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import profile_observer
from linux_release.installed_cases.parallel import analogs, gui

SETTLED = {
    'index_stores': [{'complete': True, 'files': 2000, 'faults': 0, 'frontier': 0}],
    'index_count_mounts': 1, 'search_rows': [1] * 5, 'search_row_mounts': [1] * 5,
    'scan_ledger': {'assessments': [{'target_kind': 'full', 'complete': True, 'required_scanners': ['a', 'b']}],
                    'scans': [{'scanner_id': 'a', 'status': 'complete', 'attempt': 1, 'replaced': False},
                              {'scanner_id': 'b', 'status': 'complete', 'attempt': 1, 'replaced': False}]},
    'engine_work': {'root_id': 'root-1',
                    'since_start': {'startup_tasks': {'boot-recovery': 1}, 'search_queries_by_budget': {'interactive': 6}},
                    'search_opening': {'search_queries_by_budget': {'interactive': 1, 'complete': 1},
                                       'search_answer_issues': {'interactive.result_limit': 1}},
                    'searches': [{'api_requests': {'search': 1}, 'search': {'queries': 1},
                                  'search_queries_by_budget': {'interactive': 1}}] * 5,
                    'workload': {'catalog_walks_started': {'root-1': 1}, 'catalog_walks_completed': {'root-1': 1},
                                 'catalog_walks_full': {'root-1': 1}, 'api_requests': {'getProjectSourceIndex': 4},
                                 'broker_acquired': {'cpu': 3}, 'broker_released': {'cpu': 3},
                                 'broker_waited': {'cpu': 1}},
                    'finished': {'counters': {'broker_peak_requesters': {'cpu': 3}, 'broker_released': {'cpu': 3}},
                                 'gauges': {'broker_capacity': {'cpu': 2},
                                            'declared_waits': {'search.watcher_settle': 1}}}},
}


def counted(**work):
    result = copy.deepcopy(SETTLED)
    result['engine_work'].update(work)
    return result


def changed(**updates):
    result = copy.deepcopy(SETTLED)
    for key, value in updates.items():
        result[key] = value
    return result


class JudgeTests(unittest.TestCase):
    def test_one_store_one_mount_one_row_and_one_pass_per_scanner_is_clean(self):
        self.assertEqual(analogs.judge(SETTLED), [])
        self.assertEqual(analogs.covered(SETTLED), dict.fromkeys(analogs.covered(SETTLED), True))

    def test_each_cause_is_named_by_its_analog(self):
        scans = SETTLED['scan_ledger']['scans']
        cases = {
            'index.duplicate-or-missing-store': changed(index_stores=SETTLED['index_stores'] * 2),
            'index.incomplete-or-redundant-coverage': changed(index_stores=[{**SETTLED['index_stores'][0], 'frontier': 3}]),
            'index.count-remounted': changed(index_count_mounts=2),
            'search.extra-rows-returned': changed(search_rows=[1, 1, 4, 1, 1]),
            'search.result-remounted': changed(search_row_mounts=[1, 3, 1, 1, 1]),
            'scan.more-than-one-assessment': changed(scan_ledger={**SETTLED['scan_ledger'], 'assessments':
                                                                  SETTLED['scan_ledger']['assessments'] * 2}),
        }
        for cause, result in cases.items():
            with self.subTest(cause=cause):
                self.assertEqual([failure['analog'] for failure in analogs.judge(result)], [cause])
        for scan in ({**scans[0], 'attempt': 2}, {**scans[0], 'status': 'superseded'}, {**scans[0], 'replaced': True},
                     {**scans[0], 'scanner_id': 'c'}):
            with self.subTest(scan=scan):
                ledger = {**SETTLED['scan_ledger'], 'scans': [scan, scans[1]]}
                self.assertIn('scan.rescan-or-retry', [f['analog'] for f in analogs.judge(changed(scan_ledger=ledger))])
        workload = SETTLED['engine_work']['workload']
        searches = SETTLED['engine_work']['searches']
        counted_cases = {
            'index.repeated-or-missing-walk': counted(workload={**workload, 'catalog_walks_started': {'root-1': 2}}),
            'index.status-polls': counted(workload={**workload, 'api_requests': {'getProjectSourceIndex': 12}}),
            'index.blocking-waits': counted(workload={**workload, 'catalog_write_admissions': {'waited': 2}}),
            'search.repeated-queries-or-polls': counted(searches=[*searches[:4], {
                'api_requests': {'search': 4}, 'search': {'queries': 4}, 'search_queries_by_budget': {'interactive': 1}}]),
            'scan.lease-delayed-or-unreleased': counted(workload={**workload, 'broker_released': {'cpu': 2}}),
            'scan.claims-deferred': counted(workload={**workload, 'scan': {'claims_deferred': 1}}),
            'search.unexpected-queries': counted(search_opening={'search_queries_by_budget': {'interactive': 1, 'complete': 1}}),
            'search.blocking-waits': counted(searches=[*searches[:4], {
                **searches[4], 'blocking_waits': {'search.lock': 1, 'background.lease': 3}}]),
            'search.polls': counted(search_opening={**SETTLED['engine_work']['search_opening'],
                                                    'poll_iterations': {'search.catalogruntime.acquireCatalogFileLock': 2}}),
            'startup.repeated-task': counted(since_start={'startup_tasks': {'boot-recovery': 2}}),
        }
        for cause, result in counted_cases.items():
            with self.subTest(cause=cause):
                self.assertEqual([failure['analog'] for failure in analogs.judge(result)], [cause])
        rescanned = {**SETTLED['scan_ledger'], 'scans': [*scans, scans[0]]}
        self.assertEqual(analogs.judge(changed(scan_ledger=rescanned))[0]['scanner'], 'a')

    def test_an_analog_without_host_facts_is_not_judged_but_reported_unread(self):
        self.assertEqual(analogs.judge({'search_rows': [None] * 5}), [])
        self.assertEqual(analogs.covered({'search_rows': [None] * 5}), {
            'index_store': False, 'index_count_mounts': False, 'search_rows': False,
            'search_row_mounts': False, 'scan_ledger': False, 'engine_work': False, 'search_budgets': False,
            'lease_bounds': False, 'search_waits': False})
        unreported = counted(finished={'counters': {}, 'gauges': {}},
                             workload={**SETTLED['engine_work']['workload'], 'broker_released': {'cpu': 1}})
        self.assertEqual(analogs.judge(unreported), [])
        self.assertFalse(analogs.covered(unreported)['lease_bounds'])
        self.assertFalse(analogs.covered(counted(searches=[]))['engine_work'])

    def test_search_waits_are_judged_per_query_against_the_declared_bound(self):
        searches = SETTLED['engine_work']['searches']
        settled = {**searches[0], 'blocking_waits': {'search.watcher_settle': 1, 'background.lease': 4},
                   'poll_iterations': {'background.db.waitForMaintenanceTurn': 1}}
        self.assertEqual(analogs.judge(counted(searches=[settled] * 5)), [])
        twice = {**searches[0], 'blocking_waits': {'search.watcher_settle': 2}}
        self.assertEqual([f['analog'] for f in analogs.judge(counted(searches=[twice, *searches[1:]]))],
                         ['search.blocking-waits'])
        unread = counted(finished={**SETTLED['engine_work']['finished'], 'gauges': {'broker_capacity': {'cpu': 2}}},
                         searches=[twice] * 5)
        self.assertEqual(analogs.judge(unread), [])
        self.assertFalse(analogs.covered(unread)['search_waits'])

def tree_store(path, *, directories=40, complete=1, files=2000, frontier=0):
    connection = sqlite3.connect(path)
    connection.executescript(
        'CREATE TABLE meta(id INTEGER PRIMARY KEY, revision INTEGER, validated INTEGER, complete INTEGER);'
        'CREATE TABLE nodes(path TEXT, name TEXT, indexed INTEGER, regular INTEGER);'
        'CREATE TABLE totals(id INTEGER PRIMARY KEY, files INTEGER);'
        'CREATE TABLE faults(path TEXT); CREATE TABLE frontier(id INTEGER PRIMARY KEY, path TEXT);')
    connection.execute('INSERT INTO meta VALUES(1, 7, 0, ?)', (complete,))
    connection.execute('INSERT INTO totals VALUES(1, ?)', (files,))
    connection.executemany('INSERT INTO nodes VALUES(?, ?, 1, 1)',
                           [(f'module_{d}/file_0.py', 'file_0.py') for d in range(directories)])
    connection.executemany('INSERT INTO frontier(path) VALUES(?)', [(f'f{n}',) for n in range(frontier)])
    connection.commit()
    connection.close()


class IndexStoreTests(unittest.TestCase):
    def test_only_stores_holding_the_fixture_are_reported(self):
        with tempfile.TemporaryDirectory() as directory:
            config = Path(directory)
            trees = config / 'cache/sourcecatalog/tree-v1'
            trees.mkdir(parents=True)
            tree_store(trees / 'a.db', frontier=2)
            tree_store(trees / 'b.db', directories=1, files=3)
            (trees / 'c.db').write_bytes(b'not a database')
            (trees / 'd.structural').write_bytes(b'')
            self.assertEqual(analogs.index_stores(config), [{'complete': True, 'files': 2000, 'faults': 0, 'frontier': 2}])
            self.assertEqual(analogs.index_stores(config / 'absent'), [])


class ScanLedgerTests(unittest.TestCase):
    def test_assessments_and_runs_of_the_root_are_read_from_the_store(self):
        connection = sqlite3.connect(':memory:')
        connection.executescript(
            'PRAGMA user_version = 5;'
            'CREATE TABLE security_assessments(canonical_path TEXT, target_kind TEXT, is_complete INTEGER,'
            ' required_scanners_json TEXT);'
            'CREATE TABLE code_scans(canonical_path TEXT, scanner_id TEXT, status TEXT, attempt INTEGER,'
            ' replacement_scan_id TEXT);'
            "INSERT INTO security_assessments VALUES('/f', 'full', 1, '[\"b\",\"a\"]'), ('/g', 'full', 1, '[]');"
            "INSERT INTO code_scans VALUES('/f', 'a', 'complete', 1, ''), ('/f', NULL, 'superseded', 2, 'x'),"
            " ('/g', 'a', 'complete', 1, '');")

        @contextmanager
        def database(app):
            yield connection

        with patch.object(profile_observer, '_database', database):
            ledger = profile_observer.scan_ledger(MagicMock(), Path('/f'))
        self.assertEqual(ledger, {
            'assessments': [{'target_kind': 'full', 'complete': True, 'required_scanners': ['a', 'b']}],
            'scans': [{'scanner_id': 'a', 'status': 'complete', 'attempt': 1, 'replaced': False},
                      {'scanner_id': '', 'status': 'superseded', 'attempt': 2, 'replaced': True}]})
        connection.execute('ALTER TABLE code_scans DROP COLUMN attempt')
        with patch.object(profile_observer, '_database', database), self.assertRaises(ValueError):
            profile_observer.scan_ledger(MagicMock(), Path('/f'))


class Node:
    def __init__(self, name='', text='', role='panel', path=None, children=()):
        self.name, self.text, self.role, self.path, self.children = name, text, role, path, list(children)

    def getRoleName(self):
        return self.role

    def getState(self):
        return MagicMock(contains=MagicMock(return_value=True))

    @property
    def childCount(self):
        return len(self.children)

    def __getitem__(self, index):
        return self.children[index]

    def queryText(self):
        raise NotImplementedError


class SurfaceIdentityTests(unittest.TestCase):
    def surface(self, *rows):
        window = Node('Painted Wolf Code', children=[Node('Search results', role='list', children=list(rows))])
        ui = MagicMock()
        ui.windows.return_value = [({'pid': 1}, window)]
        return gui.AtspiSurface(ui)

    def test_rows_and_object_paths_come_from_the_results_container(self):
        surface = self.surface(Node('File file_23.py 2d ago', role='list item', path='/a/1'),
                               Node('File file_230.py 2d ago', role='list item', path='/a/2'))
        self.assertEqual(surface.rows_within('Search results'), 2)
        self.assertEqual(surface.identities('Search results', lambda label: 'file_23.py' in label.split()), {'/a/1'})
        self.assertIsNone(surface.rows_within('Project root details'))
        self.assertEqual(surface.identities('Project root details', bool), set())

    def test_an_object_without_a_path_leaves_its_identity_unknown(self):
        surface = self.surface(Node('File file_23.py 2d ago', role='list item'))
        self.assertIsNone(surface.identities('Search results', bool))


if __name__ == '__main__':
    unittest.main()
