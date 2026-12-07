"""Installed performance samples come from real app lifecycles with bounded evidence."""
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import performance

LIMITS = {'peak_rss_bytes': 512 << 20, 'rss_growth_bytes': 16 << 20}
LAUNCH_LIMITS = {'cold_interactive_ms': 30000.0, 'warm_interactive_ms': 25000.0}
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


class StartSampleTests(unittest.TestCase):
    def measure(self, app, step=0.5):
        with patch.object(performance, 'InstalledApp', return_value=app) as launches, \
                patch.object(performance, 'launch_limits', return_value=LAUNCH_LIMITS), \
                patch('linux_release.installed_cases.desktop_ui.interactive_window', return_value={'window': 'main'}) as window, \
                patch.object(performance.time, 'monotonic', Clock(step)):
            facts, streams = performance.start_samples({'artifact': {}})
        return facts, streams, launches, window

    def test_twenty_launches_within_the_warm_ceiling_pass_it(self):
        app = installed_app()
        facts, streams, launches, window = self.measure(app)
        self.assertEqual(launches.call_count, 20)
        self.assertEqual(launches.call_args.kwargs, {'timeout': 60})
        self.assertEqual(window.call_count, 20)
        self.assertEqual(app.stop.call_count, 20)
        self.assertEqual(facts['measurements_ms']['restart.ready']['samples'], 20)
        self.assertEqual(facts['samples_ms'], [500.0] * 20)
        self.assertEqual(facts['failures'], [])
        self.assertEqual(facts['launch_limits'], LAUNCH_LIMITS)
        self.assertEqual(facts['windows'], [{'window': 'main'}] * 20)
        self.assertEqual(facts['engine_identities'], [IDENTITY] * 20)
        self.assertEqual(facts['cache_state'], 'uncontrolled')
        self.assertEqual(facts['remaining_requirements'], ['boot-bound-cold-launch'])
        self.assertEqual(streams, {'app-stdout': b'out' * 20, 'app-stderr': b'err' * 20})

    def test_every_restart_beyond_the_warm_ceiling_is_a_failure(self):
        facts, _, _, _ = self.measure(installed_app(), step=60.0)
        self.assertEqual(facts['measurements_ms']['restart.ready']['p95'], 60000.0)
        self.assertEqual(len(facts['failures']), 20)
        self.assertEqual(facts['failures'][0], {'metric': 'restart.ready', 'sample_index': 0,
                                                'measured': 60000.0, 'absolute_limit': 25000.0})

    def test_a_launch_without_bounded_capture_or_within_evidence_bounds_is_refused(self):
        for app in [installed_app(complete=False), installed_app(limit=True),
                    installed_app(streams={'app-stdout': b'x' * ((8 << 20) + 1), 'app-stderr': b''})]:
            with self.subTest(observations=app.observations), self.assertRaises(ValueError):
                self.measure(app)
            self.assertEqual(app.stop.call_count, 1)


class WorkflowSampleTests(unittest.TestCase):
    def measure(self, invoked=True, app=None):
        app = installed_app() if app is None else app
        turns = []

        def tool_turn(app_, provider, project):
            turn = MagicMock()
            turn.session_id = 'session'
            turn.observations = {'turn': len(turns), 'project': project.name}
            turn.wait.return_value = [{'tool': 'command'}]
            turn.__enter__.return_value = turn
            turns.append(turn)
            return turn
        provider = MagicMock()
        provider.__enter__.return_value = provider
        with patch.object(performance, 'InstalledApp', return_value=app), \
                patch.object(performance, 'ProviderFixture', return_value=provider) as fixtures, \
                patch.object(performance, 'ToolTurn', side_effect=tool_turn), \
                patch.object(performance, 'wait_settled') as settled, \
                patch.object(performance, 'successful_invocation', return_value=invoked) as invocation, \
                patch.object(performance.time, 'monotonic', Clock(0.25)):
            facts, streams = performance.workflow_samples({'artifact': {}})
        return facts, streams, turns, fixtures, settled, invocation, app

    def test_twenty_tool_turns_report_session_preparation_and_prompt_settlement(self):
        facts, streams, turns, fixtures, settled, invocation, app = self.measure()
        self.assertEqual(len(turns), 20)
        self.assertEqual(facts['samples_ms'], {'session.prepare': [250.0] * 20, 'prompt.settle': [250.0] * 20})
        self.assertEqual(facts['measurements_ms']['prompt.settle']['samples'], 20)
        self.assertNotIn('failures', facts)
        self.assertEqual(facts['workload'], 'deterministic-local-provider-command')
        self.assertEqual([row['project'] for row in facts['witnesses']], [str(index) for index in range(20)])
        self.assertEqual(fixtures.call_args.args[0], [{'name': 'command', 'arguments': {'command': 'printf installed-performance-fixture'}}])
        self.assertEqual(settled.call_count, 20)
        self.assertEqual([call.args[0] for call in invocation.call_args_list], [[{'tool': 'command'}]] * 20)
        for turn in turns:
            turn.submit.assert_called_once_with()
            turn.wait.assert_called_once_with(timeout=60)
        app.stop.assert_called_once_with()
        self.assertEqual(streams, {'app-stdout': b'out', 'app-stderr': b'err'})

    def test_a_turn_whose_command_did_not_actually_run_is_refused(self):
        with self.assertRaises(ValueError):
            self.measure(invoked=False)

    def test_a_workflow_without_bounded_capture_is_refused(self):
        with self.assertRaises(ValueError):
            self.measure(app=installed_app(limit=True))


