"""Engine work analogs judge counted work between snapshots and name the cause each detects."""
import unittest

from linux_release.installed_cases import engine_work

BEFORE = {'sequence': 4, 'goroutines': 30, 'requests_by_operation': {'getProjectSourceIndex': 1},
          'catalog_walks': {}, 'catalog_write_admissions': {'acquired': 2, 'waited': 0},
          'search_queries': 0, 'broker_acquisitions': {'cpu': {'acquired': 3, 'waited': 0}},
          'scan_claims_deferred': 0, 'startup_tasks': {'boot-recovery': 1}, 'model_discovery': {'fetches': 1}}


def after(**changes):
    snapshot = {**BEFORE, 'sequence': 9, 'goroutines': 12}
    snapshot.update(changes)
    return snapshot


class BetweenTests(unittest.TestCase):
    def test_work_is_the_difference_including_keys_that_appeared(self):
        work = engine_work.between(BEFORE, after(
            requests_by_operation={'getProjectSourceIndex': 3, 'search': 1},
            catalog_walks={'root-1': {'started': 1, 'completed': 1, 'full': 1}}))
        self.assertEqual(work['requests_by_operation'], {'getProjectSourceIndex': 2, 'search': 1})
        self.assertEqual(work['catalog_walks'], {'root-1': {'started': 1, 'completed': 1, 'full': 1}})
        self.assertNotIn('goroutines', work)

    def test_out_of_order_snapshots_and_falling_counts_are_refused(self):
        with self.assertRaises(ValueError):
            engine_work.between(after(), BEFORE)
        with self.assertRaises(ValueError):
            engine_work.between(BEFORE, after(search_queries=0, scan_claims_deferred=-1))
        with self.assertRaises(ValueError):
            engine_work.between(BEFORE, after(search_queries=True))


class JudgeTests(unittest.TestCase):
    ONE_WALK = {'root-1': {'started': 1, 'completed': 1, 'full': 1}}

    def test_one_walk_reads_on_coverage_changes_and_no_waits_is_clean(self):
        work = {'catalog_walks': self.ONE_WALK, 'requests_by_operation': {'getProjectSourceIndex': 4},
                'catalog_write_admissions': {'waited': 0}}
        self.assertEqual(engine_work.judge_index(work, 'root-1'), [])
        self.assertEqual(engine_work.judge_search({'requests_by_operation': {'search': 1}, 'search_queries': 1}, 0), [])
        self.assertEqual(engine_work.judge_scan({'broker_acquisitions': {'cpu': {'waited': 0}}}), [])
        self.assertEqual(engine_work.judge_startup({'startup_tasks': {'boot-recovery': 1}}), [])
        self.assertEqual(engine_work.judge_session({'model_discovery': {'fetches': 1}}, 0), [])

    def test_each_cause_is_named_by_its_analog(self):
        cases = [
            (engine_work.judge_index({'catalog_walks': {'root-1': {'started': 2, 'completed': 2, 'full': 2}}}, 'root-1'),
             'index.repeated-or-missing-walk'),
            (engine_work.judge_index({'catalog_walks': self.ONE_WALK,
                                      'requests_by_operation': {'getProjectSourceIndex': 9}}, 'root-1'),
             'index.status-polls'),
            (engine_work.judge_index({'catalog_walks': self.ONE_WALK, 'catalog_write_admissions': {'waited': 1}},
                                     'root-1'), 'index.blocking-waits'),
            (engine_work.judge_search({'requests_by_operation': {'search': 3}, 'search_queries': 3}, 2),
             'search.repeated-queries-or-polls'),
            (engine_work.judge_scan({'broker_acquisitions': {'cpu': {'waited': 2}}}), 'scan.queue-or-lease-waits'),
            (engine_work.judge_scan({'scan_claims_deferred': 1}), 'scan.queue-or-lease-waits'),
            (engine_work.judge_startup({'startup_tasks': {'boot-recovery': 2}}), 'startup.repeated-task'),
            (engine_work.judge_session({'model_discovery': {'fetches': 2}}, 1), 'session.prepare.redundant-discovery'),
        ]
        for failures, analog in cases:
            with self.subTest(analog=analog):
                self.assertEqual([failure['analog'] for failure in failures], [analog])
        self.assertEqual([f['analog'] for f in engine_work.judge_index({}, 'root-1')], ['index.repeated-or-missing-walk'])


if __name__ == '__main__':
    unittest.main()
