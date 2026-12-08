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
            'runtime': {'gc_cycles': 2}, 'api_requests': {'search': 1}}})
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
        for body in ({**good, 'format': 2}, {**good, 'counters': {'runtime': {'gc_cycles': -1}}}):
            self.write(body)
            with self.assertRaises(CaseUnavailable):
                engine_work.read()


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


ONE_WALK = {'catalog_walks_started': {'root-1': 1}, 'catalog_walks_completed': {'root-1': 1},
            'catalog_walks_full': {'root-1': 1}}


class JudgeTests(unittest.TestCase):
    def test_one_walk_reads_on_coverage_changes_and_no_waits_is_clean(self):
        self.assertEqual(engine_work.judge_index({**ONE_WALK, 'api_requests': {'getProjectSourceIndex': 4},
                                                  'catalog_write_admissions': {'acquired': 3, 'waited': 0}}, 'root-1'), [])
        self.assertEqual(engine_work.judge_search({'api_requests': {'search': 1}, 'search': {'queries': 1}}, 0), [])
        self.assertEqual(engine_work.judge_scan({'broker_waited': {'cpu': 0}, 'scan': {'claims_deferred': 0}}), [])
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
            (engine_work.judge_scan({'broker_waited': {'cpu': 2}}), 'scan.queue-or-lease-waits'),
            (engine_work.judge_scan({'scan': {'claims_deferred': 1}}), 'scan.queue-or-lease-waits'),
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
