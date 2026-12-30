"""Installed performance samples come from real app lifecycles with bounded evidence."""
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import performance

LIMITS = {'peak_rss_bytes': 512 << 20, 'rss_growth_bytes': 16 << 20}
IDENTITY = {'pid': 42, 'parent_pid': 7, 'start_time_ticks': 9}


class Clock:
    def __init__(self, step):
        self.now, self.step = 0.0, step

    def __call__(self):
        self.now += self.step
        return self.now


def installed_app(complete=True, limit=False, streams=None):
    app = MagicMock()
    app.observations = {'engine_identity': IDENTITY, 'capture_complete': complete, 'session': {'id': '3'}}
    if limit:
        app.observations['output_limit'] = True
    app.streams.return_value = {'app-stdout': b'out', 'app-stderr': b'err'} if streams is None else streams
    app.__enter__.return_value = app
    return app


DECLARED = {'search.watcher_settle': 1}


def started(**counters):
    """One engine's work since it started, read at its interactive window."""
    return {'sequence': 5, 'goroutines': 9, 'gauges': {'declared_waits': DECLARED},
            'counters': {'runtime': {}, 'startup_tasks': {'boot-recovery': 1}, **counters}}


class StartSampleTests(unittest.TestCase):
    def measure(self, app, step=0.5, serving=lambda pid: IDENTITY, reads=None):
        reads = [started()] * 20 if reads is None else reads
        with patch.object(performance, 'InstalledApp', return_value=app) as launches, \
                patch.object(performance, 'process_identity', side_effect=serving), \
                patch.object(performance.work_snapshot, 'enable_snapshot', return_value='settings') as enable, \
                patch.object(performance.work_snapshot, 'disable_snapshot') as disable, \
                patch.object(performance.work_snapshot, 'forget_snapshot') as forget, \
                patch.object(performance.work_snapshot, 'started_read', side_effect=reads), \
                patch('linux_release.installed_cases.desktop_ui.interactive_window', return_value={'window': 'main'}) as window, \
                patch.object(performance.time, 'monotonic', Clock(step)):
            facts, streams = performance.start_samples({'artifact': {}})
        disable.assert_called_once_with('settings')
        self.assertEqual(enable.call_count, 1)
        self.assertEqual(forget.call_count, app.stop.call_count)
        return facts, streams, launches, window

    def test_twenty_clean_restarts_pass_however_long_they_took(self):
        app = installed_app()
        facts, streams, launches, window = self.measure(app)
        self.assertEqual(launches.call_count, 20)
        self.assertEqual(launches.call_args.kwargs, {'timeout': 60})
        self.assertEqual(window.call_count, 20)
        self.assertEqual(app.stop.call_count, 20)
        self.assertEqual(facts['measurements_ms']['restart.ready']['samples'], 20)
        self.assertEqual(facts['samples_ms'], [500.0] * 20)
        self.assertEqual(facts['failures'], [])
        self.assertEqual(facts['windows'], [{'window': 'main'}] * 20)
        self.assertEqual(facts['engine_identities'], [IDENTITY] * 20)
        self.assertEqual(facts['cache_state'], 'uncontrolled')
        self.assertEqual(facts['remaining_requirements'], ['boot-bound-cold-launch'])
        self.assertEqual(streams, {'app-stdout': b'out' * 20, 'app-stderr': b'err' * 20})

    def test_an_engine_replaced_or_gone_before_the_window_is_interactive_is_a_respawn(self):
        replaced = {**IDENTITY, 'start_time_ticks': 10}
        for serving in (lambda pid: replaced, FileNotFoundError):
            with self.subTest(serving=serving):
                facts, _, _, _ = self.measure(installed_app(), serving=serving)
                self.assertEqual(facts['failures'][:2], [{'analog': 'restart.engine-respawned', 'sample_index': 0},
                                                         {'analog': 'restart.engine-respawned', 'sample_index': 1}])
                self.assertEqual(len(facts['failures']), 20)

    def test_slow_restarts_are_evidence_not_failures(self):
        facts, _, _, _ = self.measure(installed_app(), step=60.0)
        self.assertEqual(facts['measurements_ms']['restart.ready']['p95'], 60000.0)
        self.assertEqual(facts['failures'], [])

    def test_each_restart_is_judged_on_counted_startup_work(self):
        clean = started()
        cases = {
            'startup.repeated-task': started(startup_tasks={'boot-recovery': 2}),
            'restart.polls': started(poll_iterations={'background.db.waitForMaintenanceTurn': 3}),
            'restart.blocking-waits': started(blocking_waits={'startup.lock': 1, 'background.lease': 4}),
        }
        for analog, read in cases.items():
            with self.subTest(analog=analog):
                facts, _, _, _ = self.measure(installed_app(), reads=[clean, read, *[clean] * 18])
                self.assertEqual([(f['analog'], f['sample_index']) for f in facts['failures']], [(analog, 1)])
        settled = started(api_requests={'search': 1}, blocking_waits={'search.watcher_settle': 1})
        facts, _, _, _ = self.measure(installed_app(), reads=[settled] * 20)
        self.assertEqual(facts['failures'], [])
        grew = started(api_requests={'search': 2}, blocking_waits={'search.watcher_settle': 2})
        facts, _, _, _ = self.measure(installed_app(), reads=[settled, grew, *[settled] * 18])
        self.assertEqual([f['analog'] for f in facts['failures']], ['restart.declared-waits-grew'])

    def test_a_restart_whose_counts_were_unread_leaves_the_case_unverified(self):
        unread = {**started(), 'gauges': {}}
        for read in (unread, performance.CaseUnavailable('no snapshot')):
            with self.subTest(read=read):
                facts, _, _, _ = self.measure(installed_app(), reads=[read, *[started()] * 19])
                self.assertEqual(facts['failures'], [])
                self.assertEqual(facts['remaining_requirements'], ['boot-bound-cold-launch', 'restart-analogs-unread'])

    def test_a_launch_without_bounded_capture_or_within_evidence_bounds_is_refused(self):
        for app in [installed_app(complete=False), installed_app(limit=True),
                    installed_app(streams={'app-stdout': b'x' * ((8 << 20) + 1), 'app-stderr': b''})]:
            with self.subTest(observations=app.observations), self.assertRaises(ValueError):
                self.measure(app)
            self.assertEqual(app.stop.call_count, 1)