IDLE_LIMITS = {'engine_cpu_percent': 20.0, 'engine_wakeups_per_second': 50.0}


class ResourceSampleTests(unittest.TestCase):
    @staticmethod
    def rows(rss=lambda index: 100 << 20, count=31, elapsed=1.0, offset=0):
        return [{'at_monotonic': (offset + index) * elapsed, 'rss_bytes': rss(offset + index), 'cpu_ticks': 10 * (offset + index),
                 'context_switches': 3 * (offset + index), 'identity': IDENTITY} for index in range(count)]

    def probe(self, rows, app=None, recovery=None, wakeups=(0, 300, 1000, 1300), soak=None):
        app = installed_app() if app is None else app
        recovery = self.rows(offset=100) if recovery is None else recovery
        soak = {'samples': [dict(rows[-1], desktop_tree_rss_bytes=rows[-1]['rss_bytes'])], 'turns': 3} if soak is None else soak
        with patch.object(performance, 'limits', return_value=LIMITS), \
                patch.object(performance, 'idle_limits', return_value=IDLE_LIMITS), \
                patch.object(performance, 'InstalledApp', return_value=app), \
                patch.object(performance, 'resources', side_effect=rows + recovery) as observe, \
                patch.object(performance, 'thread_wakeups', side_effect=list(wakeups)), \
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

    def test_growth_and_peak_beyond_the_absolute_limits_are_failures(self):
        facts = self.probe(self.rows(rss=lambda index: (100 + index) << 20), recovery=self.rows(rss=lambda index: 100 << 20, offset=100))[0]
        self.assertEqual(facts['failures'], [{'metric': 'rss_growth_bytes', 'measured': 21 << 20, 'absolute_limit': 16 << 20}])
        facts = self.probe(self.rows(rss=lambda index: 600 << 20), recovery=self.rows(rss=lambda index: 600 << 20, offset=100))[0]
        self.assertEqual(facts['failures'], [{'metric': 'peak_rss_bytes', 'measured': 600 << 20, 'absolute_limit': 512 << 20}])

    def test_sustained_growth_after_the_soak_is_a_failure(self):
        facts = self.probe(self.rows(), recovery=self.rows(rss=lambda index: 140 << 20, offset=100))[0]
        self.assertEqual(facts['failures'], [{'metric': 'rss_growth_bytes', 'measured': 40 << 20, 'absolute_limit': 16 << 20}])

    def test_idle_cpu_and_wakeups_beyond_the_declared_ceilings_are_failures(self):
        facts = self.probe(self.rows(), wakeups=(0, 3000, 3000, 3300))[0]
        self.assertEqual(facts['failures'], [{'metric': 'idle.engine_wakeups_per_second', 'measured': 100.0, 'absolute_limit': 50.0}])
        busy = [dict(row, cpu_ticks=30 * index) for index, row in enumerate(self.rows())]
        facts = self.probe(busy)[0]
        self.assertEqual(facts['failures'], [{'metric': 'idle.engine_cpu_percent', 'measured': 30.0, 'absolute_limit': 20.0}])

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
    def soak(self, invoked=True):
        app = installed_app()
        turns = []

        def tool_turn(app_, provider, project):
            turn = MagicMock()
            turn.session_id = f'session-{len(turns)}'
            turn.wait.return_value = [{'tool': 'command'}]
            turn.__enter__.return_value = turn
            turns.append((turn, project))
            return turn
        provider = MagicMock()
        provider.__enter__.return_value = provider
        import tempfile
        from pathlib import Path
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(performance, 'SOAK_SECONDS', 10), \
                patch.object(performance, 'tree_resources', return_value={'rss_bytes': 1}) as sample, \
                patch.object(performance, 'ProviderFixture', return_value=provider) as fixtures, \
                patch.object(performance, 'ToolTurn', side_effect=tool_turn), \
                patch.object(performance, 'wait_settled') as settled, \
                patch.object(performance, 'successful_invocation', return_value=invoked), \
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

    def test_a_soak_turn_whose_command_did_not_run_is_refused(self):
        with self.assertRaises(ValueError):
            self.soak(invoked=False)


if __name__ == '__main__':
    unittest.main()
