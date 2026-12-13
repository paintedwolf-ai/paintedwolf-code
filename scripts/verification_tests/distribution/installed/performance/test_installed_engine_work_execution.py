"""Engine work snapshots are read from the private profile file and judged as counted work per window."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from linux_release.installed_cases import engine_work
from linux_release.installed_cases.records import CaseUnavailable


def snapshot(sequence, **counters):
    return {'sequence': sequence, 'goroutines': 20, 'counters': {'runtime': {'gc_cycles': 1}, **counters}}


class SnapshotFileTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.home = Path(directory.name)
        patcher = patch.object(engine_work.Path, 'home', return_value=self.home)
        patcher.start()
        self.addCleanup(patcher.stop)

    def write(self, body, mode=0o600):
        path = engine_work.profile_dir() / 'engine-work.json'
        path.write_text(json.dumps(body))
        os.chmod(path, mode)

    def test_the_setting_opts_in_and_the_private_snapshot_is_read(self):
        settings = engine_work.enable_snapshot()
        self.assertEqual(settings.read_text(), engine_work.SNAPSHOT_SETTINGS)
        self.write({'format': 1, 'sequence': 3, 'counters': {'runtime': {'gc_cycles': 2}, 'api_requests': {'search': 1}},
                    'gauges': {'runtime': {'goroutines': 40}}})
        self.assertEqual(engine_work.read(), {'sequence': 3, 'goroutines': 40, 'counters': {
            'runtime': {'gc_cycles': 2}, 'api_requests': {'search': 1}}, 'gauges': {'runtime': {'goroutines': 40}}})
        engine_work.disable_snapshot(settings)
        self.assertEqual(list(engine_work.profile_dir().iterdir()), [])

    def test_existing_device_settings_are_preserved_and_bad_snapshots_are_refused(self):
        engine_work.profile_dir().mkdir(parents=True)
        (engine_work.profile_dir() / 'settings.yaml').write_text('theme: dark\n')
        with self.assertRaises(CaseUnavailable):
            engine_work.enable_snapshot()
        with self.assertRaises(CaseUnavailable):
            engine_work.read()
        good = {'format': 1, 'sequence': 1, 'counters': {'runtime': {}}, 'gauges': {'runtime': {'goroutines': 1}}}
        self.write(good, mode=0o644)
        with self.assertRaises(ValueError):
            engine_work.read()
        for body in ({**good, 'format': 2}, {**good, 'counters': {'runtime': {'gc_cycles': -1}}},
                     {**good, 'gauges': {'runtime': {'goroutines': 1}, 'broker_capacity': {'cpu': -1}}}):
            self.write(body)
            with self.assertRaises(CaseUnavailable):
                engine_work.read()

    def test_a_restarted_engine_is_read_only_once_it_writes_its_own_snapshot(self):
        engine_work.profile_dir().mkdir(parents=True)
        good = {'format': 1, 'sequence': 4, 'counters': {'runtime': {}}, 'gauges': {'runtime': {'goroutines': 1}}}
        self.write(good)
        engine_work.forget_snapshot()
        self.assertFalse((engine_work.profile_dir() / 'engine-work.json').exists())
        sleeps = []

        def sleep(seconds):
            sleeps.append(seconds)
            if len(sleeps) == 2:
                self.write(good)
        self.assertEqual(engine_work.started_read(sleep)['sequence'], 4)
        self.assertEqual(len(sleeps), 2)
        engine_work.forget_snapshot()
        with self.assertRaises(CaseUnavailable):
            engine_work.started_read(lambda _: None)


class QuiescenceTests(unittest.TestCase):
    def test_a_window_edge_waits_for_every_started_request_to_be_answered(self):
        in_flight = snapshot(1, api_requests={'search': 2, 'getProject': 1},
                             api_requests_completed={'search': 1, 'getProject': 1})
        answered = snapshot(2, api_requests={'search': 2, 'getProject': 1},
                            api_requests_completed={'search': 2, 'getProject': 1})
        reads, sleeps = iter([in_flight, in_flight, answered]), []
        self.assertEqual(engine_work.quiescent(lambda: next(reads), sleeps.append), answered)
        self.assertEqual(len(sleeps), 2)
        self.assertTrue(engine_work.requests_answered({'runtime': {}}))

    def test_a_request_that_never_returns_stops_the_window(self):
        in_flight = snapshot(1, api_requests={'search': 1})
        with self.assertRaises(ValueError):
            engine_work.quiescent(lambda: in_flight, lambda _: None)


class BetweenTests(unittest.TestCase):
    def test_work_is_the_difference_including_families_that_appeared(self):
        work = engine_work.between(snapshot(4, api_requests={'getProjectSourceIndex': 1}),
                                   snapshot(9, api_requests={'getProjectSourceIndex': 3, 'search': 1},
                                            catalog_walks_started={'root-1': 1}))
        self.assertEqual(work['api_requests'], {'getProjectSourceIndex': 2, 'search': 1})
        self.assertEqual(work['catalog_walks_started'], {'root-1': 1})

    def test_out_of_order_snapshots_and_falling_counts_are_refused(self):
        with self.assertRaises(ValueError):
            engine_work.between(snapshot(9), snapshot(4))
        with self.assertRaises(ValueError):
            engine_work.between(snapshot(4, search={'queries': 2}), snapshot(9, search={'queries': 1}))


# Waiting at capacity is evidence; only a grant delayed with a free slot or an unreleased lease fails.
AT_CAPACITY = {'broker_acquired': {'cpu': 3, 'io': 4}, 'broker_released': {'cpu': 3, 'io': 4},
               'broker_waited': {'cpu': 1}}
FINISHED = {'counters': {'broker_peak_requesters': {'cpu': 3, 'io': 1}},
            'gauges': {'broker_capacity': {'cpu': 3, 'cpu.background': 2, 'io': 1}}}
ONE_WALK = {'catalog_walks_started': {'root-1': 1}, 'catalog_walks_completed': {'root-1': 1},
            'catalog_walks_full': {'root-1': 1}}


class JudgeTests(unittest.TestCase):
    def test_a_refinement_is_expected_exactly_when_the_interactive_answer_was_cut_short(self):
        plain = {'search_queries_by_budget': {'interactive': 1}}
        refined = {'search_queries_by_budget': {'interactive': 1, 'complete': 1},
                   'search_answer_issues': {'interactive.result_limit': 1, 'complete.catalog_bounded': 1}}
        self.assertEqual(engine_work.judge_search_budgets(plain, 'opening'), [])
        self.assertEqual(engine_work.judge_search_budgets(refined, 'opening'), [])
        # An answer with an issue may go unrefined: which issues Den refines on is not the test's to say.
        self.assertEqual(engine_work.judge_search_budgets({**refined, 'search_queries_by_budget': {'interactive': 1}},
                                                          'opening'), [])
        cases = [{'search_queries_by_budget': {'interactive': 1, 'complete': 1}},
                 {**refined, 'search_answer_issues': {'complete.result_limit': 1}},
                 {'search_queries_by_budget': {'interactive': 2}},
                 {**refined, 'search_queries_by_budget': {'interactive': 1, 'complete': 2}}]
        for work in cases:
            with self.subTest(work=work):
                self.assertEqual([f['analog'] for f in engine_work.judge_search_budgets(work, 'opening')],
                                 ['search.unexpected-queries'])
        self.assertTrue(engine_work.search_budgets_read({'search_queries_by_budget': {}}))
        self.assertFalse(engine_work.search_budgets_read({'search': {'queries': 1}}))

    def test_a_root_competes_for_its_lane_then_the_background_share_then_the_total(self):
        capacity = {'metadata': 4, 'metadata.per_lane': 1, 'cpu': 3, 'cpu.background': 2, 'io': 1}
        self.assertEqual([engine_work.lane_capacity(capacity, name) for name in ('metadata', 'cpu', 'io', 'gpu')],
                         [1, 2, 1, 0])

    def test_the_lease_bar_is_read_only_when_capacity_and_releases_are_reported(self):
        self.assertTrue(engine_work.lease_bounds_read({**FINISHED, 'counters': {'broker_released': {}}}))
        self.assertFalse(engine_work.lease_bounds_read(FINISHED))
        self.assertFalse(engine_work.lease_bounds_read({'counters': {'broker_released': {}}, 'gauges': {}}))

    def test_one_walk_reads_on_coverage_changes_and_no_waits_is_clean(self):
        self.assertEqual(engine_work.judge_index({**ONE_WALK, 'api_requests': {'getProjectSourceIndex': 4},
                                                  'catalog_write_admissions': {'acquired': 3, 'waited': 0}}, 'root-1'), [])
        self.assertEqual(engine_work.judge_search({'api_requests': {'search': 1}, 'search': {'queries': 1}}, 0), [])
        self.assertEqual(engine_work.judge_scan({**AT_CAPACITY, 'broker_waited': {'cpu': 5}}), [])
        self.assertEqual(engine_work.lease_evidence({**AT_CAPACITY, 'broker_waited': {'cpu': 5}}, FINISHED), {
            'cpu': {'waited': 5, 'peak_requesters': 3, 'capacity': 2},
            'io': {'waited': 0, 'peak_requesters': 1, 'capacity': 1}})
        self.assertEqual(engine_work.judge_claims({'scan': {'claims_deferred': 0}}), [])
        self.assertEqual(engine_work.judge_startup({'startup_tasks': {'boot-recovery': 1}}), [])
        self.assertEqual(engine_work.judge_session({'model_discovery_fetches': {'provider-1': 1}}, 0), [])

    def test_each_cause_is_named_by_its_analog(self):
        cases = [
            (engine_work.judge_index({**ONE_WALK, 'catalog_walks_started': {'root-1': 2}}, 'root-1'),
             'index.repeated-or-missing-walk'),
            (engine_work.judge_index({**ONE_WALK, 'api_requests': {'getProjectSourceIndex': 9}}, 'root-1'),
             'index.status-polls'),
            (engine_work.judge_index({**ONE_WALK, 'catalog_write_admissions': {'waited': 1}}, 'root-1'),
             'index.blocking-waits'),
            (engine_work.judge_search({'api_requests': {'search': 3}, 'search': {'queries': 3}}, 2),
             'search.repeated-queries-or-polls'),
            (engine_work.judge_scan({**AT_CAPACITY, 'broker_delayed_with_free_slot': {'cpu': 1}}),
             'scan.lease-delayed-or-unreleased'),
            (engine_work.judge_scan({**AT_CAPACITY, 'broker_released': {'cpu': 2, 'io': 4}}),
             'scan.lease-delayed-or-unreleased'),
            (engine_work.judge_claims({'scan': {'claims_deferred': 1}}), 'scan.claims-deferred'),
            (engine_work.judge_startup({'startup_tasks': {'boot-recovery': 2}}), 'startup.repeated-task'),
            (engine_work.judge_session({'model_discovery_fetches': {'provider-1': 2}}, 1),
             'session.prepare.redundant-discovery'),
        ]
        for failures, analog in cases:
            with self.subTest(analog=analog):
                self.assertEqual([failure['analog'] for failure in failures], [analog])
        self.assertEqual([f['analog'] for f in engine_work.judge_index({}, 'root-1')], ['index.repeated-or-missing-walk'])


if __name__ == '__main__':
    unittest.main()


class WaitTests(unittest.TestCase):
    DECLARED = {'search.watcher_settle': 1}

    def test_operations_may_make_only_their_declared_waits_per_run(self):
        work = {'api_requests': {'search': 2},
                'blocking_waits': {'search.watcher_settle': 2, 'background.lease': 9, 'getProject.lock': 0}}
        self.assertEqual(engine_work.undeclared_waits(work, self.DECLARED), {})
        work['blocking_waits']['search.watcher_settle'] = 3
        work['blocking_waits']['startup.lock'] = 1
        self.assertEqual(engine_work.undeclared_waits(work, self.DECLARED),
                         {'search.watcher_settle': 3, 'startup.lock': 1})
        self.assertEqual(engine_work.undeclared_waits(work, self.DECLARED, {'startup'}), {'startup.lock': 1})

    def test_polls_are_named_by_operation_and_loop(self):
        work = {'poll_iterations': {'prompt_run.bgprocess.Terminal.ReadPTY': 2, 'background.db.waitForMaintenanceTurn': 1,
                                    'search.x': 0}}
        self.assertEqual(engine_work.polls(work), {'prompt_run.bgprocess.Terminal.ReadPTY': 2,
                                                   'background.db.waitForMaintenanceTurn': 1})
        self.assertEqual(engine_work.polls(work, {'search'}), {})
        self.assertEqual([f['analog'] for f in engine_work.judge_waits(work, self.DECLARED, 'prompt.settle')],
                         ['prompt.settle.polls'])
        self.assertEqual(engine_work.wait_evidence(work)['polls'],
                         {'prompt_run': {'bgprocess.Terminal.ReadPTY': 2}, 'background': {'db.waitForMaintenanceTurn': 1}})

    def test_declared_waits_are_read_only_when_the_engine_declares_them(self):
        self.assertTrue(engine_work.waits_read({'gauges': {'declared_waits': {}}}))
        self.assertFalse(engine_work.waits_read({'gauges': {}}))