IDLE_LIMITS = {'engine_cpu_percent': 20.0, 'engine_wakeups_per_second': 50.0}
TURN_WORK = [{'store_statements': 10, 'process_launches': 0}] * 3
SOAK_WORK = {'engine_wakeups_per_turn': [500, 500, 500], 'engine_cpu_ticks_per_turn': [400, 400, 400],
             'engine_work_per_turn': TURN_WORK}


def engine_work_reads():
    """Snapshot reads in order: each read sees ten more store statements and no other work."""
    reads = iter(range(1, 1 << 20))

    def read(_app):
        return engine_work_read(next(reads))
    return read


def engine_work_read(index):
    """One snapshot read: the reference loop wakes once per read and runs its ten declared store statements."""
    reference = performance.PERIODIC_REFERENCE
    return {'sequence': 10 * index, 'goroutines': 20, 'counters': {'store_statements_by_loop': {reference: 10 * index}},
            'periodic_wakes': {reference: index}, 'periodic_period_ms': {reference: 1000},
            'periodic_peak_instances': {reference: 1}, 'periodic_statements_per_wake': {reference: 10},
            **dict.fromkeys(performance.ENGINE_WORK_COUNTS, 0), 'store_statements': 10 * index}


def window_wakeups(*bounds, samples=31):
    """Engine wakeup reads for each window: its start, one per sample rising evenly, and its end."""
    calls = []
    for start, end in zip(bounds[::2], bounds[1::2]):
        calls += [start, *(start + (end - start) * index // (samples - 1) for index in range(samples)), end]
    return calls


class ResourceSampleTests(unittest.TestCase):
    @staticmethod
    def rows(rss=lambda index: 100 << 20, count=31, elapsed=1.0, offset=0):
        return [{'at_monotonic': (offset + index) * elapsed, 'rss_bytes': rss(offset + index), 'cpu_ticks': 10 * (offset + index),
                 'context_switches': 3 * (offset + index), 'identity': IDENTITY} for index in range(count)]

    def probe(self, rows, app=None, recovery=None, wakeups=(0, 300, 1000, 1300), soak=None, work=None,
              pids=(IDENTITY['pid'],), pid_metrics=None, ended_or_zombie=lambda _pid: False):
        app = installed_app() if app is None else app
        recovery = self.rows(offset=100) if recovery is None else recovery
        soak = {'samples': [dict(rows[-1], desktop_tree_rss_bytes=rows[-1]['rss_bytes'])], 'turns': 3,
                **SOAK_WORK} if soak is None else soak
        if pid_metrics is None:
            pid_metrics = {
                IDENTITY['pid']: {'pid': IDENTITY['pid'], 'rss_bytes': 100 << 20, 'cpu_ticks': 0, 'context_switches': 0},
            }
        with patch.object(performance, 'limits', return_value=LIMITS), \
                patch.object(performance, 'idle_limits', return_value=IDLE_LIMITS), \
                patch.object(performance, 'InstalledApp', return_value=app), \
                patch.object(performance, 'resources', side_effect=rows + recovery) as observe, \
                patch.object(performance, '_descendant_pids', side_effect=lambda _root: list(pids)), \
                patch.object(performance, '_read_pid_metrics', side_effect=lambda pid: pid_metrics.get(pid)), \
                patch.object(performance, '_pid_is_ended_or_zombie', side_effect=ended_or_zombie), \
                patch.object(performance, 'thread_wakeups', side_effect=window_wakeups(*wakeups)), \
                patch.object(performance, 'engine_work', side_effect=work or engine_work_reads()), \
                patch.object(performance.work_snapshot, 'enable_snapshot', return_value=None), \
                patch.object(performance, 'tree_wakeups', side_effect=[value * 2 for value in wakeups]), \
                patch.object(performance, '_mixed_soak', return_value=soak) as mixed, \
                patch.object(performance, 'probe_gpu_and_session', return_value={'graphical_session_active': True, 'hardware_gpu_required': False, 'hardware_gpu_confirmed': False}), \
                patch.object(performance.time, 'sleep') as sleep, \
                patch.object(performance.os, 'sysconf', return_value=100):
            facts, streams = performance.resource_samples({'artifact': {}})
        return facts, streams, observe, sleep, app, mixed

    def test_idle_soak_and_recovery_windows_describe_the_engine(self):
        facts, streams, observe, sleep, app, mixed = self.probe(self.rows())
        self.assertEqual(observe.call_count, 62)
        self.assertEqual({call.args[0]['pid'] for call in observe.call_args_list}, {42})
        self.assertEqual(sleep.call_count, 60)
        mixed.assert_called_once()
        self.assertEqual((facts['peak_rss_bytes'], facts['rss_growth_bytes'], facts['elapsed_seconds']), (100 << 20, 0, 30.0))
        self.assertEqual(facts['sustained_rss_growth_bytes'], 0)
        self.assertEqual(facts['idle_cpu_percent'], 10.0)
        self.assertEqual(facts['idle']['engine_wakeups_per_second'], 10.0)
        self.assertEqual(facts['idle']['desktop_tree_wakeups_per_second'], 20.0)
        self.assertEqual(facts['main_thread_context_switches_per_second'], 3.0)
        self.assertEqual(facts['failures'], [])
        self.assertEqual(facts['remaining_requirements'], [])
        self.assertEqual(facts['soak']['turns'], 3)
        self.assertEqual(facts['scope'], 'captured-installed-engine')
        self.assertEqual(len(facts['samples']), 31)
        app.stop.assert_called_once_with()
        self.assertEqual(streams, {'app-stdout': b'out', 'app-stderr': b'err'})

    def test_an_unread_live_process_leaves_desktop_tree_metrics_unverified(self):
        tree_metrics = {
            IDENTITY['pid']: {'pid': IDENTITY['pid'], 'rss_bytes': 100 << 20, 'cpu_ticks': 0, 'context_switches': 0},
        }
        facts = self.probe(
            self.rows(),
            pids=(IDENTITY['pid'], 43),
            pid_metrics=tree_metrics,
            ended_or_zombie=lambda _pid: False,
        )[0]
        self.assertEqual(facts['failures'], [])
        self.assertEqual(facts['remaining_requirements'], ['desktop-tree-process-metrics-unread'])
        self.assertEqual(facts['samples'][0]['desktop_tree_unreadable_process_count'], 1)

        ended = self.probe(
            self.rows(),
            pids=(IDENTITY['pid'], 43),
            pid_metrics=tree_metrics,
            ended_or_zombie=lambda pid: pid == 43,
        )[0]
        self.assertEqual(ended['failures'], [])
        self.assertEqual(ended['remaining_requirements'], [])
        self.assertEqual(ended['samples'][0]['desktop_tree_unreadable_process_count'], 0)

    def test_growth_and_peak_beyond_the_absolute_limits_are_failures(self):
        facts = self.probe(self.rows(rss=lambda index: (100 + index) << 20), recovery=self.rows(rss=lambda index: 100 << 20, offset=100))[0]
        self.assertEqual(facts['failures'], [{'metric': 'rss_growth_bytes', 'measured': 21 << 20, 'absolute_limit': 16 << 20}])
        facts = self.probe(self.rows(rss=lambda index: 600 << 20), recovery=self.rows(rss=lambda index: 600 << 20, offset=100))[0]
        self.assertEqual(facts['failures'], [{'metric': 'peak_rss_bytes', 'measured': 600 << 20, 'absolute_limit': 512 << 20}])

    def test_sustained_growth_after_the_soak_is_a_failure(self):
        facts = self.probe(self.rows(), recovery=self.rows(rss=lambda index: 140 << 20, offset=100))[0]
        self.assertEqual(facts['failures'], [{'metric': 'rss_growth_bytes', 'measured': 40 << 20, 'absolute_limit': 16 << 20}])

    def test_idle_rates_are_evidence_and_idle_counted_work_is_the_failure(self):
        busy = [dict(row, cpu_ticks=30 * index) for index, row in enumerate(self.rows())]
        facts = self.probe(busy, wakeups=(0, 3000, 3000, 3300))[0]
        self.assertEqual(facts['failures'], [])
        self.assertEqual((facts['idle']['engine_wakeups_per_second'], facts['idle_cpu_percent']), (100.0, 30.0))

        def working(reads=iter(range(1, 1 << 20))):
            # The idle window's second read carries one unit of work beyond its store statements.
            def read(_app):
                index = next(reads)
                return {**engine_work_read(index), 'sequence': 10 * index + (index >= 2)}
            return read
        facts = self.probe(self.rows(), work=working())[0]
        self.assertEqual([failure['metric'] for failure in facts['failures']], ['idle.counted_work'])

    def test_per_turn_work_growth_and_busy_recovery_are_failures_in_counts(self):
        rows = self.rows()
        growing = {'samples': [dict(rows[-1], desktop_tree_rss_bytes=rows[-1]['rss_bytes'])], 'turns': 3,
                   'engine_wakeups_per_turn': [500, 500, 1500], 'engine_cpu_ticks_per_turn': [400, 400, 400],
                   'engine_work_per_turn': TURN_WORK}
        facts = self.probe(self.rows(), soak=growing)[0]
        self.assertEqual([failure['metric'] for failure in facts['failures']], ['soak.engine_wakeups_turn_growth'])
        facts = self.probe(self.rows(), wakeups=(0, 300, 1000, 1600))[0]
        self.assertEqual([failure['metric'] for failure in facts['failures']], ['recovery.engine_wakeups_excess_over_turn'])
        facts = self.probe(self.rows(), recovery=[dict(row, cpu_ticks=20 * index) for index, row in
                                                  enumerate(self.rows(offset=100))])[0]
        self.assertEqual([failure['metric'] for failure in facts['failures']], ['recovery.engine_cpu_ticks_over_turn'])

    def test_regressing_counters_an_empty_interval_or_lost_capture_are_refused(self):
        rows = self.rows()
        rows[5]['cpu_ticks'] = 0
        with self.assertRaises(ValueError):
            self.probe(rows)
        with self.assertRaises(ValueError):
            self.probe(self.rows(elapsed=0.0))
        with self.assertRaises(ValueError):
            self.probe(self.rows(), app=installed_app(complete=False))


class MixedSoakTests(unittest.TestCase):
    def soak(self, invoked=True, via_gui=False):
        app = installed_app()
        turns = []

        def tool_turn(app_, provider, project):
            turn = MagicMock()
            turn.session_id = f'session-{len(turns)}'
            turn.wait.return_value = [{'tool': 'command'}]
            turn.__enter__.return_value = turn
            turns.append((turn, project))
            return turn, via_gui
        provider = MagicMock()
        provider.__enter__.return_value = provider
        import itertools
        import tempfile
        from pathlib import Path
        ticks, wakeups = itertools.count(0, 7), itertools.count(0, 11)
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(performance, 'SOAK_SECONDS', 10), \
                patch.object(performance, 'tree_resources', side_effect=lambda *_: {'rss_bytes': 1, 'cpu_ticks': next(ticks)}) as sample, \
                patch.object(performance, 'thread_wakeups', side_effect=lambda _pid: next(wakeups)), \
                patch.object(performance, 'engine_work', side_effect=engine_work_reads()), \
                patch.object(performance, 'ProviderFixture', return_value=provider) as fixtures, \
                patch.object(performance, '_open_turn', side_effect=tool_turn), \
                patch.object(performance, 'wait_settled') as settled, \
                patch.object(performance, '_invocation_succeeded', return_value=invoked), \
                patch.object(performance.time, 'monotonic', Clock(1.0)):
            facts = performance._mixed_soak(app, 7, IDENTITY, Path(directory))
            remaining = sorted(path.name for path in (Path(directory) / 'soak-0').iterdir())
        return facts, turns, fixtures, settled, sample, remaining

    def test_turns_rotate_commands_churn_files_and_sample_between_turns(self):
        facts, turns, fixtures, settled, sample, remaining = self.soak()
        self.assertGreater(facts['turns'], 1)
        self.assertEqual(len(turns), facts['turns'])
        self.assertEqual(sample.call_count, facts['turns'] + 1)
        self.assertEqual(settled.call_count, facts['turns'])
        commands = [call.args[0][0]['arguments']['command'] for call in fixtures.call_args_list]
        self.assertEqual(commands[:2], list(performance.SOAK_COMMANDS[:2]))
        self.assertEqual(len(remaining), 1 + performance.SOAK_CHURN_FILES // 2)
        self.assertEqual(facts['measurements_ms']['prompt.settle']['samples'], facts['turns'])
        self.assertEqual(facts['engine_wakeups_per_turn'], [11] * facts['turns'])
        self.assertEqual(facts['engine_cpu_ticks_per_turn'], [7] * facts['turns'])

    def test_gui_turns_settle_through_the_gui_without_the_private_api(self):
        facts, turns, _, settled, _, _ = self.soak(via_gui=True)
        self.assertEqual(settled.call_count, 0)
        self.assertTrue(all(witness['via_gui'] for witness in facts['witnesses']))

    def test_a_soak_turn_whose_command_did_not_run_is_refused(self):
        with self.assertRaises(ValueError):
            self.soak(invoked=False)


if __name__ == '__main__':
    unittest.main()
